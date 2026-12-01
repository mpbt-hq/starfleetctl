// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package flock

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLockAcquireRelease(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.lock")

	h, err := Lock(path, Options{Timeout: 1 * time.Second, HolderLabel: "test"})
	if err != nil {
		t.Fatalf("Lock failed: %v", err)
	}
	if err := h.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
}

func TestLockBlocksHeldLock(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.lock")

	h, err := Lock(path, Options{Timeout: 1 * time.Second})
	if err != nil {
		t.Fatalf("first Lock failed: %v", err)
	}
	defer h.Close()

	// a second acquire with a short timeout must fail (lock is held)
	start := time.Now()
	_, err = Lock(path, Options{Timeout: 300 * time.Millisecond})
	if err == nil {
		t.Fatal("second Lock succeeded while lock was held")
	}
	if time.Since(start) < 200*time.Millisecond {
		t.Errorf("Lock returned before the timeout elapsed: %v", time.Since(start))
	}
}

func TestLockReacquireAfterClose(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.lock")

	h1, err := Lock(path, Options{Timeout: 1 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if err := h1.Close(); err != nil {
		t.Fatal(err)
	}
	// holder file must be cleared on release so it isn't mistaken for live
	if data, err := os.ReadFile(path); err == nil && len(data) != 0 {
		t.Errorf("holder not cleared on Close: %q", data)
	}

	h2, err := Lock(path, Options{Timeout: 1 * time.Second})
	if err != nil {
		t.Fatalf("reacquire after Close failed: %v", err)
	}
	h2.Close()
}

func TestLockTraceIncludesCallerAndHoldDuration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.lock")
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	oldStderr := os.Stderr
	os.Stderr = writer
	defer func() {
		os.Stderr = oldStderr
		_ = writer.Close()
		_ = reader.Close()
	}()

	const caller = "comms_external.go:123 Bus.PostExternal"
	lock, err := Lock(path, Options{
		Timeout: time.Second, HolderLabel: "starfleetctl-comms", Caller: caller,
	})
	if err != nil {
		t.Fatalf("Lock: %v", err)
	}
	holder, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read holder: %v", err)
	}
	if !strings.Contains(string(holder), "caller=\""+caller+"\"") {
		t.Fatalf("holder metadata does not include caller: %q", holder)
	}
	if err := lock.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close trace writer: %v", err)
	}
	os.Stderr = oldStderr
	trace, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("read trace: %v", err)
	}
	output := string(trace)
	if !strings.Contains(output, "event=acquire") || !strings.Contains(output, "event=release") {
		t.Fatalf("expected acquire and release trace events, got %q", output)
	}
	if !strings.Contains(output, caller) || !strings.Contains(output, "held=") || !strings.Contains(output, "wait=") {
		t.Fatalf("trace is missing caller or duration fields: %q", output)
	}
}
