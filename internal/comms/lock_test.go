// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package comms

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLockBusRecordsCallingOperation(t *testing.T) {
	bus := &Bus{BusDir: t.TempDir()}
	lock, err := bus.lockBus()
	if err != nil {
		t.Fatalf("lockBus: %v", err)
	}
	defer lock.Close()

	holder, err := os.ReadFile(filepath.Join(bus.BusDir, ".lock"))
	if err != nil {
		t.Fatalf("read lock metadata: %v", err)
	}
	if !strings.Contains(string(holder), "TestLockBusRecordsCallingOperation") {
		t.Fatalf("lock metadata does not identify its caller: %q", holder)
	}
}
