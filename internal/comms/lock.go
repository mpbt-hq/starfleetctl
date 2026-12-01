// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package comms

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/metux/starfleetctl/internal/flock"
)

const startupBusLockTimeout = 2 * time.Second

func (b *Bus) lockBus() (*flock.Handle, error) {
	timeout := 600 * time.Second
	startID := os.Getenv("STARFLEET_START_ID")
	startup := startID != "" && len(os.Args) > 1 &&
		(os.Args[1] == "run" || os.Args[1] == "termctl-run")
	if startup {
		timeout = startupBusLockTimeout
		started := time.Now()
		trace := func(event string, err error) {
			status := "ok"
			if err != nil {
				status = fmt.Sprintf("error=%q", err.Error())
			}
			fmt.Fprintf(os.Stderr,
				"starfleet-startup at=%s start_id=%q ship=%q pid=%d phase=\"comms_bus_lock\" event=%q elapsed=%s status=%s\n",
				time.Now().Format(time.RFC3339Nano), startID, os.Getenv("STARFLEET_SHIP_ID"),
				os.Getpid(), event, time.Since(started), status)
		}
		fmt.Fprintf(os.Stderr,
			"starfleet-startup at=%s start_id=%q ship=%q pid=%d phase=\"comms_bus_lock\" event=\"begin\"\n",
			time.Now().Format(time.RFC3339Nano), startID, os.Getenv("STARFLEET_SHIP_ID"), os.Getpid())
		lock, err := flock.Lock(filepath.Join(b.BusDir, ".lock"), commsLockOptions(timeout))
		trace("end", err)
		return lock, err
	}
	return flock.Lock(filepath.Join(b.BusDir, ".lock"), commsLockOptions(timeout))
}

func commsLockOptions(timeout time.Duration) flock.Options {
	caller := "unknown"
	if pc, file, line, ok := runtime.Caller(2); ok {
		function := "unknown"
		if fn := runtime.FuncForPC(pc); fn != nil {
			function = fn.Name()
		}
		caller = fmt.Sprintf("%s:%d %s", filepath.Base(file), line, function)
	}
	return flock.Options{
		Timeout: timeout, HolderLabel: "starfleetctl-comms", Caller: caller,
	}
}
