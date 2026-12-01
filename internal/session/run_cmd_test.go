// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package session

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/metux/starfleetctl/internal/shipnames"
)

// TestRunClientEnvLaunchType ensures the `run`-launched client environment
// carries STARFLEET_LAUNCH_TYPE=terminal — previously only the heartbeat and
// generated config said "terminal" while the process env lacked the variable,
// letting ships inherit a stale/default "background" label.
func TestRunClientEnvLaunchType(t *testing.T) {
	env := runClientEnv("TestShip", "ship", t.TempDir(), "opencode")
	launchSeen := ""
	for _, kv := range env {
		if strings.HasPrefix(kv, "STARFLEET_LAUNCH_TYPE=") {
			launchSeen = strings.TrimPrefix(kv, "STARFLEET_LAUNCH_TYPE=")
		}
	}
	if launchSeen != "terminal" {
		t.Errorf("STARFLEET_LAUNCH_TYPE = %q, want %q", launchSeen, "terminal")
	}
}

// TestRunClientEnvShipTarget ensures ship-role runs get the flagship target var.
func TestRunClientEnvShipTarget(t *testing.T) {
	env := runClientEnv("TestShip", "ship", t.TempDir(), "opencode")
	targetSeen := ""
	for _, kv := range env {
		if strings.HasPrefix(kv, "STARFLEET_TARGET=") {
			targetSeen = strings.TrimPrefix(kv, "STARFLEET_TARGET=")
		}
	}
	if targetSeen == "" {
		t.Error("STARFLEET_TARGET missing for ship role")
	}
	// Non-ship roles must not leak a target.
	for _, kv := range runClientEnv("Flagship", "flagship", t.TempDir(), "opencode") {
		if strings.HasPrefix(kv, "STARFLEET_TARGET=") {
			t.Errorf("STARFLEET_TARGET should not be set for role=flagship: %s", kv)
		}
	}
	_ = os.Environ() // keep import
}

// TestRunClientEnvDoesNotInheritAmbientIdentity ensures the ambient fleet
// identity of the parent process (a ship shell exports STARFLEET_TARGET and
// STARFLEET_SHIP_ID) is not inherited by the launched client. Without the
// filter in runClientEnv, a flagship run launched from a ship shell received
// the parent ship's STARFLEET_TARGET — which also made this package's tests
// fail in every ship shell while passing on a bare CI runner.
func TestRunClientEnvDoesNotInheritAmbientIdentity(t *testing.T) {
	t.Setenv("STARFLEET_TARGET", "Enterprise")
	t.Setenv("STARFLEET_SHIP_ID", "ParentShip")
	t.Setenv("STARFLEET_ROLE", "ship")
	t.Setenv("STARFLEET_LAUNCH_TYPE", "background")

	root := t.TempDir()

	for _, kv := range runClientEnv("Flagship", "flagship", root, "opencode") {
		if strings.HasPrefix(kv, "STARFLEET_TARGET=") {
			t.Errorf("ambient STARFLEET_TARGET leaked into flagship env: %s", kv)
		}
	}

	env := runClientEnv("TestShip", "ship", root, "opencode")
	seen := map[string]string{}
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || !strings.HasPrefix(k, "STARFLEET_") {
			continue
		}
		if _, dup := seen[k]; dup {
			t.Errorf("duplicate env key %q in client env", k)
		}
		seen[k] = v
	}
	want := map[string]string{
		"STARFLEET_TARGET":      shipnames.FlagshipName(root),
		"STARFLEET_SHIP_ID":     "TestShip",
		"STARFLEET_ROLE":        "ship",
		"STARFLEET_LAUNCH_TYPE": "terminal",
	}
	for k, w := range want {
		if seen[k] != w {
			t.Errorf("%s = %q, want %q", k, seen[k], w)
		}
	}
}

func TestBuildInnerCommandDoesNotLeakParentShipIdentity(t *testing.T) {
	t.Setenv("STARFLEET_TARGET", "Enterprise")
	t.Setenv("STARFLEET_CLASS", "cruiser")
	cmd := buildInnerCommand(t.TempDir(), "opencode", "Voyager", "ship", "", "", "", nil, "")
	for _, want := range []string{
		"export STARFLEET_SHIP_ID='Voyager'",
		"export STARFLEET_ROLE='ship'",
		"export STARFLEET_LAUNCH_TYPE=terminal",
		"unset STARFLEET_CLASS",
	} {
		if !strings.Contains(cmd, want) {
			t.Errorf("inner command missing %q: %s", want, cmd)
		}
	}
}

func TestProcessExitDetails(t *testing.T) {
	t.Run("successful exit", func(t *testing.T) {
		cmd := exec.Command("sh", "-c", "exit 0")
		if err := cmd.Run(); err != nil {
			t.Fatalf("run helper: %v", err)
		}
		got := processExitDetails(cmd, nil)
		if got.ExitCode != 0 || got.Signal != "" || got.WaitError != "" {
			t.Fatalf("unexpected successful exit details: %+v", got)
		}
	})

	t.Run("nonzero exit", func(t *testing.T) {
		cmd := exec.Command("sh", "-c", "exit 7")
		err := cmd.Run()
		got := processExitDetails(cmd, err)
		if got.ExitCode != 7 || got.Signal != "" || got.WaitError == "" {
			t.Fatalf("unexpected nonzero exit details: %+v", got)
		}
	})

	t.Run("signal termination", func(t *testing.T) {
		cmd := exec.Command("sh", "-c", "kill -TERM $$")
		err := cmd.Run()
		got := processExitDetails(cmd, err)
		if got.ExitCode != -1 || got.Signal == "" || got.WaitError == "" {
			t.Fatalf("unexpected signal exit details: %+v", got)
		}
	})
}

func TestIsTerminalFile(t *testing.T) {
	if isTerminalFile(nil) {
		t.Fatal("nil file must not be a terminal")
	}
	file, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatalf("open /dev/null: %v", err)
	}
	defer file.Close()
	if isTerminalFile(file) {
		t.Fatal("/dev/null must not be reported as a terminal")
	}
}

// TestPrepareOpenCodeRunConfigReusesProviderCatalog verifies the direct run
// path uses one upstream catalog request for model lookup, validation, and
// generated provider configuration.
func TestPrepareOpenCodeRunConfigReusesProviderCatalog(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" || r.URL.Query().Get("provider") != "test" {
			http.NotFound(w, r)
			return
		}
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"test-model"}]}`))
	}))
	defer server.Close()

	root := t.TempDir()
	t.Setenv("HOME", root)
	confDir := filepath.Join(root, ".starfleet-ai", "conf")
	if err := os.MkdirAll(confDir, 0o755); err != nil {
		t.Fatal(err)
	}
	modelProxyConfig := "model_proxy:\n  listen_addr: \"" + strings.TrimPrefix(server.URL, "http://") + "\"\n  providers:\n    - id: test\n      base_url: \"http://unused.invalid/v1\"\n      api_key: test-key\n"
	if err := os.WriteFile(filepath.Join(confDir, "model-proxy.yaml"), []byte(modelProxyConfig), 0o644); err != nil {
		t.Fatal(err)
	}

	effectiveModel, configPath, err := prepareOpenCodeRunConfig(root, "Voyager", "test-model", "test-start")
	if err != nil {
		t.Fatalf("prepareOpenCodeRunConfig: %v", err)
	}
	defer os.Remove(configPath)
	if effectiveModel != "test/test-model" {
		t.Fatalf("effective model = %q, want test/test-model", effectiveModel)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("provider catalog requests = %d, want exactly 1", got)
	}

	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("read generated config: %v", err)
	}
	var generated map[string]any
	if err := json.Unmarshal(data, &generated); err != nil {
		t.Fatalf("decode generated config: %v", err)
	}
	if got := generated["model"]; got != "test/test-model" {
		t.Fatalf("generated model = %v, want test/test-model", got)
	}
	providers, ok := generated["provider"].(map[string]any)
	if !ok {
		t.Fatalf("generated provider config has type %T", generated["provider"])
	}
	provider, ok := providers["test"].(map[string]any)
	if !ok {
		t.Fatalf("test provider config missing: %#v", providers)
	}
	models, ok := provider["models"].(map[string]any)
	if !ok {
		t.Fatalf("test provider models missing: %#v", provider)
	}
	if _, ok := models["test-model"]; !ok {
		t.Fatalf("test-model missing from generated provider config: %#v", models)
	}
}
