// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package session

import (
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

func TestStartupTraceCarriesCorrelationFields(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	previousStderr := os.Stderr
	os.Stderr = writer
	defer func() {
		os.Stderr = previousStderr
		_ = reader.Close()
		_ = writer.Close()
	}()

	startID, started := startupTraceBegin("Voyager", "trace-test-1", "test_phase")
	startupTraceEvent("Voyager", startID, "provider_catalog", "end", time.Second, nil)
	startupTraceEnd("Voyager", startID, "test_phase", started, nil)
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	os.Stderr = previousStderr

	output, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`start_id="trace-test-1"`,
		`ship="Voyager"`,
		`phase="test_phase"`,
		`phase="provider_catalog"`,
		`event="end"`,
		`elapsed=`,
	} {
		if !strings.Contains(string(output), want) {
			t.Errorf("startup trace output %q does not contain %q", output, want)
		}
	}
}
