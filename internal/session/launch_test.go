package session

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/metux/starfleetctl/internal/modelproxy"
	"github.com/metux/starfleetctl/internal/shipnames"
)

// readShipConfig decodes a generated per-ship opencode config.
func readShipConfig(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatalf("unmarshal %s: %v", path, err)
	}
	return cfg
}

// extDirRule returns the resolved value for the given external_directory pattern.
func extDirRule(t *testing.T, cfg map[string]any, pattern string) string {
	t.Helper()
	return permRule(t, cfg, "external_directory", pattern)
}

// permRule returns the resolved value for the given tool/pattern rule.
func permRule(t *testing.T, cfg map[string]any, tool, pattern string) string {
	t.Helper()
	perm, ok := cfg["permission"].(map[string]any)
	if !ok {
		t.Fatalf("no permission block in ship config")
	}
	rules, ok := perm[tool].(map[string]any)
	if !ok {
		t.Fatalf("no rules for tool %q in permission block", tool)
	}
	val, ok := rules[pattern].(string)
	if !ok {
		t.Fatalf("no rule for pattern %q in tool %q", pattern, tool)
	}
	return val
}

// permAction returns the action string for tools that only accept a single
// action (question, todowrite, webfetch, websearch, doom_loop).
func permAction(t *testing.T, cfg map[string]any, tool string) string {
	t.Helper()
	perm, ok := cfg["permission"].(map[string]any)
	if !ok {
		t.Fatalf("no permission block in ship config")
	}
	val, ok := perm[tool].(string)
	if !ok {
		t.Fatalf("no action for tool %q in permission block", tool)
	}
	return val
}

// TestGenerateOpencodeConfigExternalDirectory verifies launch-type-specific
// access outside the workspace. Background/auto ships must fail fast; console
// ships may ask for arbitrary external paths but get /tmp without prompting.
func TestGenerateOpencodeConfigExternalDirectory(t *testing.T) {
	home := t.TempDir()
	root := t.TempDir()
	t.Setenv("HOME", home)
	workspacePattern := root + "/**"

	// Background/auto ships deny everything outside the workspace (fast
	// failure, agent can recover) while keeping the workspace + ~/.local/bin
	// allowed.
	for _, launchType := range []string{"background", "auto"} {
		cfgPath, err := generateOpencodeConfig(root, "TestShip", launchType, false, "", "")
		if err != nil {
			t.Fatalf("generateOpencodeConfig(%q): %v", launchType, err)
		}
		cfg := readShipConfig(t, cfgPath)
		if got := extDirRule(t, cfg, "**"); got != "deny" {
			t.Errorf("%s: external_directory ** = %q, want deny", launchType, got)
		}
		if got := extDirRule(t, cfg, workspacePattern); got != "allow" {
			t.Errorf("%s: external_directory %q = %q, want allow", launchType, workspacePattern, got)
		}
		if got := extDirRule(t, cfg, home+"/.local/bin/**"); got != "allow" {
			t.Errorf("%s: external_directory ~/.local/bin/** = %q, want allow", launchType, got)
		}
	}

	// terminal ships: keep "ask" so the human at the console can decide.
	cfgPath, err := generateOpencodeConfig(root, "TestShip", "terminal", false, "", "")
	if err != nil {
		t.Fatalf("generateOpencodeConfig(terminal): %v", err)
	}
	terminalCfg := readShipConfig(t, cfgPath)
	if got := extDirRule(t, terminalCfg, "**"); got != "ask" {
		t.Errorf("terminal: external_directory ** = %q, want ask", got)
	}
	for _, pattern := range []string{"/tmp", "/tmp/**"} {
		if got := extDirRule(t, terminalCfg, pattern); got != "allow" {
			t.Errorf("terminal: external_directory %q = %q, want allow", pattern, got)
		}
	}

	// unrestricted ships: allow everything.
	cfgPath, err = generateOpencodeConfig(root, "TestShip", "background", true, "", "")
	if err != nil {
		t.Fatalf("generateOpencodeConfig(unrestricted): %v", err)
	}
	if got := extDirRule(t, readShipConfig(t, cfgPath), "**"); got != "allow" {
		t.Errorf("unrestricted: external_directory ** = %q, want allow", got)
	}
}

// TestGenerateOpencodeConfigWorkspaceTools verifies that the workspace file
// tools (read/write/edit/glob/grep/task) are allowed for every launch type.
//
// These tools pass paths relative to the worktree, so the single "**" rule
// matches all in-workspace access; paths outside the workspace are gated by
// external_directory, not by these rules. Applying the launch-type default
// (ask/deny) here would prompt for every banal read on terminal ships and
// lock background ships out of their own tree (regression after the
// absolute-vs-relative pattern fix).
func TestGenerateOpencodeConfigWorkspaceTools(t *testing.T) {
	home := t.TempDir()
	root := t.TempDir()
	t.Setenv("HOME", home)

	for _, launchType := range []string{"terminal", "background", "auto"} {
		cfgPath, err := generateOpencodeConfig(root, "TestShip", launchType, false, "", "")
		if err != nil {
			t.Fatalf("generateOpencodeConfig(%q): %v", launchType, err)
		}
		cfg := readShipConfig(t, cfgPath)
		for _, tool := range []string{"read", "write", "edit", "glob", "grep", "task"} {
			if got := permRule(t, cfg, tool, "**"); got != "allow" {
				t.Errorf("%s: %s ** = %q, want allow", launchType, tool, got)
			}
		}
		// bash: allowed for every launch type (mirrors opencode's permissive
		// default — the fleet ran without bash prompts before per-ship
		// configs, and terminal "ask" regressed that).
		if got := permRule(t, cfg, "bash", "**"); got != "allow" {
			t.Errorf("%s: bash ** = %q, want allow", launchType, got)
		}
		if got := permRule(t, cfg, "bash", "starfleetctl **"); got != "allow" {
			t.Errorf("%s: bash starfleetctl ** = %q, want allow", launchType, got)
		}
	}

	// unrestricted: workspace tools allowed, external allowed.
	cfgPath, err := generateOpencodeConfig(root, "TestShip", "background", true, "", "")
	if err != nil {
		t.Fatalf("generateOpencodeConfig(unrestricted): %v", err)
	}
	cfg := readShipConfig(t, cfgPath)
	for _, tool := range []string{"read", "write", "edit", "glob", "grep", "task"} {
		if got := permRule(t, cfg, tool, "**"); got != "allow" {
			t.Errorf("unrestricted: %s ** = %q, want allow", tool, got)
		}
	}
}

// TestGenerateOpencodeConfigQuestionPermission verifies that the "question" tool
// is denied for background/auto ships (no human to answer) and left at the
// opencode default for terminal ships.
func TestGenerateOpencodeConfigQuestionPermission(t *testing.T) {
	home := t.TempDir()
	root := t.TempDir()
	t.Setenv("HOME", home)

	// background/auto ships: question denied (no human at the terminal).
	for _, launchType := range []string{"terminal", "background", "auto"} {
		cfgPath, err := generateOpencodeConfig(root, "TestShip", launchType, false, "", "")
		if err != nil {
			t.Fatalf("generateOpencodeConfig(%q): %v", launchType, err)
		}
		if got := permAction(t, readShipConfig(t, cfgPath), "question"); got != "deny" {
			t.Errorf("%s: question = %q, want deny", launchType, got)
		}
	}

	// unrestricted: no question rule (allow everything).
	cfgPath, err := generateOpencodeConfig(root, "TestShip", "background", true, "", "")
	if err != nil {
		t.Fatalf("generateOpencodeConfig(unrestricted): %v", err)
	}
	perm, _ := readShipConfig(t, cfgPath)["permission"].(map[string]any)
	if _, ok := perm["question"]; ok {
		t.Errorf("unrestricted: question rule present, want absent")
	}
}

// TestGenerateOpencodeConfigUsername verifies every generated per-ship config
// carries the ship ID as its username, so opencode sessions/commits are
// attributed to the ship rather than the OS user.
func TestGenerateOpencodeConfigUsername(t *testing.T) {
	root := t.TempDir()
	for _, launchType := range []string{"terminal", "background", "auto"} {
		cfgPath, err := generateOpencodeConfig(root, "TestShip", launchType, false, "", "")
		if err != nil {
			t.Fatalf("generateOpencodeConfig(%q): %v", launchType, err)
		}
		cfg := readShipConfig(t, cfgPath)
		if got, _ := cfg["username"].(string); got != "TestShip" {
			t.Errorf("%s: username = %q, want TestShip", launchType, got)
		}
	}
}

// TestGenerateOpencodeConfigEnabledProviders verifies that in model-proxy-only
// mode the generated per-ship config pins an `enabled_providers` allowlist of
// just the model-proxy backends. This is what actually keeps the user's
// globally-configured providers (~/.config/opencode/opencode.json) out of the
// ship's /models picker: opencode MERGES config files instead of replacing
// them, so merely omitting those providers from the ship config does not
// remove them. Default mode ("all") must NOT set the allowlist.
func TestGenerateOpencodeConfigEnabledProviders(t *testing.T) {
	home := t.TempDir()
	root := t.TempDir()
	t.Setenv("HOME", home)

	confDir := filepath.Join(root, ".starfleet-ai", "conf")
	if err := os.MkdirAll(confDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Two model-proxy backends. base_url points at a dead port so the catalog
	// probes fail fast instead of hanging.
	mpYaml := `model_proxy:
  listen_addr: "127.0.0.1:1"
  providers:
    - id: nim-proxy
      name: "NIM proxy"
      base_url: "http://127.0.0.1:1/v1"
    - id: zen-proxy
      name: "ZEN proxy"
      base_url: "http://127.0.0.1:1/v1"
`
	if err := os.WriteFile(filepath.Join(confDir, "model-proxy.yaml"), []byte(mpYaml), 0o644); err != nil {
		t.Fatal(err)
	}

	// Default mode ("all"): no allowlist — user providers are allowed.
	cfgPath, err := generateOpencodeConfig(root, "TestShip", "background", false, "", "")
	if err != nil {
		t.Fatalf("generateOpencodeConfig(default): %v", err)
	}
	if _, ok := readShipConfig(t, cfgPath)["enabled_providers"]; ok {
		t.Errorf("default mode: enabled_providers present, want absent")
	}

	// model-proxy-only mode: allowlist == the proxy provider ids.
	fleetYaml := `fleet:
  provider_mode: "model-proxy-only"
`
	if err := os.WriteFile(filepath.Join(confDir, "fleet.yaml"), []byte(fleetYaml), 0o644); err != nil {
		t.Fatal(err)
	}
	cfgPath, err = generateOpencodeConfig(root, "TestShip", "background", false, "", "")
	if err != nil {
		t.Fatalf("generateOpencodeConfig(model-proxy-only): %v", err)
	}
	got, ok := readShipConfig(t, cfgPath)["enabled_providers"].([]any)
	if !ok {
		t.Fatalf("model-proxy-only: enabled_providers = %v (%T), want []any", readShipConfig(t, cfgPath)["enabled_providers"], readShipConfig(t, cfgPath)["enabled_providers"])
	}
	want := []string{"nim-proxy", "zen-proxy"}
	if len(got) != len(want) {
		t.Fatalf("model-proxy-only: enabled_providers = %v, want %v", got, want)
	}
	for i, id := range want {
		if got[i] != id {
			t.Errorf("model-proxy-only: enabled_providers[%d] = %v, want %q", i, got[i], id)
		}
	}
}


func TestRestartShipWithoutSupervisorReportsUnsupportedMode(t *testing.T) {
	// Cover the case where the ship state directory has not been created at
	// all: RestartShip must still return its explicit unsupported diagnostic.
	err := RestartShip(t.TempDir(), "TestShip", "")
	if err == nil {
		t.Fatal("RestartShip unexpectedly succeeded without a supervisor socket")
	}
	if !strings.Contains(err.Error(), "no in-PTY restart supervisor") || !strings.Contains(err.Error(), "restart is unsupported") {
		t.Fatalf("RestartShip error = %q, want explicit unsupported-mode diagnostic", err)
	}
}

func TestGenerateOpencodeConfigAtUsesDistinctPath(t *testing.T) {
	root := t.TempDir()
	shipID := "TestShip"
	fixedPath := opencodeConfigPath(root, shipID)
	if err := os.MkdirAll(filepath.Dir(fixedPath), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fixedPath, []byte("current child config"), 0600); err != nil {
		t.Fatal(err)
	}
	generationPath := filepath.Join(filepath.Dir(fixedPath), shipID+".opencode.generation.json")
	got, err := generateOpencodeConfigAt(root, shipID, "terminal", false, "model-x", "", generationPath)
	if err != nil {
		t.Fatal(err)
	}
	if got != generationPath {
		t.Fatalf("config path = %q, want %q", got, generationPath)
	}
	if data, err := os.ReadFile(fixedPath); err != nil || string(data) != "current child config" {
		t.Fatalf("existing child config was modified: data=%q err=%v", data, err)
	}
	if data, err := os.ReadFile(generationPath); err != nil || len(data) == 0 {
		t.Fatalf("generation config was not written: bytes=%d err=%v", len(data), err)
	}
}

func TestCleanupOpencodeConfigFilesRemovesAllGenerations(t *testing.T) {
	root := t.TempDir()
	shipID := "TestShip"
	dir := filepath.Dir(opencodeConfigPath(root, shipID))
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	paths := []string{
		opencodeConfigPath(root, shipID),
		filepath.Join(dir, shipID+".opencode.123.456.json"),
		filepath.Join(dir, shipID+".opencode.789.012.json"),
		filepath.Join(dir, "OtherShip.opencode.123.456.json"),
	}
	for _, path := range paths {
		if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	cleanupOpencodeConfigFiles(root, shipID)
	for _, path := range paths[:3] {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("config file %s was not removed: %v", path, err)
		}
	}
	if _, err := os.Stat(paths[3]); err != nil {
		t.Fatalf("cleanup removed another ship's config: %v", err)
	}
}

func TestTransferShipReservationToRunner(t *testing.T) {
	root := t.TempDir()
	reg := shipnames.New(root)
	if err := reg.Reserve("Voyager"); err != nil {
		t.Fatalf("reserve Voyager: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(PidPath(root, "Voyager")), 0o755); err != nil {
		t.Fatal(err)
	}
	const runnerPID = 5678
	if err := os.WriteFile(PidPath(root, "Voyager"), []byte(strconv.Itoa(runnerPID)), 0o644); err != nil {
		t.Fatal(err)
	}

	transferred, err := transferShipReservationToRunner(root, "Voyager", os.Getpid())
	if err != nil {
		t.Fatalf("transferShipReservationToRunner: %v", err)
	}
	if !transferred {
		t.Fatal("reservation was not transferred")
	}
	reservation, ok := reg.Lookup("Voyager")
	if !ok {
		t.Fatal("Voyager reservation disappeared")
	}
	fields := strings.SplitN(reservation, ":", 2)
	if len(fields) != 2 {
		t.Fatalf("invalid reservation %q", reservation)
	}
	pid, err := strconv.Atoi(fields[0])
	if err != nil || pid != runnerPID {
		t.Fatalf("reservation PID = %d, want runner PID %d", pid, runnerPID)
	}
}

func TestValidateModelAvailableWithCatalogReportsDiscoveryFailure(t *testing.T) {
	cfg := &modelproxy.Config{
		Providers: []modelproxy.Provider{{
			ID: "broken", BaseURL: "%", Direct: true,
		}},
	}
	catalog := cfg.LoadProviderCatalog()
	err := validateModelAvailableWithCatalog(cfg, catalog, "model-x")
	if err == nil {
		t.Fatal("expected provider catalog discovery error")
	}
	if !strings.Contains(err.Error(), "catalog discovery failed") ||
		!strings.Contains(err.Error(), "broken") {
		t.Fatalf("error = %q, want the failing provider's discovery error", err)
	}
	if strings.Contains(err.Error(), "not served by any configured") {
		t.Fatalf("discovery failure was misreported as a missing model: %v", err)
	}
}

func TestRestartShipDefersModelValidationToSupervisor(t *testing.T) {
	err := RestartShip(t.TempDir(), "TestShip", "provider/model")
	if err == nil || !strings.Contains(err.Error(), "no in-PTY restart supervisor") {
		t.Fatalf("RestartShip error = %v, want unsupported-supervisor diagnostic before catalog lookup", err)
	}
}
