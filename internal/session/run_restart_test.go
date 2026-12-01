// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package session

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func startRestartTestSupervisor(t *testing.T, root, shipID, response string) (<-chan string, <-chan error) {
	t.Helper()
	socketPath := SocketPath(root, shipID)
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

func TestRunRestartUsesSupervisorControlSocket(t *testing.T) {
	root := t.TempDir()
	const shipID = "TestShip"
	commands, errors := startRestartTestSupervisor(t, root, shipID, "OK model=current-model pid=123")

	if code := runRestart(root, []string{shipID}); code != 0 {
		t.Fatalf("runRestart returned %d, want 0", code)
	}
	select {
	case got := <-commands:
		if got != "RESTART" {
			t.Fatalf("supervisor command = %q, want RESTART", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("CLI did not send a command to the supervisor socket")
	}
	if err := <-errors; err != nil {
		t.Fatalf("fake supervisor exchange: %v", err)
	}
}

func TestRunRestartForwardsRequestedModel(t *testing.T) {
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
	commands, errors := startRestartTestSupervisor(t, root, shipID, "OK model=meta-model/test-model pid=123")

	if code := runRestart(root, []string{shipID, "--model", "meta-model/test-model"}); code != 0 {
		t.Fatalf("runRestart returned %d, want 0", code)
	}
	select {
	case got := <-commands:
		if got != "RESTART model=meta-model/test-model" {
			t.Fatalf("supervisor command = %q, want model-specific RESTART", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("CLI did not send the model-specific command to the supervisor socket")
	}
	if err := <-errors; err != nil {
		t.Fatalf("fake supervisor exchange: %v", err)
	}
}

func TestRunRestartReportsUnsupportedSession(t *testing.T) {
	if code := runRestart(t.TempDir(), []string{"TestShip"}); code != 1 {
		t.Fatalf("runRestart without supervisor returned %d, want 1", code)
	}
}
