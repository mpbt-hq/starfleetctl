// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package comms

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/metux/starfleetctl/internal/flock"
)

func TestStartupBusLockWaitIsBounded(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), ".lock")
	held, err := flock.Lock(lockPath, flock.Options{Timeout: time.Second})
	if err != nil {
		t.Fatalf("hold bus lock: %v", err)
	}
	defer held.Close()

	oldArgs := os.Args
	os.Args = []string{"starfleetctl", "run"}
	defer func() { os.Args = oldArgs }()
	t.Setenv("STARFLEET_START_ID", "test-start")
	t.Setenv("STARFLEET_SHIP_ID", "Discovery")

	bus := &Bus{BusDir: filepath.Dir(lockPath)}
	started := time.Now()
	_, err = bus.lockBus()
	elapsed := time.Since(started)
	if err == nil {
		t.Fatal("lockBus unexpectedly acquired an already-held startup lock")
	}
	if !strings.Contains(err.Error(), "within 2s") {
		t.Fatalf("expected startup-specific timeout, got: %v", err)
	}
	if elapsed > 4*time.Second {
		t.Fatalf("startup lock wait exceeded bound: %s", elapsed)
	}
}

func TestNonStartupBusLockKeepsDefaultTimeout(t *testing.T) {
	oldArgs := os.Args
	os.Args = []string{"starfleetctl", "comms"}
	defer func() { os.Args = oldArgs }()
	t.Setenv("STARFLEET_START_ID", "test-start")

	bus := &Bus{BusDir: t.TempDir()}
	lock, err := bus.lockBus()
	if err != nil {
		t.Fatalf("lockBus: %v", err)
	}
	defer lock.Close()

	holder, err := os.ReadFile(filepath.Join(bus.BusDir, ".lock"))
	if err != nil {
		t.Fatalf("read lock holder: %v", err)
	}
	if !strings.Contains(string(holder), "cmd=starfleetctl-comms") {
		t.Fatalf("expected Comms lock holder label, got %q", holder)
	}
}
