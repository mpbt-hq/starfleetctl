// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package web

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/metux/starfleetctl/internal/session"
)

func startWebRestartTestSupervisor(t *testing.T, root, shipID, response string) (<-chan string, <-chan error) {
	t.Helper()
	socketPath := session.SocketPath(root, shipID)
	if err := os.MkdirAll(filepath.Dir(socketPath), 0o755); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listen on supervisor socket: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	commands := make(chan string, 1)
	errors := make(chan error, 1)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				errors <- err
				return
			}
			_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
			line, err := bufio.NewReader(conn).ReadString('\n')
			if err != nil {
				_ = conn.Close()
				errors <- err
				return
			}
			command := strings.TrimSpace(line)
			if command == "STATUS" {
				_, err = fmt.Fprintln(conn, "RUNNING pid=123 model=meta-model/test-model")
				_ = conn.Close()
				if err != nil {
					errors <- err
					return
				}
				continue
			}
			commands <- command
			_, err = fmt.Fprintln(conn, response)
			_ = conn.Close()
			errors <- err
			return
		}
	}()
	return commands, errors
}

func TestAPIShipRestartUsesSupervisorControlSocket(t *testing.T) {
	root := t.TempDir()
	const shipID = "TestShip"
	configPath := filepath.Join(root, ".starfleet-ai", "conf", "model-proxy.yaml")
	if err := os.MkdirAll(filepath.Dir(configPath), 0o755); err != nil {
		t.Fatal(err)
	}
	modelConfig := `model_proxy:
  providers:
    - id: meta-model
      type: meta-model
  strategies:
    - id: test-model
      strategy: single
      models:
        - id: upstream-test-model
          provider: test-upstream
`
	if err := os.WriteFile(configPath, []byte(modelConfig), 0o644); err != nil {
		t.Fatal(err)
	}
	commands, errors := startWebRestartTestSupervisor(t, root, shipID, "OK model=meta-model/test-model pid=123")
	server := &Server{Root: root}
	req := httptest.NewRequest(http.MethodPost, "/api/ship/"+shipID+"/restart", bytes.NewBufferString(`{"model":"meta-model/test-model"}`))
	req.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()

	server.apiShipDispatch(recorder, req)

	if recorder.Code != http.StatusOK {
		t.Fatalf("restart response status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	var response struct {
		OK     bool   `json:"ok"`
		ShipID string `json:"ship_id"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode restart response: %v", err)
	}
	if !response.OK || response.ShipID != shipID {
		t.Fatalf("restart response = %+v, want ok=true ship_id=%q", response, shipID)
	}
	select {
	case got := <-commands:
		if got != "RESTART model=meta-model/test-model" {
			t.Fatalf("supervisor command = %q, want model-specific RESTART", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("web handler did not send a command to the supervisor socket")
	}
	if err := <-errors; err != nil {
		t.Fatalf("fake supervisor exchange: %v", err)
	}
}

func TestAPIShipRestartReportsUnsupportedSession(t *testing.T) {
	server := &Server{Root: t.TempDir()}
	req := httptest.NewRequest(http.MethodPost, "/api/ship/TestShip/restart", nil)
	recorder := httptest.NewRecorder()

	server.apiShipDispatch(recorder, req)

	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("restart response status = %d, want %d; body = %s", recorder.Code, http.StatusInternalServerError, recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), "no in-PTY restart supervisor") {
		t.Fatalf("restart error = %s, want explicit unsupported-mode diagnostic", recorder.Body.String())
	}
}

// TestShipDetailIncludesChildRestartAction guards the embedded UI contract.
func TestShipDetailIncludesChildRestartAction(t *testing.T) {
	html, err := indexFS.ReadFile("index.html")
	if err != nil {
		t.Fatalf("read embedded index.html: %v", err)
	}
	for _, want := range []string{
		`id="ship_restart_btn"`,
		`onclick="shipRestart()"`,
		`async function shipRestart()`,
		`const shipID = shipCurrent;`,
		`'/api/ship/'+encodeURIComponent(shipID)+'/restart'`,
		`ship.restartconfirm`,
		`ship.restarting`,
	} {
		if !strings.Contains(string(html), want) {
			t.Errorf("embedded ship detail UI missing restart contract %q", want)
		}
	}
}
