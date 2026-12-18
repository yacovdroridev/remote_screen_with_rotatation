package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

func startHost(port int, password string) error {
	listener, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		return err
	}
	defer listener.Close()

	log.Printf("[Host] Listening on port %d (confirm mode: %v)", port, password == "")
	for {
		conn, err := listener.Accept()
		if err != nil {
			log.Printf("[Host] Accept error: %v", err)
			continue
		}
		go handleHostConn(conn, password)
	}
}

type hostAuthMsg struct {
	Type     string `json:"type"`
	Password string `json:"password"`
}

func handleHostConn(conn net.Conn, password string) {
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(30 * time.Second))

	reader := bufio.NewReader(conn)
	line, err := reader.ReadString('\n')
	if err != nil {
		return
	}

	var msg hostAuthMsg
	if err := json.Unmarshal([]byte(line), &msg); err != nil || msg.Type != "auth" {
		writeJSON(conn, map[string]string{"status": "error", "message": "invalid auth"})
		return
	}

	if password != "" {
		if msg.Password != password {
			writeJSON(conn, map[string]string{"status": "error", "message": "wrong password"})
			return
		}
	} else {
		if !confirmRequest(conn.RemoteAddr().String()) {
			writeJSON(conn, map[string]string{"status": "error", "message": "user denied"})
			return
		}
	}

	writeJSON(conn, map[string]string{"status": "ok"})
	conn.SetDeadline(time.Time{})

	var wg sync.WaitGroup
	wg.Add(2)

	capR, capW := io.Pipe()
	inR, inW := io.Pipe()

	go func() {
		defer wg.Done()
		relayCapture(conn, capR)
	}()
	go func() {
		defer wg.Done()
		relayInput(reader, inW)
	}()

	go runPythonCapture(capW)
	go runPythonInput(inR)

	wg.Wait()
}

func confirmRequest(remote string) bool {
	log.Printf("[Host] Connection request from %s", remote)
	fmt.Printf("\n🔒 Allow remote connection from %s? (y/n): ", remote)
	var a string
	fmt.Scanln(&a)
	return strings.ToLower(strings.TrimSpace(a)) == "y"
}

func relayCapture(w io.Writer, r io.Reader) {
	buf := make([]byte, 65536)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func relayInput(r *bufio.Reader, w io.WriteCloser) {
	defer w.Close()
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		if !strings.Contains(line, `"ping"`) {
			w.Write([]byte(line))
		}
	}
}

func runPythonCapture(w io.WriteCloser) {
	defer w.Close()
	preferWayland := os.Getenv("WAYLAND_DISPLAY") != "" ||
		strings.EqualFold(os.Getenv("XDG_SESSION_TYPE"), "wayland")
	code := getRemoteCaptureCode(os.Getenv("DISPLAY"), 75, 15, preferWayland)
	cmd := exec.Command("python3", "-u", "-c",
		fmt.Sprintf("import base64,sys; exec(base64.b64decode('%s').decode())", code))
	cmd.Stdout = w
	cmd.Stderr = os.Stderr
	// Inherit WAYLAND_DISPLAY / XDG_RUNTIME_DIR from the host desktop session.
	cmd.Env = os.Environ()
	if err := cmd.Run(); err != nil {
		log.Printf("[Host] Capture exited: %v", err)
	}
}

func runPythonInput(r io.Reader) {
	code := getRemoteInputCode()
	cmd := exec.Command("python3", "-u", "-c",
		fmt.Sprintf("import base64,sys; exec(base64.b64decode('%s').decode())", code))
	cmd.Stdin = r
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		log.Printf("[Host] Input exited: %v", err)
	}
}

func writeJSON(w io.Writer, v interface{}) {
	data, _ := json.Marshal(v)
	w.Write(data)
	w.Write([]byte("\n"))
}
