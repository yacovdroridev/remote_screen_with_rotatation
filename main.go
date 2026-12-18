package main

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

var (
	errCaptureSkipped = errors.New("capture start skipped (stale generation or no session)")
	errCaptureBudget  = errors.New("capture redeploy budget exhausted")
)

//go:embed index.html
var indexHTML []byte

// Connection Profile Structure (passwords encrypted at rest only!)
type Profile struct {
	Target            string `json:"target"`
	Display           string `json:"display"`
	Rotation          string `json:"rotation"`
	KeyPath           string `json:"key_path,omitempty"`
	Quality           int    `json:"quality,omitempty"`
	FPS               int    `json:"fps,omitempty"`
	ScaleMode         string `json:"scale_mode,omitempty"`
	EncryptedPassword string `json:"encrypted_password,omitempty"`
}

// Stored parameters for automatic reconnection (in-memory only, never persisted)
type reconnectParams struct {
	Target   string
	Display  string
	Password string
	KeyPath  string
	Quality  int
	FPS      int
	Rotation int
}

const (
	captureRedeployMax        = 3
	captureHealthyResetFrames = 30 // require sustained frames before resetting redeploy budget
)

// Thread-Safe Application State Container
type AppState struct {
	sync.Mutex
	sshClient                 *ssh.Client
	sshInputStdin             io.WriteCloser
	captureSession            chan struct{} // channel to stop active capture thread
	captureSSHSession         *ssh.Session  // active remote capture SSH session (closed on redeploy)
	captureGeneration         int           // bumped to retire old readers without killing the SSH session
	captureLaunchID           int           // bumped at each startRemoteCapture entry; commit only if still latest
	streamHealthy             bool          // true while the current capture reader is receiving frames
	captureRedeployAttempts   int
	captureHealthyFrameStreak int
	latestFrame               []byte
	latestWidth               int
	latestHeight              int
	activeDisplay             string
	activeQuality             int
	activeFPS                 int
	remoteInputEnabled        bool
	remoteXauthority          string
	remoteWaylandDisplay      string            // e.g. wayland-0; empty if X11-only
	remoteXDGRuntimeDir       string            // e.g. /run/user/1000
	remoteSessionType         string            // wayland / x11 / ""
	pendingRequests           map[string]string // clientIP -> guestName
	approvedIPs               map[string]bool   // clientIP -> true
	tailscaleAuthURL          string
	// Direct TCP connection state (Windows Direct mode)
	directConn net.Conn
	directStop chan struct{}
	// Reconnection state
	reconnecting       bool
	reconnectFailed    bool
	reconnectStop      chan struct{} // closed to cancel an in-progress reconnect loop
	autoReconnectArmed bool          // true only after a successful connect/capture handoff
	lastParams         *reconnectParams
}

var state = &AppState{
	pendingRequests: make(map[string]string),
	approvedIPs:     make(map[string]bool),
}

// Expand path helper (expands ~ to user home dir)
func expandPath(path string) string {
	if strings.HasPrefix(path, "~") {
		home, err := os.UserHomeDir()
		if err == nil {
			return filepath.Join(home, path[1:])
		}
	}
	return path
}

// Check loopback ownership
func isOwner(clientIP string) bool {
	host, _, err := net.SplitHostPort(clientIP)
	if err != nil {
		host = clientIP
	}
	return host == "127.0.0.1" || host == "::1" || host == "localhost"
}

// Get raw client IP without port
func getClientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// shellSingleQuote wraps s for safe use in a remote shell command.
func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// buildRemoteDisplayEnv builds DISPLAY/XAUTHORITY plus Wayland vars for SSH-launched agents.
func buildRemoteDisplayEnv(display, xauth, wayland, runtimeDir string) string {
	parts := []string{
		"DISPLAY=" + shellSingleQuote(display),
		"XAUTHORITY=" + shellSingleQuote(xauth),
	}
	if runtimeDir != "" {
		parts = append(parts, "XDG_RUNTIME_DIR="+shellSingleQuote(runtimeDir))
	}
	if wayland != "" {
		parts = append(parts, "WAYLAND_DISPLAY="+shellSingleQuote(wayland))
	}
	return strings.Join(parts, " ")
}

// remoteGraphicalEnv holds probed remote display/session environment.
type remoteGraphicalEnv struct {
	Xauthority     string
	WaylandDisplay string
	XDGRuntimeDir  string
	SessionType    string
}

// resolveRemoteGraphicalEnv probes Xauthority and Wayland session env over SSH.
// SSH logins do not inherit the graphical seat's WAYLAND_DISPLAY / XDG_RUNTIME_DIR,
// which causes grim to fail with "failed to create display".
func resolveRemoteGraphicalEnv(client *ssh.Client, username string) remoteGraphicalEnv {
	env := remoteGraphicalEnv{}
	sess, err := client.NewSession()
	if err != nil {
		env.Xauthority = defaultXauthorityPath(username)
		return env
	}
	defer sess.Close()

	// Single remote script: KEY=value lines. Prefer desktop-process environ, then sockets.
	script := `set +e
UID_NUM=$(id -u)
UNAME=$(id -un)
RUNTIME="/run/user/${UID_NUM}"
echo "XDG_RUNTIME_DIR=${RUNTIME}"

XA=""
if [ -f "${RUNTIME}/gdm/Xauthority" ]; then XA="${RUNTIME}/gdm/Xauthority"
elif [ -f "$HOME/.Xauthority" ]; then XA="$HOME/.Xauthority"
fi
echo "XAUTHORITY=${XA}"

WD=""
# Prefer WAYLAND_DISPLAY from a live process owned by this user
for pid in $(ps -u "$UNAME" -o pid= 2>/dev/null | head -n 80); do
  val=$(tr '\0' '\n' < /proc/$pid/environ 2>/dev/null | sed -n 's/^WAYLAND_DISPLAY=//p' | head -n 1)
  if [ -n "$val" ]; then WD="$val"; break; fi
done
# Fallback: first wayland-* socket in the runtime dir
if [ -z "$WD" ] && [ -d "$RUNTIME" ]; then
  for s in "$RUNTIME"/wayland-?; do
    if [ -S "$s" ]; then WD=$(basename "$s"); break; fi
  done
fi
echo "WAYLAND_DISPLAY=${WD}"

ST=""
SID=$(loginctl list-sessions --no-legend 2>/dev/null | awk -v u="$UNAME" '$3==u {print $1; exit}')
if [ -n "$SID" ]; then
  ST=$(loginctl show-session "$SID" -p Type --value 2>/dev/null)
fi
if [ -z "$ST" ] && [ -n "$WD" ]; then ST=wayland; fi
echo "XDG_SESSION_TYPE=${ST}"
`
	out, err := sess.Output(script)
	if err != nil {
		log.Printf("[SSH Client] Graphical env probe failed: %v", err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		val = strings.TrimSpace(val)
		switch key {
		case "XAUTHORITY":
			env.Xauthority = val
		case "XDG_RUNTIME_DIR":
			env.XDGRuntimeDir = val
		case "WAYLAND_DISPLAY":
			env.WaylandDisplay = val
		case "XDG_SESSION_TYPE":
			env.SessionType = strings.ToLower(val)
		}
	}
	if env.Xauthority == "" {
		env.Xauthority = defaultXauthorityPath(username)
	}
	if env.WaylandDisplay != "" || env.SessionType == "wayland" {
		log.Printf("[SSH Client] Remote graphical env: session=%q WAYLAND_DISPLAY=%q XDG_RUNTIME_DIR=%q XAUTHORITY=%q",
			env.SessionType, env.WaylandDisplay, env.XDGRuntimeDir, env.Xauthority)
	} else {
		log.Printf("[SSH Client] Remote graphical env: session=%q (no Wayland socket) XAUTHORITY=%q",
			env.SessionType, env.Xauthority)
	}
	return env
}

func defaultXauthorityPath(username string) string {
	if username == "root" {
		return "/root/.Xauthority"
	}
	return fmt.Sprintf("/home/%s/.Xauthority", username)
}

// ensureRemoteGrim installs grim when Wayland capture is needed and grim is missing.
func ensureRemoteGrim(client *ssh.Client, password string, wayland bool) {
	if !wayland {
		return
	}
	sess, err := client.NewSession()
	if err != nil {
		return
	}
	err = sess.Run("command -v grim >/dev/null 2>&1")
	sess.Close()
	if err == nil {
		return
	}
	log.Println("[SSH Client] Wayland session detected but grim missing; installing via apt...")
	sess2, err := client.NewSession()
	if err != nil {
		return
	}
	defer sess2.Close()
	var aptCmd string
	if password != "" {
		escaped := strings.ReplaceAll(password, "'", `'\''`)
		aptCmd = fmt.Sprintf(
			"echo '%s' | sudo -S apt-get update && echo '%s' | sudo -S apt-get install -y grim",
			escaped, escaped,
		)
	} else {
		aptCmd = "sudo -n apt-get update && sudo -n apt-get install -y grim"
	}
	if err := sess2.Run(aptCmd); err != nil {
		log.Printf("[SSH Client] apt install grim failed: %v (install manually: sudo apt install grim)", err)
		return
	}
	log.Println("[SSH Client] grim installed successfully.")
}

// Load connection history profiles from file
func loadHistory() []Profile {
	home, err := os.UserHomeDir()
	if err != nil {
		return []Profile{}
	}
	historyFile := filepath.Join(home, ".remote_viewer_history.json")
	if _, err := os.Stat(historyFile); os.IsNotExist(err) {
		return []Profile{}
	}

	data, err := os.ReadFile(historyFile)
	if err != nil {
		return []Profile{}
	}

	var history []Profile
	if err := json.Unmarshal(data, &history); err != nil {
		return []Profile{}
	}
	return history
}

// Save connection history profile safely
func saveHistory(p Profile) {
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	historyFile := filepath.Join(home, ".remote_viewer_history.json")
	history := loadHistory()

	// Filter duplicates
	filtered := []Profile{p}
	for _, entry := range history {
		if entry.Target != p.Target || entry.Display != p.Display {
			filtered = append(filtered, entry)
		}
	}

	// Cap at 6 profiles
	if len(filtered) > 6 {
		filtered = filtered[:6]
	}

	data, err := json.MarshalIndent(filtered, "", "    ")
	if err != nil {
		return
	}
	os.WriteFile(historyFile, data, 0644)
}

// Cleanup SSH Sessions cleanly
func (s *AppState) CleanupSSH() {
	s.Lock()
	defer s.Unlock()

	// Cancel any in-progress reconnect loop
	if s.reconnectStop != nil {
		close(s.reconnectStop)
		s.reconnectStop = nil
	}
	s.reconnecting = false
	s.reconnectFailed = false
	s.autoReconnectArmed = false

	// Close dynamic capture session
	if s.captureSession != nil {
		close(s.captureSession)
		s.captureSession = nil
	}
	if s.captureSSHSession != nil {
		s.captureSSHSession.Close()
		s.captureSSHSession = nil
	}
	s.captureGeneration++
	s.streamHealthy = false
	s.captureRedeployAttempts = 0
	s.captureHealthyFrameStreak = 0
	s.latestFrame = nil

	// Close persistent input stream
	if s.sshInputStdin != nil {
		s.sshInputStdin.Close()
		s.sshInputStdin = nil
	}

	// Close SSH client
	if s.sshClient != nil {
		s.sshClient.Close()
		s.sshClient = nil
	}

	s.remoteInputEnabled = false
	s.remoteXauthority = ""
	s.remoteWaylandDisplay = ""
	s.remoteXDGRuntimeDir = ""
	s.remoteSessionType = ""
	log.Println("[SSH Cleanup] Disconnected from target Raspberry Pi.")
}

// CleanupDirect tears down a direct TCP connection
func (s *AppState) CleanupDirect() {
	s.Lock()
	defer s.Unlock()
	if s.directConn != nil {
		s.directConn.Close()
		s.directConn = nil
	}
	if s.directStop != nil {
		close(s.directStop)
		s.directStop = nil
	}
	s.captureGeneration++
	s.streamHealthy = false
	s.latestFrame = nil
	s.remoteInputEnabled = false
}

// publishFrame caches a decoded frame and marks the capture stream healthy.
// generation must still be current under the same lock or the frame is dropped.
func (s *AppState) publishFrame(generation int, jpeg []byte, w, h int) {
	s.Lock()
	defer s.Unlock()
	if generation != s.captureGeneration {
		return
	}
	if s.sshClient == nil && s.directConn == nil {
		return
	}
	s.latestFrame = jpeg
	s.latestWidth = w
	s.latestHeight = h
	s.streamHealthy = true
	s.captureHealthyFrameStreak++
	if s.captureHealthyFrameStreak >= captureHealthyResetFrames {
		s.captureRedeployAttempts = 0
	}
}

// startRemoteCapture deploys (or redeploys) the remote capture agent without
// tearing down the SSH session. New capture is started before the old one is
// retired so a failed launch keeps the prior generation alive.
func (s *AppState) startRemoteCapture(
	client *ssh.Client,
	quality, fps int,
	onlyIfGeneration *int,
	resetBudget, countAsRedeploy bool,
) error {
	s.Lock()
	if onlyIfGeneration != nil && s.captureGeneration != *onlyIfGeneration {
		s.Unlock()
		return errCaptureSkipped
	}
	if s.sshClient == nil || s.sshClient != client {
		s.Unlock()
		return errCaptureSkipped
	}
	if countAsRedeploy {
		if s.captureRedeployAttempts >= captureRedeployMax {
			s.streamHealthy = false
			s.latestFrame = nil
			log.Printf("[SSH Reader] Capture EOF; redeploy limit (%d) reached.", captureRedeployMax)
			s.Unlock()
			return errCaptureBudget
		}
		log.Printf("[SSH Reader] Capture EOF; redeploying (%d/%d)...",
			s.captureRedeployAttempts+1, captureRedeployMax)
	}

	s.captureLaunchID++
	myLaunchID := s.captureLaunchID

	disp := s.activeDisplay
	xauth := s.remoteXauthority
	wayland := s.remoteWaylandDisplay
	runtimeDir := s.remoteXDGRuntimeDir
	preferWayland := wayland != "" || s.remoteSessionType == "wayland"
	if quality <= 0 {
		quality = s.activeQuality
	}
	if fps <= 0 {
		fps = s.activeFPS
	}
	launchQuality, launchFPS := quality, fps
	s.Unlock()

	log.Printf("[SSH Client] Launching remote capture agent (q=%d fps=%d launch=%d wayland=%q)...",
		launchQuality, launchFPS, myLaunchID, wayland)
	capSess, err := client.NewSession()
	if err != nil {
		log.Printf("[SSH Client] Capture launch failed (keeping prior generation if any): %v", err)
		s.Lock()
		if s.captureLaunchID == myLaunchID && s.sshClient == client {
			s.streamHealthy = false
		}
		s.Unlock()
		return err
	}
	b64Cap := getRemoteCaptureCode(disp, launchQuality, launchFPS, preferWayland)
	envPrefix := buildRemoteDisplayEnv(disp, xauth, wayland, runtimeDir)
	runCmd := fmt.Sprintf(
		"%s python3 -u -c \"import base64; exec(base64.b64decode('%s').decode())\"",
		envPrefix, b64Cap,
	)
	stdout, errOut := capSess.StdoutPipe()
	if errOut != nil {
		capSess.Close()
		log.Printf("[SSH Client] Capture stdout pipe failed: %v", errOut)
		s.Lock()
		if s.captureLaunchID == myLaunchID && s.sshClient == client {
			s.streamHealthy = false
		}
		s.Unlock()
		return errOut
	}

	s.Lock()
	if s.captureLaunchID != myLaunchID || s.sshClient != client {
		s.Unlock()
		capSess.Close()
		return errCaptureSkipped
	}
	if onlyIfGeneration != nil && s.captureGeneration != *onlyIfGeneration {
		s.Unlock()
		capSess.Close()
		return errCaptureSkipped
	}
	oldStop := s.captureSession
	oldSess := s.captureSSHSession
	s.captureGeneration++
	generation := s.captureGeneration
	s.captureSession = make(chan struct{})
	captureChan := s.captureSession
	s.captureSSHSession = capSess
	s.streamHealthy = false
	s.captureHealthyFrameStreak = 0
	if resetBudget {
		s.captureRedeployAttempts = 0
	} else if countAsRedeploy {
		s.captureRedeployAttempts++
	}
	s.activeQuality = launchQuality
	s.activeFPS = launchFPS
	if s.lastParams != nil {
		s.lastParams.Quality = launchQuality
		s.lastParams.FPS = launchFPS
	}
	s.Unlock()

	go func() {
		s.ReadCaptureFrames(stdout, captureChan, generation)
		capSess.Close()
		s.afterCaptureExit(generation)
	}()
	go func() {
		_ = capSess.Run(runCmd)
	}()

	if oldStop != nil {
		close(oldStop)
	}
	if oldSess != nil {
		oldSess.Close()
	}
	return nil
}

// forceReconnectFromKeepalive closes a dead SSH client and starts the reconnect
// loop even when the capture reader has already exited (e.g. redeploy budget spent).
func (s *AppState) forceReconnectFromKeepalive(client *ssh.Client) {
	client.Close()
	s.Lock()
	if s.sshClient != client {
		s.Unlock()
		return
	}
	// During an in-flight /connect (before capture succeeds), leave AppState
	// alone so the connect failure path can CleanupSSH without a racing reconnect.
	if !s.autoReconnectArmed {
		s.Unlock()
		return
	}
	s.sshClient = nil
	s.streamHealthy = false
	s.latestFrame = nil
	if s.captureSession != nil {
		close(s.captureSession)
		s.captureSession = nil
	}
	if s.captureSSHSession != nil {
		s.captureSSHSession.Close()
		s.captureSSHSession = nil
	}
	s.captureGeneration++
	if s.sshInputStdin != nil {
		s.sshInputStdin.Close()
		s.sshInputStdin = nil
	}
	s.remoteInputEnabled = false
	if s.reconnecting || s.reconnectStop == nil || s.lastParams == nil {
		s.Unlock()
		return
	}
	s.reconnecting = true
	s.reconnectFailed = false
	sc := s.reconnectStop
	s.Unlock()
	log.Println("[Reconnect] Keepalive failure — starting SSH reconnect loop.")
	go s.startReconnectLoop(sc)
}

// afterCaptureExit handles EOF / stop of the active capture generation.
func (s *AppState) afterCaptureExit(generation int) {
	s.Lock()
	if generation != s.captureGeneration {
		s.Unlock()
		return
	}
	if s.sshClient == nil {
		s.streamHealthy = false
		s.Unlock()
		return
	}
	// Redeploy even while reconnecting=true: doReconnect may still be finishing
	// after startRemoteCapture returned, and the new reader can EOF immediately.
	client := s.sshClient
	q := s.activeQuality
	f := s.activeFPS
	gen := generation
	alreadyReconnecting := s.reconnecting
	s.Unlock()

	err := s.startRemoteCapture(client, q, f, &gen, false, true)
	if err == nil || errors.Is(err, errCaptureSkipped) {
		return
	}
	if errors.Is(err, errCaptureBudget) {
		// Leave SSH up for now; keepalive / next transport fault will reconnect.
		return
	}

	s.Lock()
	if generation != s.captureGeneration || s.sshClient == nil {
		s.Unlock()
		return
	}
	// If a reconnect loop is already running, leave recovery to it.
	// If reconnect finished while our redeploy failed, start a new loop.
	if s.reconnecting {
		s.Unlock()
		return
	}
	if alreadyReconnecting {
		// Handshake window closed with reconnecting=false but capture still dead.
		log.Println("[Reconnect] Post-reconnect capture launch failed — restarting SSH reconnect loop.")
	} else {
		log.Println("[Reconnect] Capture launch failed — starting SSH reconnect loop.")
	}
	s.streamHealthy = false
	s.latestFrame = nil
	s.reconnecting = true
	s.reconnectFailed = false
	sc := s.reconnectStop
	s.Unlock()
	go s.startReconnectLoop(sc)
}

// Read raw frames from SSH stdout / direct TCP capture agent
func (s *AppState) ReadCaptureFrames(stdout io.Reader, stopChan chan struct{}, generation int) {
	buf := io.Reader(stdout)
	log.Printf("[SSH Reader] Dynamic capture stream started (gen=%d).", generation)

	for {
		select {
		case <-stopChan:
			log.Println("[SSH Reader] Reader stopped.")
			return
		default:
			var w uint16
			if err := binary.Read(buf, binary.BigEndian, &w); err != nil {
				return
			}
			var h uint16
			if err := binary.Read(buf, binary.BigEndian, &h); err != nil {
				return
			}
			var length uint32
			if err := binary.Read(buf, binary.BigEndian, &length); err != nil {
				return
			}

			jpeg := make([]byte, length)
			if _, err := io.ReadFull(buf, jpeg); err != nil {
				return
			}

			s.publishFrame(generation, jpeg, int(w), int(h))
		}
	}
}

// startSSHKeepalive sends SSH-level keepalive requests every 5 seconds.
// If the remote stops responding within 10 seconds the SSH connection is
// force-closed, which unblocks any blocked ReadCaptureFrames call and
// triggers the existing reconnect logic.
// It exits when stopChan is closed (deliberate disconnect / new reconnect).
func (s *AppState) startSSHKeepalive(client *ssh.Client, stopChan chan struct{}) {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-stopChan:
			return
		case <-t.C:
			done := make(chan error, 1)
			go func() {
				_, _, err := client.Conn.SendRequest("keepalive@openssh.com", true, nil)
				done <- err
			}()
			select {
			case err := <-done:
				if err != nil {
					log.Printf("[Keepalive] SSH keepalive failed: %v — forcing reconnect", err)
					s.forceReconnectFromKeepalive(client)
					return
				}
			case <-time.After(10 * time.Second):
				log.Println("[Keepalive] SSH keepalive timed out — forcing reconnect")
				s.forceReconnectFromKeepalive(client)
				return
			case <-stopChan:
				return
			}
		}
	}
}

// startReconnectLoop is called when an unexpected SSH disconnection is detected.
// It retries the connection every 5 seconds for up to 90 seconds.
// If the stop channel is closed (deliberate disconnect) it exits immediately.
func (s *AppState) startReconnectLoop(stopChan chan struct{}) {
	deadline := time.Now().Add(90 * time.Second)
	attempt := 0

	for time.Now().Before(deadline) {
		select {
		case <-stopChan:
			log.Println("[Reconnect] Cancelled by deliberate disconnect.")
			return
		default:
		}

		attempt++
		log.Printf("[Reconnect] Attempt %d — waiting 5s before retry...", attempt)

		// Wait 5s or until cancelled
		select {
		case <-stopChan:
			log.Println("[Reconnect] Cancelled by deliberate disconnect.")
			return
		case <-time.After(5 * time.Second):
		}

		// Read params under lock
		s.Lock()
		p := s.lastParams
		s.Unlock()

		if p == nil {
			log.Println("[Reconnect] No stored params — aborting.")
			break
		}

		log.Printf("[Reconnect] Dialling %s...", p.Target)
		if err := s.doReconnect(p, stopChan); err == nil {
			log.Println("[Reconnect] Successfully reconnected.")
			return
		} else {
			log.Printf("[Reconnect] Attempt %d failed: %v", attempt, err)
		}
	}

	// 90 seconds elapsed without success
	s.Lock()
	s.reconnecting = false
	s.reconnectFailed = true
	s.Unlock()
	log.Println("[Reconnect] Timed out after 90 seconds — giving up.")
}

// doReconnect performs one SSH reconnect attempt and starts capture/input sessions.
func (s *AppState) doReconnect(p *reconnectParams, stopChan chan struct{}) error {
	username := "pi"
	host := p.Target
	if strings.Contains(p.Target, "@") {
		parts := strings.SplitN(p.Target, "@", 2)
		username = parts[0]
		host = parts[1]
	}
	if !strings.Contains(host, ":") {
		host = host + ":22"
	}

	var authMethods []ssh.AuthMethod
	if p.Password != "" {
		authMethods = append(authMethods, ssh.Password(p.Password))
	}
	signers, err := getSSHAuthSigners(p.KeyPath)
	if err == nil && len(signers) > 0 {
		authMethods = append(authMethods, ssh.PublicKeys(signers...))
	}
	if len(authMethods) == 0 {
		return fmt.Errorf("no auth methods available")
	}

	config := &ssh.ClientConfig{
		User:            username,
		Auth:            authMethods,
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         10 * time.Second,
	}

	client, err := ssh.Dial("tcp", host, config)
	if err != nil {
		return err
	}

	// Check stop channel — user may have disconnected while we were dialling
	select {
	case <-stopChan:
		client.Close()
		return fmt.Errorf("cancelled")
	default:
	}

	gEnv := resolveRemoteGraphicalEnv(client, username)
	xauth := gEnv.Xauthority
	ensureRemoteGrim(client, p.Password, gEnv.WaylandDisplay != "" || gEnv.SessionType == "wayland")

	// Probe/grim can block for a while; re-check cancel before mutating shared state.
	select {
	case <-stopChan:
		client.Close()
		return fmt.Errorf("cancelled")
	default:
	}

	// Tear down previous session cleanly (without clearing lastParams or reconnectStop)
	s.Lock()
	if s.reconnectStop != stopChan {
		s.Unlock()
		client.Close()
		return fmt.Errorf("cancelled")
	}
	if s.captureSession != nil {
		close(s.captureSession)
		s.captureSession = nil
	}
	if s.captureSSHSession != nil {
		s.captureSSHSession.Close()
		s.captureSSHSession = nil
	}
	s.captureGeneration++
	s.streamHealthy = false
	s.latestFrame = nil
	if s.sshInputStdin != nil {
		s.sshInputStdin.Close()
		s.sshInputStdin = nil
	}
	if s.sshClient != nil {
		s.sshClient.Close()
	}
	s.sshClient = client
	s.activeDisplay = p.Display
	s.activeQuality = p.Quality
	s.activeFPS = p.FPS
	s.remoteXauthority = xauth
	s.remoteWaylandDisplay = gEnv.WaylandDisplay
	s.remoteXDGRuntimeDir = gEnv.XDGRuntimeDir
	s.remoteSessionType = gEnv.SessionType
	s.reconnecting = true
	s.reconnectFailed = false
	kaStop := s.reconnectStop
	s.Unlock()

	// Start SSH keepalive for the newly reconnected session
	go s.startSSHKeepalive(client, kaStop)

	envPrefix := buildRemoteDisplayEnv(p.Display, xauth, gEnv.WaylandDisplay, gEnv.XDGRuntimeDir)

	// Re-check pyautogui and start input agent
	chkSess, err := client.NewSession()
	inputEnabled := false
	if err == nil {
		chkCmd := envPrefix + " python3 -c 'import pyautogui'"
		if errRun := chkSess.Run(chkCmd); errRun == nil {
			inputEnabled = true
		}
		chkSess.Close()
	}
	if inputEnabled {
		inSess, err := client.NewSession()
		if err == nil {
			b64Input := getRemoteInputCode()
			runCmd := fmt.Sprintf("%s python3 -u -c \"import base64; exec(base64.b64decode('%s').decode())\"", envPrefix, b64Input)
			stdin, errIn := inSess.StdinPipe()
			if errIn == nil {
				s.Lock()
				owned := s.sshClient == client
				if owned {
					s.sshInputStdin = stdin
					s.remoteInputEnabled = true
				}
				s.Unlock()
				if !owned {
					stdin.Close()
					inSess.Close()
				} else {
					go func() {
						inSess.Run(runCmd)
						inSess.Close()
						s.Lock()
						if s.sshInputStdin == stdin {
							s.remoteInputEnabled = false
						}
						s.Unlock()
					}()
				}
			}
		}
	} else {
		s.Lock()
		if s.sshClient == client {
			s.remoteInputEnabled = false
		}
		s.Unlock()
	}

	if err := s.startRemoteCapture(client, p.Quality, p.FPS, nil, true, false); err != nil {
		// A newer launch on the same client superseding us is success, not failure.
		if errors.Is(err, errCaptureSkipped) {
			s.Lock()
			ok := s.sshClient == client && s.captureSSHSession != nil
			if ok {
				s.reconnecting = false
				s.reconnectFailed = false
				s.autoReconnectArmed = true
			}
			s.Unlock()
			if ok {
				return nil
			}
		}
		s.Lock()
		if s.sshClient == client {
			if s.captureSession != nil {
				close(s.captureSession)
				s.captureSession = nil
			}
			if s.captureSSHSession != nil {
				s.captureSSHSession.Close()
				s.captureSSHSession = nil
			}
			s.captureGeneration++
			s.streamHealthy = false
			s.latestFrame = nil
			if s.sshInputStdin != nil {
				s.sshInputStdin.Close()
				s.sshInputStdin = nil
			}
			s.sshClient.Close()
			s.sshClient = nil
			s.remoteInputEnabled = false
			s.reconnecting = true
			s.autoReconnectArmed = false
		}
		s.Unlock()
		return fmt.Errorf("failed to start remote capture: %w", err)
	}

	s.Lock()
	if s.sshClient == client {
		s.reconnecting = false
		s.reconnectFailed = false
		s.autoReconnectArmed = true
	}
	s.Unlock()
	return nil
}

func getRemoteCaptureCode(display string, quality, fps int, preferWayland bool) string {
	// Escape display for embedding in the remote Python source string literal.
	dispEsc := strings.ReplaceAll(display, `\`, `\\`)
	dispEsc = strings.ReplaceAll(dispEsc, `'`, `\'`)
	prefer := "False"
	if preferWayland {
		prefer = "True"
	}
	code := fmt.Sprintf(`import os, sys, time, io, subprocess
os.environ['DISPLAY'] = '%s'
prefer_wayland = %s
# Keep WAYLAND_DISPLAY / XDG_RUNTIME_DIR from the SSH launch env (required for grim).
try:
    import mss
    sct = mss.mss()
except Exception as e:
    sys.stderr.write(f"[Remote Capture Error] mss init failed: {e}\n")
    sys.stderr.flush()
    sct = None
from PIL import Image

def try_grim():
    res = subprocess.run(['grim', '-'], capture_output=True)
    if res.returncode == 0 and res.stdout:
        return Image.open(io.BytesIO(res.stdout))
    err = (res.stderr or b'').decode('utf-8', 'replace').strip()
    if err:
        sys.stderr.write(f"[Remote Capture Error] grim failed code {res.returncode}: {err}\n")
    else:
        sys.stderr.write(f"[Remote Capture Error] grim failed code {res.returncode}\n")
    sys.stderr.flush()
    return None

def try_mss():
    if not sct:
        return None
    try:
        if not sct.monitors:
            raise Exception("sct.monitors list is empty")
        monitor = sct.monitors[1] if len(sct.monitors) > 1 else sct.monitors[0]
        sct_img = sct.grab(monitor)
        return Image.frombytes('RGB', sct_img.size, sct_img.bgra, 'raw', 'BGRX')
    except Exception as e:
        sys.stderr.write(f"[Remote Capture Error] mss grab failed: {e}\n")
        sys.stderr.flush()
        return None

def try_imagegrab():
    try:
        from PIL import ImageGrab
        return ImageGrab.grab()
    except Exception as e:
        sys.stderr.write(f"[Remote Capture Error] ImageGrab grab failed: {e}\n")
        sys.stderr.flush()
        return None

def is_mostly_black(im, thresh=8):
    try:
        s = im.resize((32, 18)).convert('L')
        px = list(s.getdata())
        return (sum(px) / max(1, len(px))) < thresh
    except Exception:
        return False

last_capture = 0
interval = 1.0 / %d
wayland_mode = prefer_wayland or bool(os.environ.get('WAYLAND_DISPLAY'))

while True:
    now = time.time()
    if now - last_capture < interval:
        time.sleep(max(0.001, interval - (now - last_capture)))
        continue
    last_capture = time.time()

    img = None
    if wayland_mode:
        try:
            img = try_grim()
        except Exception as e:
            sys.stderr.write(f"[Remote Capture Error] grim failed: {e}\n")
            sys.stderr.flush()
    if not img:
        img = try_mss()
        # On Wayland, mss often returns a solid black X11/XWayland buffer — do not treat as success.
        if img is not None and wayland_mode and is_mostly_black(img):
            sys.stderr.write("[Remote Capture Error] discarding near-black mss frame on Wayland\n")
            sys.stderr.flush()
            img = None
    if not img:
        img = try_imagegrab()
        if img is not None and wayland_mode and is_mostly_black(img):
            sys.stderr.write("[Remote Capture Error] discarding near-black ImageGrab frame on Wayland\n")
            sys.stderr.flush()
            img = None
    if not img and not wayland_mode:
        try:
            img = try_grim()
        except Exception as e:
            sys.stderr.write(f"[Remote Capture Error] grim failed: {e}\n")
            sys.stderr.flush()

    if img:
        try:
            w, h = img.size
            buf = io.BytesIO()
            img.save(buf, format='JPEG', quality=%d)
            jpeg = buf.getvalue()

            sys.stdout.buffer.write(w.to_bytes(2, 'big'))
            sys.stdout.buffer.write(h.to_bytes(2, 'big'))
            sys.stdout.buffer.write(len(jpeg).to_bytes(4, 'big'))
            sys.stdout.buffer.write(jpeg)
            sys.stdout.buffer.flush()
        except Exception:
            pass
    else:
        time.sleep(0.1)

    time.sleep(0.015)
`, dispEsc, prefer, fps, quality)
	return base64.StdEncoding.EncodeToString([]byte(code))
}

// Base64 captures persistent remote input pyautogui simulator
func getRemoteInputCode() string {
	code := `import sys, json, pyautogui
pyautogui.FAILSAFE = False
pyautogui.PAUSE = 0.0

button_map = {
    1: 'left',
    2: 'middle',
    3: 'right',
    'left': 'left',
    'middle': 'middle',
    'right': 'right'
}

key_map = {
    "Return": "enter",
    "Enter": "enter",
    "Tab": "tab",
    "BackSpace": "backspace",
    "Backspace": "backspace",
    "Escape": "escape",
    "Up": "up",
    "Down": "down",
    "Left": "left",
    "Right": "right",
    "Control_L": "ctrl",
    "Control_R": "ctrl",
    "Shift_L": "shift",
    "Shift_R": "shift",
    "Alt_L": "alt",
    "Alt_R": "alt",
    "Super_L": "win",
    "Super_R": "win",
    "Control": "ctrl",
    "Shift": "shift",
    "Alt": "alt",
    "Meta": "win",
    "ArrowUp": "up",
    "ArrowDown": "down",
    "ArrowLeft": "left",
    "ArrowRight": "right",
}

for line in sys.stdin:
    try:
        event = json.loads(line.strip())
        etype = event.get("type")
        if not etype:
            continue
            
        if etype == "mousemove" or etype == "move":
            x = event.get("x")
            y = event.get("y")
            if x is not None and y is not None:
                pyautogui.moveTo(x, y)
                
        elif etype == "mousedown":
            x = event.get("x")
            y = event.get("y")
            btn = button_map.get(event.get("button"), "left")
            if x is not None and y is not None:
                pyautogui.moveTo(x, y)
            pyautogui.mouseDown(button=btn)
            
        elif etype == "mouseup":
            x = event.get("x")
            y = event.get("y")
            btn = button_map.get(event.get("button"), "left")
            if x is not None and y is not None:
                pyautogui.moveTo(x, y)
            pyautogui.mouseUp(button=btn)
            
        elif etype == "click":
            x = event.get("x")
            y = event.get("y")
            btn = event.get("button")
            if btn == 4:
                pyautogui.scroll(1)
            elif btn == 5:
                pyautogui.scroll(-1)
            else:
                btn_str = button_map.get(btn, "left")
                if x is not None and y is not None:
                    pyautogui.click(x, y, button=btn_str)
                else:
                    pyautogui.click(button=btn_str)
                    
        elif etype == "scroll":
            clicks = event.get("clicks", 0)
            pyautogui.scroll(clicks)
            
        elif etype in ("keydown", "keyup"):
            key = event.get("key")
            if key:
                pyautogui_key = key_map.get(key, key.lower())
                if etype == "keydown":
                    pyautogui.keyDown(pyautogui_key)
                else:
                    pyautogui.keyUp(pyautogui_key)
                    
        elif etype == "type":
            text = event.get("text", "")
            pyautogui.write(text)
            
    except Exception as e:
        sys.stderr.write(f"[Remote Input Error] {e}\n")
        sys.stderr.flush()
`
	return base64.StdEncoding.EncodeToString([]byte(code))
}

// Helper to resolve dynamic auth signers
func getSSHAuthSigners(keyPath string) ([]ssh.Signer, error) {
	var signers []ssh.Signer

	// 1. Try SSH Agent first
	if authSock := os.Getenv("SSH_AUTH_SOCK"); authSock != "" {
		if conn, err := net.Dial("unix", authSock); err == nil {
			agentClient := agent.NewClient(conn)
			if agentSigners, err := agentClient.Signers(); err == nil {
				signers = append(signers, agentSigners...)
			}
		}
	}

	// 2. Try explicitly provided private key file
	if keyPath != "" {
		expanded := expandPath(keyPath)
		if data, err := os.ReadFile(expanded); err == nil {
			if signer, err := ssh.ParsePrivateKey(data); err == nil {
				signers = append(signers, signer)
			}
		}
	}

	// 3. Fallback default SSH keys search
	defaults := []string{"~/.ssh/id_rsa", "~/.ssh/id_dsa", "~/.ssh/id_ecdsa", "~/.ssh/id_ed25519"}
	for _, defPath := range defaults {
		expanded := expandPath(defPath)
		if data, err := os.ReadFile(expanded); err == nil {
			if signer, err := ssh.ParsePrivateKey(data); err == nil {
				signers = append(signers, signer)
			}
		}
	}

	if len(signers) == 0 {
		return nil, fmt.Errorf("no valid signers resolved")
	}
	return signers, nil
}

// Check remote python capturing dependencies and perform auto-installation if required
func verifyAndInstallDependencies(client *ssh.Client, password string) {
	log.Println("[SSH Client] Checking remote dependencies (pyautogui, mss, Pillow)...")

	session, err := client.NewSession()
	if err != nil {
		return
	}
	defer session.Close()

	// Verify Pillow & mss & pyautogui availability
	checkCmd := "python3 -c 'import mss, PIL; import importlib.util; exit(0 if importlib.util.find_spec(\"pyautogui\") else 1)' 2>/dev/null"
	err = session.Run(checkCmd)
	if err == nil {
		log.Println("[SSH Client] All remote dependencies (pyautogui, mss, Pillow) are already installed.")
		return
	}

	log.Println("[SSH Client] Remote dependencies missing. Running auto-installer via pip...")
	session2, err := client.NewSession()
	if err != nil {
		return
	}
	defer session2.Close()

	pipCmd := "python3 -m pip install mss Pillow pyautogui --break-system-packages --user"
	if err2 := session2.Run(pipCmd); err2 == nil {
		log.Println("[SSH Client] Dependencies successfully installed via pip!")
		return
	}

	log.Println("[SSH Client] Pip failed. Attempting system installation via apt-get...")
	session3, err := client.NewSession()
	if err != nil {
		return
	}
	defer session3.Close()

	var aptCmd string
	if password != "" {
		escaped := strings.ReplaceAll(password, "'", "'\\''")
		aptCmd = fmt.Sprintf("echo '%s' | sudo -S apt-get update && echo '%s' | sudo -S apt-get install -y python3-pip python3-pil python3-mss python3-pyautogui", escaped, escaped)
	} else {
		aptCmd = "sudo -n apt-get update && sudo -n apt-get install -y python3-pip python3-pil python3-mss python3-pyautogui"
	}
	session3.Run(aptCmd)
}

// Serve HTTP Request Handlers
func handleIndex(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html")
	w.Write(indexHTML)
}

func handleFrame(w http.ResponseWriter, r *http.Request) {
	clientIP := getClientIP(r)
	state.Lock()
	approved := state.approvedIPs[clientIP] || isOwner(r.RemoteAddr)
	frame := state.latestFrame
	connected := state.sshClient != nil || state.directConn != nil
	state.Unlock()

	if !approved {
		http.Error(w, "Access Denied", http.StatusForbidden)
		return
	}

	if !connected || frame == nil {
		http.Error(w, "Frame offline", http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Content-Length", strconv.Itoa(len(frame)))
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	w.Write(frame)
}

func handleStatus(w http.ResponseWriter, r *http.Request) {
	state.Lock()
	defer state.Unlock()

	clientIP := getClientIP(r)
	approved := state.approvedIPs[clientIP] || isOwner(r.RemoteAddr)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"connected":        state.sshClient != nil,
		"direct_connected": state.directConn != nil,
		"input_enabled":    state.remoteInputEnabled,
		"width":            state.latestWidth,
		"height":           state.latestHeight,
		"fps":              state.activeFPS,
		"quality":          state.activeQuality,
		"stream_healthy":   state.streamHealthy && (state.sshClient != nil || state.directConn != nil),
		"is_owner":         isOwner(r.RemoteAddr),
		"approved":         approved,
		"reconnecting":     state.reconnecting,
		"reconnect_failed": state.reconnectFailed,
	})
}

// Delete a connection profile by target+display key
func deleteHistory(target, display string) {
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	history := loadHistory()
	filtered := make([]Profile, 0, len(history))
	for _, p := range history {
		if p.Target != target || p.Display != display {
			filtered = append(filtered, p)
		}
	}
	data, err := json.MarshalIndent(filtered, "", "    ")
	if err != nil {
		return
	}
	os.WriteFile(filepath.Join(home, ".remote_viewer_history.json"), data, 0644)
}

func handleHistory(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch r.Method {
	case http.MethodGet:
		json.NewEncoder(w).Encode(loadHistory())

	case http.MethodPut:
		// Upsert a profile (create or update by target+display key)
		var p Profile
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		saveHistory(p)
		w.Write([]byte(`{"status":"ok"}`))

	case http.MethodDelete:
		// Delete a profile by target+display
		var req struct {
			Target  string `json:"target"`
			Display string `json:"display"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		deleteHistory(req.Target, req.Display)
		w.Write([]byte(`{"status":"ok"}`))

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func handleConnect(w http.ResponseWriter, r *http.Request) {
	var params struct {
		Target            string `json:"target"`
		Display           string `json:"display"`
		Password          string `json:"password"`
		KeyPath           string `json:"key_path"`
		Quality           int    `json:"quality"`
		FPS               int    `json:"fps"`
		Rotation          int    `json:"rotation"`
		ScaleMode         string `json:"scale_mode"`
		SavePassword      bool   `json:"save_password"`
		EncryptedPassword string `json:"encrypted_password"`
	}

	log.Println("[Connect] Received /connect request")

	if err := json.NewDecoder(r.Body).Decode(&params); err != nil {
		log.Printf("[Connect] Failed to decode request body: %v", err)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	log.Printf("[Connect] Target=%q Display=%q Quality=%d FPS=%d Rotation=%d HasPassword=%v KeyPath=%q",
		params.Target, params.Display, params.Quality, params.FPS, params.Rotation,
		params.Password != "", params.KeyPath)

	// Save profile immediately so offline hosts still appear in history
	prof := Profile{
		Target:    params.Target,
		Display:   params.Display,
		Rotation:  strconv.Itoa(params.Rotation),
		KeyPath:   params.KeyPath,
		Quality:   params.Quality,
		FPS:       params.FPS,
		ScaleMode: params.ScaleMode,
	}
	if params.SavePassword && params.Password != "" {
		enc, err := encryptPassword(params.Password)
		if err == nil {
			prof.EncryptedPassword = enc
		}
	}
	saveHistory(prof)

	state.CleanupSSH()

	username := "pi"
	host := params.Target
	if strings.Contains(params.Target, "@") {
		parts := strings.SplitN(params.Target, "@", 2)
		username = parts[0]
		host = parts[1]
	}

	// Re-verify port suffix
	if !strings.Contains(host, ":") {
		host = host + ":22"
	}

	var authMethods []ssh.AuthMethod
	effectivePassword := params.Password
	if effectivePassword == "" && params.EncryptedPassword != "" {
		decrypted, err := decryptPassword(params.EncryptedPassword)
		if err == nil {
			effectivePassword = decrypted
		}
	}
	if effectivePassword != "" {
		authMethods = append(authMethods, ssh.Password(effectivePassword))
		log.Println("[Connect] Auth: password")
	}

	// Retrieve signers
	signers, err := getSSHAuthSigners(params.KeyPath)
	if err == nil && len(signers) > 0 {
		authMethods = append(authMethods, ssh.PublicKeys(signers...))
		log.Printf("[Connect] Auth: %d SSH key(s)", len(signers))
	} else if err != nil {
		log.Printf("[Connect] SSH key loading warning: %v", err)
	}

	if len(authMethods) == 0 {
		log.Println("[Connect] No auth methods available — rejecting")
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{
			"status":  "error",
			"message": "No valid authentication methods (password or keys) available.",
		})
		return
	}

	config := &ssh.ClientConfig{
		User:            username,
		Auth:            authMethods,
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         10 * time.Second,
	}

	log.Printf("[SSH Client] Connecting to %s@%s...\n", username, host)
	client, err := ssh.Dial("tcp", host, config)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		errStr := err.Error()
		if strings.Contains(errStr, "unable to authenticate") {
			json.NewEncoder(w).Encode(map[string]string{
				"status":  "need_password",
				"message": "SSH authentication failed. Please provide a password.",
			})
			return
		}
		json.NewEncoder(w).Encode(map[string]string{
			"status":  "error",
			"message": fmt.Sprintf("SSH connection failure: %v", err),
		})
		return
	}

	state.Lock()
	state.sshClient = client
	state.activeDisplay = params.Display
	state.activeQuality = params.Quality
	state.activeFPS = params.FPS
	// Store params for automatic reconnection (password kept in-memory only)
	state.lastParams = &reconnectParams{
		Target:   params.Target,
		Display:  params.Display,
		Password: effectivePassword,
		KeyPath:  params.KeyPath,
		Quality:  params.Quality,
		FPS:      params.FPS,
		Rotation: params.Rotation,
	}
	state.reconnectStop = make(chan struct{})
	state.reconnecting = false
	state.reconnectFailed = false
	kaStop := state.reconnectStop
	state.Unlock()

	// Start SSH keepalive — detects silent network drops that TCP alone misses
	go state.startSSHKeepalive(client, kaStop)

	// Install remote deps (use effectivePassword so saved/encrypted passwords work with sudo)
	verifyAndInstallDependencies(client, effectivePassword)

	gEnv := resolveRemoteGraphicalEnv(client, username)
	ensureRemoteGrim(client, effectivePassword, gEnv.WaylandDisplay != "" || gEnv.SessionType == "wayland")
	state.Lock()
	state.remoteXauthority = gEnv.Xauthority
	state.remoteWaylandDisplay = gEnv.WaylandDisplay
	state.remoteXDGRuntimeDir = gEnv.XDGRuntimeDir
	state.remoteSessionType = gEnv.SessionType
	state.Unlock()

	envPrefix := buildRemoteDisplayEnv(params.Display, gEnv.Xauthority, gEnv.WaylandDisplay, gEnv.XDGRuntimeDir)

	// Verify pyautogui remote injection
	chkSess, err := client.NewSession()
	var inputEnabled bool
	if err == nil {
		chkCmd := envPrefix + " python3 -c 'import pyautogui'"
		if errRun := chkSess.Run(chkCmd); errRun == nil {
			inputEnabled = true
		}
		chkSess.Close()
	}

	if inputEnabled {
		inSess, err := client.NewSession()
		if err == nil {
			b64Input := getRemoteInputCode()
			runCmd := fmt.Sprintf("%s python3 -u -c \"import base64; exec(base64.b64decode('%s').decode())\"", envPrefix, b64Input)
			stdin, errIn := inSess.StdinPipe()
			if errIn == nil {
				state.Lock()
				state.sshInputStdin = stdin
				state.remoteInputEnabled = true
				state.Unlock()
				// Run input simulator asynchronously
				go func() {
					inSess.Run(runCmd)
					inSess.Close()
					state.Lock()
					state.remoteInputEnabled = false
					state.Unlock()
				}()
			}
		}
	} else {
		log.Println("[Warning] 'pyautogui' was not found on the remote host. Inputs disabled.")
	}

	// Deploy unbuffered screen capturer agent (does not clear SSH session)
	if err := state.startRemoteCapture(client, params.Quality, params.FPS, nil, true, false); err != nil {
		// Superseded by a newer launch on the same client — not a connect failure.
		if errors.Is(err, errCaptureSkipped) {
			state.Lock()
			ok := state.sshClient == client && state.captureSSHSession != nil
			if ok {
				state.autoReconnectArmed = true
			}
			state.Unlock()
			if ok {
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
				return
			}
		}
		// Always tear down connect state even if keepalive already closed the
		// underlying client — cancels reconnectStop and clears lastParams arming.
		state.CleanupSSH()
		client.Close()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{
			"status":  "error",
			"message": "SSH connected but failed to start the remote capture agent.",
		})
		return
	}

	state.Lock()
	if state.sshClient == client {
		state.autoReconnectArmed = true
	}
	state.Unlock()

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

// readLine reads exactly one line (up to '\n') from a connection byte by byte,
// ensuring we never consume bytes past the newline into a buffer.
func readLine(conn net.Conn) (string, error) {
	var buf bytes.Buffer
	for {
		var b [1]byte
		_, err := conn.Read(b[:])
		if err != nil {
			return "", err
		}
		if b[0] == '\n' {
			break
		}
		buf.WriteByte(b[0])
	}
	return buf.String(), nil
}

func handleConnectDirect(w http.ResponseWriter, r *http.Request) {
	var params struct {
		Host     string `json:"host"`
		Port     int    `json:"port"`
		Password string `json:"password"`
	}

	log.Println("[Direct] Received /connect-direct request")

	if err := json.NewDecoder(r.Body).Decode(&params); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if params.Host == "" {
		http.Error(w, "host required", http.StatusBadRequest)
		return
	}
	if params.Port == 0 {
		params.Port = 5901
	}

	state.CleanupDirect()

	addr := net.JoinHostPort(params.Host, fmt.Sprintf("%d", params.Port))
	log.Printf("[Direct] Connecting to %s", addr)
	conn, err := net.DialTimeout("tcp", addr, 10*time.Second)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"status": "error", "message": fmt.Sprintf("Connection failed: %v", err)})
		return
	}

	// Send auth handshake
	authMsg := map[string]string{"type": "auth", "password": params.Password}
	authData, _ := json.Marshal(authMsg)
	if _, err := fmt.Fprintf(conn, "%s\n", authData); err != nil {
		conn.Close()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"status": "error", "message": "Failed to send auth"})
		return
	}

	// Read auth response one line at a time (never over-consume from TCP stream)
	conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	line, err := readLine(conn)
	conn.SetReadDeadline(time.Time{})
	if err != nil {
		conn.Close()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"status": "error", "message": "No auth response from host"})
		return
	}

	var authResp struct {
		Status  string `json:"status"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal([]byte(line), &authResp); err != nil || authResp.Status != "ok" {
		conn.Close()
		msg := "Auth rejected by host"
		if authResp.Message != "" {
			msg = authResp.Message
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"status": "error", "message": msg})
		return
	}

	log.Println("[Direct] Auth successful, starting frame relay")

	// Store connection in state
	state.Lock()
	if state.directStop != nil {
		close(state.directStop)
	}
	state.directConn = conn
	state.directStop = make(chan struct{})
	state.remoteInputEnabled = true
	state.captureGeneration++
	generation := state.captureGeneration
	state.streamHealthy = false
	state.latestFrame = nil
	capChan := state.directStop
	state.Unlock()

	// Start frame relay goroutine (reads binary frames from TCP conn)
	// When the connection drops unexpectedly, clean up state automatically
	go func() {
		state.ReadCaptureFrames(conn, capChan, generation)
		state.Lock()
		if state.directConn == conn {
			state.directConn = nil
			state.latestFrame = nil
			state.streamHealthy = false
			state.remoteInputEnabled = false
		}
		state.Unlock()
	}()

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

func handleInputDirect(w http.ResponseWriter, r *http.Request) {
	state.Lock()
	conn := state.directConn
	state.Unlock()

	if conn == nil {
		http.Error(w, "No direct TCP connection", http.StatusBadRequest)
		return
	}

	// Read event and write as JSON line to TCP connection
	data, err := io.ReadAll(r.Body)
	if err == nil {
		line := strings.TrimSpace(strings.ReplaceAll(string(data), "\n", " ")) + "\n"
		conn.Write([]byte(line))
	}

	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"status": "ok"}`))
}

func handleDisconnect(w http.ResponseWriter, r *http.Request) {
	state.CleanupSSH()
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"status": "ok"}`))
}

func handleDisconnectDirect(w http.ResponseWriter, r *http.Request) {
	state.CleanupDirect()
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"status": "ok"}`))
}

func screenshotDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(os.TempDir(), ".remote_viewer_screenshots")
	}
	return filepath.Join(home, ".remote_viewer_screenshots")
}

func sanitizeName(name string) string {
	return strings.NewReplacer("@", "_", ".", "_", ":", "_", "/", "_", " ", "_").Replace(name)
}

func encryptionKey() []byte {
	data, err := os.ReadFile("/etc/machine-id")
	if err != nil {
		h, _ := os.Hostname()
		data = []byte(h)
	}
	h := sha256.Sum256(data)
	return h[:]
}

func encryptPassword(plaintext string) (string, error) {
	key := encryptionKey()
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	ciphertext := gcm.Seal(nonce, nonce, []byte(plaintext), nil)
	return base64.StdEncoding.EncodeToString(ciphertext), nil
}

func decryptPassword(encoded string) (string, error) {
	key := encryptionKey()
	ciphertext, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonceSize := gcm.NonceSize()
	if len(ciphertext) < nonceSize {
		return "", fmt.Errorf("ciphertext too short")
	}
	nonce, data := ciphertext[:nonceSize], ciphertext[nonceSize:]
	plaintext, err := gcm.Open(nil, nonce, data, nil)
	if err != nil {
		return "", err
	}
	return string(plaintext), nil
}

func handleScreenshot(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Target  string `json:"target"`
		Display string `json:"display"`
		Image   string `json:"image"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	data, err := base64.StdEncoding.DecodeString(req.Image)
	if err != nil {
		http.Error(w, "invalid image data", http.StatusBadRequest)
		return
	}
	safeName := sanitizeName(req.Target+"_"+req.Display) + ".png"
	if err := os.WriteFile(filepath.Join(screenshotDir(), safeName), data, 0644); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

func handleScreenshots(w http.ResponseWriter, r *http.Request) {
	profiles := loadHistory()
	type entry struct {
		Target  string `json:"target"`
		Display string `json:"display"`
		URL     string `json:"url"`
	}
	var result []entry
	seen := make(map[string]bool)
	for _, p := range profiles {
		if seen[p.Target] {
			continue
		}
		seen[p.Target] = true
		safeName := sanitizeName(p.Target+"_"+p.Display) + ".png"
		if _, err := os.Stat(filepath.Join(screenshotDir(), safeName)); err == nil {
			result = append(result, entry{
				Target:  p.Target,
				Display: p.Display,
				URL:     "/captures/" + safeName,
			})
		}
		if len(result) >= 3 {
			break
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(result)
}

func handlePing(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Target string `json:"target"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	host := req.Target
	if strings.Contains(host, "@") {
		parts := strings.SplitN(host, "@", 2)
		host = parts[1]
	}
	if !strings.Contains(host, ":") {
		host = host + ":22"
	}
	conn, err := net.DialTimeout("tcp", host, 3*time.Second)
	online := err == nil
	if conn != nil {
		conn.Close()
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]bool{"online": online})
}

func handleInput(w http.ResponseWriter, r *http.Request) {
	clientIP := getClientIP(r)
	state.Lock()
	approved := state.approvedIPs[clientIP] || isOwner(r.RemoteAddr)
	stdin := state.sshInputStdin
	directConn := state.directConn
	state.Unlock()

	if !approved {
		http.Error(w, "Access Denied", http.StatusForbidden)
		return
	}

	// Read event
	data, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	line := strings.TrimSpace(strings.ReplaceAll(string(data), "\n", " ")) + "\n"

	// Try SSH first, then direct TCP, then error
	if stdin != nil {
		stdin.Write([]byte(line))
	} else if directConn != nil {
		directConn.Write([]byte(line))
	} else {
		http.Error(w, "Remote input simulator offline", http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"status": "ok"}`))
}

func handleSettings(w http.ResponseWriter, r *http.Request) {
	clientIP := getClientIP(r)
	state.Lock()
	approved := state.approvedIPs[clientIP] || isOwner(r.RemoteAddr)
	client := state.sshClient
	curQ := state.activeQuality
	curF := state.activeFPS
	state.Unlock()

	w.Header().Set("Content-Type", "application/json")
	if !approved {
		http.Error(w, "Access Denied", http.StatusForbidden)
		return
	}

	if client == nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status":  "error",
			"message": "No active session",
			"quality": curQ,
			"fps":     curF,
		})
		return
	}

	var settings struct {
		Quality int `json:"quality"`
		FPS     int `json:"fps"`
	}
	if err := json.NewDecoder(r.Body).Decode(&settings); err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status":  "error",
			"message": err.Error(),
			"quality": curQ,
			"fps":     curF,
		})
		return
	}

	q := curQ
	f := curF
	if settings.Quality > 0 {
		q = settings.Quality
	}
	if settings.FPS > 0 {
		f = settings.FPS
	}
	// Clamp to UI ranges so untrusted clients cannot force extreme redeploys.
	if q < 10 {
		q = 10
	}
	if q > 100 {
		q = 100
	}
	if f < 5 {
		f = 5
	}
	if f > 60 {
		f = 60
	}

	// Redeploy capture WITHOUT tearing down SSH; quality/fps commit only on success.
	if err := state.startRemoteCapture(client, q, f, nil, true, false); err != nil {
		state.Lock()
		rq, rf := state.activeQuality, state.activeFPS
		state.Unlock()
		log.Printf("[Server] Failed to redeploy capture agent: %v", err)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status":  "error",
			"message": "Failed to redeploy remote capture with new settings.",
			"quality": rq,
			"fps":     rf,
		})
		return
	}

	state.Lock()
	rq, rf := state.activeQuality, state.activeFPS
	state.Unlock()
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":  "ok",
		"quality": rq,
		"fps":     rf,
	})
}

// Tailscale Helpers & Integrations
func checkTailscaleInstalled() bool {
	_, err := exec.LookPath("tailscale")
	return err == nil
}

func getTailscaleStatus() map[string]interface{} {
	if !checkTailscaleInstalled() {
		hostname, _ := os.Hostname()
		return map[string]interface{}{"installed": false, "connected": false, "ip": nil, "name": hostname}
	}

	out, err := exec.Command("tailscale", "status", "--json").Output()
	if err == nil {
		var data map[string]interface{}
		if errJson := json.Unmarshal(out, &data); errJson == nil {
			selfNode, _ := data["Self"].(map[string]interface{})
			connected := data["BackendState"] == "Running"
			ipsList, _ := selfNode["TailscaleIPs"].([]interface{})
			var ip interface{}
			if len(ipsList) > 0 {
				ip = ipsList[0]
			}
			hostname, _ := selfNode["HostName"].(string)
			if hostname == "" {
				hostname, _ = os.Hostname()
			}
			return map[string]interface{}{
				"installed":     true,
				"connected":     connected,
				"ip":            ip,
				"name":          hostname,
				"backend_state": data["BackendState"],
			}
		}
	}

	outIp, err := exec.Command("tailscale", "ip").Output()
	if err == nil {
		ip := strings.TrimSpace(string(outIp))
		hostname, _ := os.Hostname()
		return map[string]interface{}{"installed": true, "connected": true, "ip": ip, "name": hostname}
	}

	hostname, _ := os.Hostname()
	return map[string]interface{}{"installed": true, "connected": false, "ip": nil, "name": hostname}
}

func handleTailscaleStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	status := getTailscaleStatus()
	state.Lock()
	status["auth_url"] = state.tailscaleAuthURL
	state.Unlock()
	json.NewEncoder(w).Encode(status)
}

func handleTailscaleInstall(w http.ResponseWriter, r *http.Header) {
	// Trigger tailscale installer bootstrap command in background
	go func() {
		log.Println("[Tailscale Install] Bootstrapping installer command...")
		cmd := exec.Command("sh", "-c", "curl -fsSL https://tailscale.com/install.sh | sh")
		cmd.Run()
		log.Println("[Tailscale Install] Installation script completed.")
	}()
}

func handleTailscaleLogin(w http.ResponseWriter, r *http.Request) {
	go func() {
		log.Println("[Tailscale Login] Running tailscale up --ssh...")
		cmd := exec.Command("tailscale", "up", "--ssh")
		stderr, err := cmd.StderrPipe()
		if err != nil {
			return
		}
		cmd.Start()

		buf := make([]byte, 1024)
		for {
			n, errRead := stderr.Read(buf)
			if errRead != nil {
				break
			}
			line := string(buf[:n])
			log.Printf("[Tailscale Login Output] %s\n", strings.TrimSpace(line))
			if strings.Contains(line, "https://login.tailscale.com") {
				words := strings.Fields(line)
				for _, w := range words {
					if strings.HasPrefix(w, "https://login.tailscale.com") {
						state.Lock()
						state.tailscaleAuthURL = strings.TrimSpace(w)
						state.Unlock()
						log.Printf("[Tailscale Login] Found OAuth Login URL: %s\n", state.tailscaleAuthURL)
						break
					}
				}
			}
		}
		cmd.Wait()
		log.Println("[Tailscale Login] Process exited.")
	}()

	state.Lock()
	state.tailscaleAuthURL = ""
	state.Unlock()

	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"status": "ok"}`))
}

// P2P Guest Approval System
func handleGuestRequest(w http.ResponseWriter, r *http.Request) {
	clientIP := getClientIP(r)
	var params struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&params); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	state.Lock()
	state.pendingRequests[clientIP] = params.Name
	state.Unlock()

	log.Printf("[P2P Server] Guest Access Request from '%s' (IP: %s)\n", params.Name, clientIP)

	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"status": "pending"}`))
}

func handleGuestApprove(w http.ResponseWriter, r *http.Request) {
	if !isOwner(r.RemoteAddr) {
		http.Error(w, "Access Denied", http.StatusForbidden)
		return
	}

	var params struct {
		IP      string `json:"ip"`
		Approve bool   `json:"approve"`
	}
	if err := json.NewDecoder(r.Body).Decode(&params); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	state.Lock()
	defer state.Unlock()

	if name, ok := state.pendingRequests[params.IP]; ok {
		delete(state.pendingRequests, params.IP)
		if params.Approve {
			state.approvedIPs[params.IP] = true
			log.Printf("[P2P Server] Host APPROVED guest screen access: %s (IP: %s)\n", name, params.IP)
		} else {
			log.Printf("[P2P Server] Host DENIED guest screen access: %s (IP: %s)\n", name, params.IP)
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"status": "ok"}`))
}

func handleGuestActiveRequests(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	if !isOwner(r.RemoteAddr) {
		w.Write([]byte(`{"requests": []}`))
		return
	}

	state.Lock()
	reqList := []map[string]string{}
	for ip, name := range state.pendingRequests {
		reqList = append(reqList, map[string]string{"ip": ip, "name": name})
	}
	state.Unlock()

	json.NewEncoder(w).Encode(map[string]interface{}{"requests": reqList})
}

func handleGuestCheckStatus(w http.ResponseWriter, r *http.Request) {
	clientIP := getClientIP(r)
	state.Lock()
	approved := state.approvedIPs[clientIP] || isOwner(r.RemoteAddr)
	state.Unlock()

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]bool{"approved": approved})
}

func freePort(preferred int) int {
	// Try the preferred port first, then let the OS pick a free one
	for _, p := range []int{preferred, 0} {
		l, err := net.Listen("tcp", fmt.Sprintf(":%d", p))
		if err == nil {
			port := l.Addr().(*net.TCPAddr).Port
			l.Close()
			return port
		}
	}
	log.Fatal("[Server] Could not find a free port")
	return 0
}

func main() {
	portFlag := flag.Int("port", 5000, "Local Web server port")
	noGUI := flag.Bool("no-gui", false, "Launch without native window (browser-only mode)")
	hostFlag := flag.Bool("host", false, "Run in host mode (accept direct TCP connections)")
	hostPortFlag := flag.Int("host-port", 5901, "Port for host mode TCP listener")
	hostPasswordFlag := flag.String("host-password", "", "Password for host mode (empty = console confirm)")
	flag.Parse()

	port := freePort(*portFlag)

	os.MkdirAll(screenshotDir(), 0755)

	// Start host mode if requested (TCP listener for direct connections)
	if *hostFlag {
		go func() {
			log.Printf("[Host] Starting host mode on port %d (password mode: %v)", *hostPortFlag, *hostPasswordFlag != "")
			if err := startHost(*hostPortFlag, *hostPasswordFlag); err != nil {
				log.Fatalf("[Host] Host mode failed: %v", err)
			}
		}()
	}

	// Route Handlers Configuration
	http.HandleFunc("/", handleIndex)
	http.HandleFunc("/frame", handleFrame)
	http.HandleFunc("/status", handleStatus)
	http.HandleFunc("/history", handleHistory)
	http.HandleFunc("/connect", handleConnect)
	http.HandleFunc("/disconnect", handleDisconnect)
	http.HandleFunc("/screenshot", handleScreenshot)
	http.HandleFunc("/screenshots", handleScreenshots)
	http.Handle("/captures/", http.StripPrefix("/captures/", http.FileServer(http.Dir(screenshotDir()))))
	http.HandleFunc("/ping", handlePing)
	http.HandleFunc("/input", handleInput)
	http.HandleFunc("/connect-direct", handleConnectDirect)
	http.HandleFunc("/input-direct", handleInputDirect)
	http.HandleFunc("/disconnect-direct", handleDisconnectDirect)
	http.HandleFunc("/settings", handleSettings)
	http.HandleFunc("/tailscale/status", handleTailscaleStatus)
	http.HandleFunc("/tailscale/install", func(w http.ResponseWriter, r *http.Request) {
		handleTailscaleInstall(w, &r.Header)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status": "ok"}`))
	})
	http.HandleFunc("/tailscale/login", handleTailscaleLogin)
	http.HandleFunc("/guest/request", handleGuestRequest)
	http.HandleFunc("/guest/approve", handleGuestApprove)
	http.HandleFunc("/guest/active_requests", handleGuestActiveRequests)
	http.HandleFunc("/guest/check_status", handleGuestCheckStatus)

	fmt.Println("\n" + strings.Repeat("=", 60))
	fmt.Printf(" ANTIGRAVITY REMOTE VIEWER / HOST (v2.3.0)\n")
	fmt.Println(strings.Repeat("=", 60))
	if *hostFlag {
		fmt.Printf(" Host mode active on port %d (password: %v)\n", *hostPortFlag, *hostPasswordFlag != "")
	}
	fmt.Printf(" Web UI: http://localhost:%d\n", port)
	fmt.Printf(" Press Ctrl+C to terminate.\n")
	fmt.Println(strings.Repeat("=", 60) + "\n")

	addr := fmt.Sprintf(":%d", port)
	url := fmt.Sprintf("http://localhost:%d", port)

	listener, err := net.Listen("tcp", addr)
	if err != nil {
		log.Fatalf("[Server] Failed to bind port %d: %v", port, err)
	}

	if *noGUI {
		// Browser-only fallback mode
		go func() {
			time.Sleep(500 * time.Millisecond)
			log.Printf("[Server] Opening in browser: %s\n", url)
			exec.Command("xdg-open", url).Start()
		}()
		log.Fatal(http.Serve(listener, nil))
		return
	}

	// Start HTTP server in background
	go func() {
		if err := http.Serve(listener, nil); err != nil {
			log.Fatalf("[Server] HTTP server error: %v", err)
		}
	}()

	// Poll until the server is actually accepting connections before opening the window
	for i := 0; i < 50; i++ {
		conn, err := net.DialTimeout("tcp", fmt.Sprintf("localhost:%d", port), 50*time.Millisecond)
		if err == nil {
			conn.Close()
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Open native window (platform-specific implementation)
	openWindow("Antigravity Remote Viewer", url, 1280, 800)
}
