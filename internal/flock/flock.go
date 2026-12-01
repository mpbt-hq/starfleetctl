// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

// Package flock provides a single shared implementation of the advisory
// exclusive file lock every starfleetctl subcommand uses to serialize
// read-modify-write cycles on the shared working tree / bus / registry.
//
// It mirrors bash's `flock -w <secs>` (LOCK_EX|LOCK_NB in a polling loop with
// a deadline) and, when a holder label is supplied, records the current
// holder into the lock file and clears it again on release — so a crashed
// process can never leave a stale holder for the next waiter to misreport.
//
// Before this package existed, six near-identical lockHandle + lock()
// implementations lived in comms/prclaim/dashboard/sop/shipnames/
// wscommit; they diverged (some blocked forever, some never recorded a
// holder). This package is the one true implementation.
package flock

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// Options configures a Lock call.
type Options struct {
	// Timeout bounds how long Lock waits for the lock before returning an
	// error. Zero means block indefinitely (generally discouraged — prefer a
	// finite timeout so a wedged holder can't hang the caller forever).
	Timeout time.Duration
	// HolderLabel, when non-empty, is written into the lock file on
	// acquisition and truncated away on Close, so a crash can't leave a stale
	// holder for the next waiter to misreport.
	HolderLabel string
	// Caller identifies the operation acquiring the lock. When non-empty,
	// acquisition wait and hold duration are written to stderr.
	Caller string
}

// Handle is a held exclusive lock. Call Close to release it.
type Handle struct {
	f           *os.File
	path        string
	caller      string
	pid         int
	acquiredAt  time.Time
	waitDuration time.Duration
}

// Close clears holder metadata while still holding the lock, then releases
// and closes the file. Clearing before unlock prevents a new holder's
// metadata from being truncated by the previous holder.
func (h *Handle) Close() error {
	if h == nil || h.f == nil {
		return nil
	}

	f := h.f
	held := time.Since(h.acquiredAt)
	var firstErr error
	if err := f.Truncate(0); err != nil {
		firstErr = err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_UN); err != nil && firstErr == nil {
		firstErr = err
	}
	if err := f.Close(); err != nil && firstErr == nil {
		firstErr = err
	}
	h.f = nil

	if h.caller != "" {
		fmt.Fprintf(os.Stderr,
			"starfleet-lock at=%s event=release path=%q pid=%d caller=%q wait=%s held=%s status=%s\n",
			time.Now().Format(time.RFC3339Nano), h.path, h.pid, h.caller,
			h.waitDuration, held, lockStatus(firstErr))
	}
	return firstErr
}

func lockStatus(err error) string {
	if err != nil {
		return fmt.Sprintf("error=%q", err.Error())
	}
	return "ok"
}

// Lock acquires an exclusive advisory file lock on path. It polls with
// LOCK_EX|LOCK_NB until acquired or Options.Timeout elapses (when Timeout is
// zero it blocks until acquired). On timeout it reports the current holder
// content (best-effort) in the error so the caller can surface who is
// holding the lock.
func Lock(path string, opts Options) (*Handle, error) {
	started := time.Now()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}

	var deadline time.Time
	blocking := opts.Timeout <= 0
	if !blocking {
		deadline = time.Now().Add(opts.Timeout)
	}

	for {
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
			break
		}
		if blocking {
			// Should not happen with LOCK_NB + blocking=false, but guard anyway.
			continue
		}
		if time.Now().After(deadline) {
			holder, _ := os.ReadFile(path)
			f.Close()
			return nil, fmt.Errorf("flock: could not acquire %s within %s\nflock: current holder ->\n%s",
				filepath.Base(path), opts.Timeout, string(holder))
		}
		time.Sleep(200 * time.Millisecond)
	}

	wait := time.Since(started)
	if opts.HolderLabel != "" {
		holder := fmt.Sprintf("pid=%d user=%s cmd=%s caller=%q\n",
			os.Getpid(), os.Getenv("USER"), opts.HolderLabel, opts.Caller)
		_ = f.Truncate(0)
		_, _ = f.WriteAt([]byte(holder), 0)
	}
	h := &Handle{
		f: f, path: path, caller: opts.Caller, pid: os.Getpid(),
		acquiredAt: time.Now(), waitDuration: wait,
	}
	if h.caller != "" {
		fmt.Fprintf(os.Stderr,
			"starfleet-lock at=%s event=acquire path=%q pid=%d caller=%q wait=%s status=ok\n",
			time.Now().Format(time.RFC3339Nano), h.path, h.pid, h.caller, h.waitDuration)
	}
	return h, nil
}
