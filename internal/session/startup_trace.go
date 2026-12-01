// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package session

import (
	"fmt"
	"os"
	"time"
)

// newStartupTraceID creates an identifier that can be carried across the
// launcher, termctl runner, supervisor and OpenCode child without a shared
// tracing service.
func newStartupTraceID() string {
	return fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
}

func startupTraceBegin(shipID, startID, phase string) (string, time.Time) {
	if startID == "" {
		startID = newStartupTraceID()
	}
	started := time.Now()
	fmt.Fprintf(os.Stderr,
		"starfleet-startup at=%s start_id=%q ship=%q pid=%d phase=%q event=begin\n",
		started.UTC().Format(time.RFC3339Nano), startID, shipID, os.Getpid(), phase)
	return startID, started
}

func startupTraceEnd(shipID, startID, phase string, started time.Time, err error) {
	status := "ok"
	if err != nil {
		status = "error"
	}
	fmt.Fprintf(os.Stderr,
		"starfleet-startup at=%s start_id=%q ship=%q pid=%d phase=%q event=end status=%s elapsed=%s",
		time.Now().UTC().Format(time.RFC3339Nano), startID, shipID, os.Getpid(), phase, status, time.Since(started))
	if err != nil {
		fmt.Fprintf(os.Stderr, " error=%q", err.Error())
	}
	fmt.Fprintln(os.Stderr)
}

func startupTraceEvent(shipID, startID, phase, event string, elapsed time.Duration, err error) {
	if startID == "" {
		startID = os.Getenv("STARFLEET_START_ID")
	}
	if startID == "" {
		startID = newStartupTraceID()
	}
	fmt.Fprintf(os.Stderr,
		"starfleet-startup at=%s start_id=%q ship=%q pid=%d phase=%q event=%q elapsed=%s",
		time.Now().UTC().Format(time.RFC3339Nano), startID, shipID, os.Getpid(), phase, event, elapsed)
	if err != nil {
		fmt.Fprintf(os.Stderr, " status=error error=%q", err.Error())
	} else if event == "end" || event == "complete" {
		fmt.Fprint(os.Stderr, " status=ok")
	}
	fmt.Fprintln(os.Stderr)
}
