// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package web

import (
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAutostartLockSerializesCallers(t *testing.T) {
	root := t.TempDir()
	first, err := lockAutostart(root)
	if err != nil {
		t.Fatal(err)
	}
	locked := true
	defer func() {
		if locked {
			unlockAutostart(first)
		}
	}()

	acquired := make(chan *os.File, 1)
	failed := make(chan error, 1)
	go func() {
		lock, err := lockAutostart(root)
		if err != nil {
			failed <- err
			return
		}
		acquired <- lock
	}()

	select {
	case lock := <-acquired:
		unlockAutostart(lock)
		t.Fatal("second autostart caller acquired the lock while the first held it")
	case err := <-failed:
		t.Fatalf("second autostart caller failed to wait for the lock: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	unlockAutostart(first)
	locked = false
	select {
	case lock := <-acquired:
		unlockAutostart(lock)
	case err := <-failed:
		t.Fatalf("second autostart caller: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("second autostart caller did not acquire the released lock")
	}

	if _, err := os.Stat(filepath.Join(root, ".starfleet-ai", "var", "web-autostart.lock")); err != nil {
		t.Fatalf("autostart lock file missing: %v", err)
	}
}

func TestWaitForWebServerAllowsDelayedStartup(t *testing.T) {
	reservation, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := reservation.Addr().String()
	if err := reservation.Close(); err != nil {
		t.Fatal(err)
	}

	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})}
	serveDone := make(chan error, 1)
	go func() {
		time.Sleep(150 * time.Millisecond)
		listener, err := net.Listen("tcp", addr)
		if err != nil {
			serveDone <- err
			return
		}
		serveDone <- server.Serve(listener)
	}()

	if !waitForWebServer(addr, 0, 3*time.Second) {
		t.Fatal("web startup probe did not wait for the delayed server")
	}
	_ = server.Close()
	if err := <-serveDone; err != nil && err != http.ErrServerClosed {
		t.Fatalf("delayed test server: %v", err)
	}
}
