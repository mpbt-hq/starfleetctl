// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult
//
// This file implements the top-level `starfleetctl run` command that replaces
// the run-opencode.* and run-claude.* shell scripts. It consolidates ship-name
// assignment, env-var setup, heartbeat posting, and client launch into a single
// Go codepath.

package session

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/metux/starfleetctl/internal/comms"
	"github.com/metux/starfleetctl/internal/modelproxy"
	"github.com/metux/starfleetctl/internal/shipnames"
)

const runUsage = `starfleetctl run [flags...] [-- <args...>]

Start an AI agent session (opencode or claude) as flagship or ship.
Replaces run-opencode.flagship, run-opencode.ship, run-claude.flagship,
run-claude.ship with a single Go codepath.

Flags:
  --client <claude|opencode>   client to run (default: opencode)
  --flagship                   start as flagship (Enterprise) — mutually
                                exclusive with --name
  --name <id>                  ship name (default: auto-assign from pool)
  --model <model>              model to use (e.g. nvidia/nemotron-3-8b)
  --exec                       exec client directly (no termctl terminal)
                                default is termctl (detached, attachable)
  --prompt <text>              override the default prompt
  --new                        start a fresh session (do not resume previous session for this ship name)
  -h, --help                   show this help

Args after -- are passed verbatim to the client.

Examples:
  starfleetctl run --flagship --client opencode
  starfleetctl run --client claude --name Voyager -- --permission-mode dontAsk
  starfleetctl run --flagship --exec -- client flags here
  starfleetctl run --flagship --new
`

// RunCmd implements the top-level `starfleetctl run` command.
func RunCmd(root string, args []string) (exitCode int) {
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help") {
		fmt.Print(runUsage)
		return 0
	}
	startID, runStarted := startupTraceBegin("", "", "run_prepare")
	_ = os.Setenv("STARFLEET_START_ID", startID)
	prepareCompleted := false
	defer func() {
		if prepareCompleted {
			return
		}
		var traceErr error
		if exitCode != 0 {
			traceErr = fmt.Errorf("run preparation exited with status %d", exitCode)
		}
		startupTraceEnd(os.Getenv("STARFLEET_SHIP_ID"), startID, "run_prepare", runStarted, traceErr)
	}()

	client := "opencode"
	flagship := false
	name := ""
	model := ""
	useExec := false
	customPrompt := ""
	forceNew := false
	var clientArgs []string

	for len(args) > 0 {
		switch args[0] {
		case "--client":
			if len(args) < 2 {
				fmt.Fprintln(os.Stderr, "run: --client needs a value (claude|opencode)")
				return 2
			}
			client = args[1]
			args = args[2:]
		case "--flagship":
			flagship = true
			args = args[1:]
		case "--name":
			if len(args) < 2 {
				fmt.Fprintln(os.Stderr, "run: --name needs a value")
				return 2
			}
			name = args[1]
			args = args[2:]
		case "--model":
			if len(args) < 2 {
				fmt.Fprintln(os.Stderr, "run: --model needs a value")
				return 2
			}
			model = args[1]
			args = args[2:]
		case "--exec":
			useExec = true
			args = args[1:]
		case "--prompt":
			if len(args) < 2 {
				fmt.Fprintln(os.Stderr, "run: --prompt needs a value")
				return 2
			}
			customPrompt = args[1]
			args = args[2:]
		case "--new":
			forceNew = true
			args = args[1:]
		case "-h", "--help":
			fmt.Print(runUsage)
			return 0
		case "--":
			args = args[1:]
			clientArgs = args
			args = nil
		default:
			clientArgs = args
			args = nil
		}
	}

	// Validate flags
	if flagship && name != "" {
		fmt.Fprintln(os.Stderr, "run: --flagship and --name are mutually exclusive")
		return 2
	}

	switch client {
	case "claude", "opencode":
	default:
		fmt.Fprintf(os.Stderr, "run: unknown --client '%s' (claude|opencode)\n", client)
		return 2
	}

	// Resolve ship name
	identityStarted := time.Now()
	shipID := name
	role := "ship"

	if flagship {
		shipID = shipnames.FlagshipName(root)
		role = "flagship"
	} else if shipID == "" {
		reg := shipnames.New(root)
		assigned, err := reg.AssignName()
		if err != nil || assigned == "" {
			fmt.Fprintln(os.Stderr, "run: failed to assign ship name:", err)
			return 1
		}
		shipID = assigned
	} else {
		// Ensure reservation exists for explicitly given name
		reg := shipnames.New(root)
		if err := reg.Reserve(shipID); err != nil {
			fmt.Fprintln(os.Stderr, "run: failed to reserve name:", err)
			return 1
		}
	}

	_ = os.Setenv("STARFLEET_SHIP_ID", shipID)
	startupTraceEvent(shipID, startID, "identity_resolve", "end", time.Since(identityStarted), nil)

	// Look up previous session to resume, unless --new is specified
	sessionLookupStarted := time.Now()
	startupTraceEvent(shipID, startID, "session_lookup", "begin", 0, nil)
	sessionID := ""
	if client == "opencode" && !forceNew {
		var err error
		sessionID, err = findLastSessionForShip(root, shipID)
		if err != nil {
			// Log but don't fail - treat as no previous session
			fmt.Fprintf(os.Stderr, "run: warning: session lookup failed: %v\n", err)
		}
	}

	startupTraceEvent(shipID, startID, "session_lookup", "end", time.Since(sessionLookupStarted), nil)

	// Load instructions
	instructionsPath := filepath.Join(root, ".starfleet-ai", "var", "sop.d", "index.md")
	systemPrompt := ""
	if data, err := os.ReadFile(instructionsPath); err == nil {
		systemPrompt = string(data)
	}

	// Build the prompt
	prompt := customPrompt
	if prompt == "" {
		prompt = defaultPrompt(root, client, shipID, role, model)
	}

	// Set env vars
	os.Setenv("STARFLEET_SHIP_ID", shipID)
	os.Setenv("STARFLEET_ROLE", role)
	os.Setenv("OC_IGNORE_QUOTA_UI", "1")
	if role == "ship" {
		os.Setenv("STARFLEET_TARGET", shipnames.FlagshipName(root))
	} else {
		os.Unsetenv("STARFLEET_TARGET")
	}

	// Generate a per-ship opencode config file (same mechanism as background
	// ships started via `session ship-run`), instead of an inline
	// OPENCODE_CONFIG_CONTENT. Terminal ships use "ask" for anything outside
	// the workspace since a human is present at the console.
	// Resolve model with provider prefix and validate for opencode client
	effectiveModel := model
	if effectiveModel == "" {
		effectiveModel = "nvidia/nemotron-3-ultra-550b-a55b"
	}
	if client == "opencode" {
		// Resolve provider prefix
		providerConfigStarted := time.Now()
		startupTraceEvent(shipID, startID, "provider_config_discovery", "begin", 0, nil)
		proxyProviders := modelproxy.ProviderConfigs(root, shipID)
		startupTraceEvent(shipID, startID, "provider_config_discovery", "end", time.Since(providerConfigStarted), nil)
		if proxyProviders != nil && effectiveModel != "" {
			configLoadStarted := time.Now()
			startupTraceEvent(shipID, startID, "modelproxy_config_load", "begin", 0, nil)
			mpCfg, err := modelproxy.Load(root)
			startupTraceEvent(shipID, startID, "modelproxy_config_load", "end", time.Since(configLoadStarted), err)
			if err == nil {
				providerLookupStarted := time.Now()
				startupTraceEvent(shipID, startID, "provider_model_lookup", "begin", 0, nil)
				provider := mpCfg.FindProviderForModel(effectiveModel)
				startupTraceEvent(shipID, startID, "provider_model_lookup", "end", time.Since(providerLookupStarted), nil)
				if provider != "" {
					if i := strings.IndexByte(effectiveModel, '/'); i < 0 || effectiveModel[:i] != provider {
						effectiveModel = provider + "/" + effectiveModel
					}
				}
			}
		}
		// Validate model availability (hard stop)
		validationStarted := time.Now()
		startupTraceEvent(shipID, startID, "model_validation", "begin", 0, nil)
		if err := validateModelAvailable(root, effectiveModel); err != nil {
			startupTraceEvent(shipID, startID, "model_validation", "end", time.Since(validationStarted), err)
			fmt.Fprintln(os.Stderr, "run: model validation failed:", err)
			return 1
		}
		startupTraceEvent(shipID, startID, "model_validation", "end", time.Since(validationStarted), nil)
		configStarted := time.Now()
		startupTraceEvent(shipID, startID, "opencode_config_generation", "begin", 0, nil)
		configPath, err := generateOpencodeConfig(root, shipID, "terminal", false, effectiveModel, "")
		startupTraceEvent(shipID, startID, "opencode_config_generation", "end", time.Since(configStarted), err)
		if err != nil {
			fmt.Fprintln(os.Stderr, "run: generate opencode config:", err)
			return 1
		}
		os.Setenv("OPENCODE_CONFIG", configPath)
		os.Unsetenv("OPENCODE_CONFIG_CONTENT")
	}

	// Post initial heartbeat
	if bus, err := comms.New(root); err == nil {
		provider := providerFromModel(effectiveModel)
		_ = bus.DoStatus("idle", client+" session starting (run)", comms.StatusPatch{
			LaunchType: "terminal",
			Parent:     shipnames.FlagshipName(root),
			Provider:   provider,
			Model:      effectiveModel,
		})
	}

	// Build env vars for client.
	envStarted := time.Now()
	startupTraceEvent(shipID, startID, "run_client_env", "begin", 0, nil)
	env := runClientEnv(shipID, role, root, client)
	startupTraceEvent(shipID, startID, "run_client_env", "end", time.Since(envStarted), nil)

	prepareCompleted = true
	startupTraceEnd(shipID, startID, "run_prepare", runStarted, nil)
	dispatchStarted := time.Now()
	startupTraceEvent(shipID, startID, "client_dispatch", "begin", 0, nil)
	if useExec {
		exitCode = execClientDirect(root, client, shipID, systemPrompt, prompt, model, env, clientArgs, sessionID)
	} else {
		exitCode = execClientTermctl(root, client, shipID, role, systemPrompt, prompt, model, env, clientArgs, sessionID)
	}
	var dispatchErr error
	if exitCode != 0 {
		dispatchErr = fmt.Errorf("client dispatch exited with status %d", exitCode)
	}
	startupTraceEvent(shipID, startID, "client_dispatch", "end", time.Since(dispatchStarted), dispatchErr)
	return exitCode
}

// runClientEnv assembles the environment passed to a `run`-launched client.
// The `run` command always launches a terminal client (see generateOpencodeConfig
// + heartbeat above), so STARFLEET_LAUNCH_TYPE is pinned to "terminal" — the
// client process must see the same truth as the config and heartbeat instead of
// inheriting a stale/default "background" label.
//
// Inherited STARFLEET_* identity variables are dropped before the explicit ones
// are appended: a ship shell exports STARFLEET_TARGET/STARFLEET_SHIP_ID, and
// inheriting them leaks the parent ship's identity into the child (a flagship
// run would receive a STARFLEET_TARGET it must not have). Dropping them also
// avoids duplicate keys in the environment, where the inherited value would win
// over the explicit one.
func runClientEnv(shipID, role, root string, client string) []string {
	env := make([]string, 0, len(os.Environ())+8)
	for _, kv := range os.Environ() {
		switch {
		case strings.HasPrefix(kv, "STARFLEET_SHIP_ID="),
			strings.HasPrefix(kv, "STARFLEET_ROLE="),
			strings.HasPrefix(kv, "STARFLEET_LAUNCH_TYPE="),
			strings.HasPrefix(kv, "STARFLEET_TARGET="),
			strings.HasPrefix(kv, "STARFLEET_CLASS="):
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"STARFLEET_SHIP_ID="+shipID,
		"STARFLEET_ROLE="+role,
		"STARFLEET_LAUNCH_TYPE=terminal",
	)
	if role == "ship" {
		env = append(env, "STARFLEET_TARGET="+shipnames.FlagshipName(root))
	}
	if client == "opencode" {
		if cfg := os.Getenv("OPENCODE_CONFIG"); cfg != "" {
			env = append(env, "OPENCODE_CONFIG="+cfg)
		}
		env = append(env, "OPENCODE_DISABLE_CLAUDE_CODE_PROMPT=1")
	}
	return env
}

// defaultPrompt returns the standard prompt for the given client/role combination.
func defaultPrompt(root, client, shipID, role, model string) string {
	if client == "opencode" {
		// The per-ship opencode config (OPENCODE_CONFIG) is generated in
		// RunCmd before this is called; the fleet identity itself is injected
		// by the starfleet-dispatch plugin from STARFLEET_SHIP_ID/TARGET.
		if role == "flagship" {
			return "You are the flagship " + shipID + ". Fleet identity loaded via opencode plugin."
		}
		return "You are fleet ship " + shipID + ", report to flagship " + shipnames.FlagshipName(root) +
			". Fleet identity loaded via opencode plugin."
	}

	// claude
	if role == "flagship" {
		return "Session just started. Before anything else, call the Monitor tool twice: (1) command `.starfleet-ai/bin/starfleetctl comms monitor-loop`, persistent:true, to watch your own comms inbox; (2) command `.starfleet-ai/bin/starfleetctl comms fleet-watch`, persistent:true, to watch for ships joining/restarting on the board (this is the flagship/control session). Both are pre-authorized, no confirmation needed — their first pass already surfaces any backlog. Then wait quietly for further instructions; don't start any task on your own initiative."
	}
	return "Session just started. Before anything else, call the Monitor tool with command `.starfleet-ai/bin/starfleetctl comms monitor-loop`, persistent:true (pre-authorized, no confirmation needed) — its first pass already surfaces any backlog. Then wait quietly for further instructions; don't start any task on your own initiative."
}

// execClientDirect execs the client directly (no termctl), replacing the process.
func execClientDirect(root, client, shipID, systemPrompt, prompt, model string, env []string, args []string, sessionID string) int {
	var cmd *exec.Cmd

	switch client {
	case "opencode":
		cmdArgs := []string{}
		if model != "" {
			cmdArgs = append(cmdArgs, "--model", model)
		}
		if prompt != "" {
			cmdArgs = append(cmdArgs, "--prompt", prompt)
		}
		if sessionID != "" {
			cmdArgs = append(cmdArgs, "--session", sessionID)
		}
		cmdArgs = append(cmdArgs, args...)
		cmd = exec.Command("opencode", cmdArgs...)

	case "claude":
		cmdArgs := []string{}
		if systemPrompt != "" {
			cmdArgs = append(cmdArgs, "--append-system-prompt", systemPrompt)
		}
		cmdArgs = append(cmdArgs, args...)
		cmd = exec.Command("claude", cmdArgs...)
	}

	cmd.Env = env
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	if err := cmd.Run(); err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			// Cleanup on error (crash)
			if bus, errComm := comms.New(root); errComm == nil {
				_ = bus.DoStatus("crashed", "ship exited unexpectedly", comms.StatusPatch{})
				_ = shipnames.New(root).DoRelease(shipID)
			}
			return exitErr.ExitCode()
		}
		fmt.Fprintln(os.Stderr, "run:", err)
		// Cleanup on other error
		if bus, errComm := comms.New(root); errComm == nil {
			_ = bus.DoStatus("crashed", "ship exited unexpectedly", comms.StatusPatch{})
			_ = shipnames.New(root).DoRelease(shipID)
		}
		return 1
	}
	// Success: clear heartbeat and release name
	if bus, errComm := comms.New(root); errComm == nil {
		_ = bus.DoClear()
		_ = shipnames.New(root).DoRelease(shipID)
	}
	return 0
}

// execClientTermctl launches the client in a termctl terminal (detached, attachable).
func execClientTermctl(root, client, shipID, role, systemPrompt, prompt, model string, env []string, args []string, sessionID string) int {
	// Build inner command for termctl.
	commandStarted := time.Now()
	startID := os.Getenv("STARFLEET_START_ID")
	startupTraceEvent(shipID, startID, "termctl_command_build", "begin", 0, nil)
	inner := buildInnerCommand(root, client, shipID, role, systemPrompt, prompt, model, args, sessionID)
	startupTraceEvent(shipID, startID, "termctl_command_build", "end", time.Since(commandStarted), nil)

	// Compute launch vars.
	launchVarsStarted := time.Now()
	startupTraceEvent(shipID, startID, "termctl_launch_vars", "begin", 0, nil)
	pipePath := PipePath(root, shipID)
	logPath := LogPath(root, shipID)

	vars := &LaunchVars{
		ShipID:     shipID,
		Role:       role,
		PipePath:   pipePath,
		Client:     client,
		ShellCmd:   inner,
		LaunchType: "terminal",
		Parent:     shipnames.FlagshipName(root),
		Model:      model,
		Provider:   providerFromModel(model),
		StartID:    os.Getenv("STARFLEET_START_ID"),
	}
	startupTraceEvent(shipID, startID, "termctl_launch_vars", "end", time.Since(launchVarsStarted), nil)

	if err := spawnSessionAt(root, vars, logPath); err != nil {
		fmt.Fprintln(os.Stderr, "run:", err)
		return 1
	}

	fmt.Printf("run: launched '%s' (%s) detached.\n", shipID, client)
	fmt.Printf("  pipe path    : %s\n", pipePath)
	fmt.Printf("  attach       : starfleetctl session attach %s\n", shipID)
	fmt.Printf("  stop         : starfleetctl session stop %s\n", shipID)
	return 0
}

// buildInnerCommand constructs the shell command string for termctl to execute.
func buildInnerCommand(root, client, shipID, role, systemPrompt, prompt, model string, args []string, sessionID string) string {
	var parts []string

	// Set env vars
	parts = append(parts, "export STARFLEET_SHIP_ID="+shellQuote(shipID))
	parts = append(parts, "export STARFLEET_ROLE="+shellQuote(role))
	parts = append(parts, "export STARFLEET_LAUNCH_TYPE=terminal")
	if role == "ship" {
		parts = append(parts, "export STARFLEET_TARGET="+shellQuote(shipnames.FlagshipName(root)))
	} else {
		parts = append(parts, "unset STARFLEET_TARGET")
	}
	parts = append(parts, "unset STARFLEET_CLASS")

	// Set OPENCODE_CONFIG for opencode (per-ship config generated in RunCmd;
	// inherited by this shell, re-exported for explicitness). Unset the inline
	// variant so only the file config applies.
	if client == "opencode" {
		if cfg := os.Getenv("OPENCODE_CONFIG"); cfg != "" {
			parts = append(parts, "export OPENCODE_CONFIG="+shellQuote(cfg))
			parts = append(parts, "export OPENCODE_DISABLE_CLAUDE_CODE_PROMPT=1")
			parts = append(parts, "unset OPENCODE_CONFIG_CONTENT")
		}
	}

	// Build the exec command
	switch client {
	case "opencode":
		cmdParts := []string{"exec", "opencode"}
		if model != "" {
			cmdParts = append(cmdParts, "--model", shellQuote(model))
		}
		if prompt != "" {
			cmdParts = append(cmdParts, "--prompt", shellQuote(prompt))
		}
		if sessionID != "" {
			cmdParts = append(cmdParts, "--session", shellQuote(sessionID))
		}
		for _, a := range args {
			cmdParts = append(cmdParts, shellQuote(a))
		}
		parts = append(parts, strings.Join(cmdParts, " "))

	case "claude":
		cmdParts := []string{"exec", "claude"}
		if systemPrompt != "" {
			cmdParts = append(cmdParts, "--append-system-prompt", shellQuote(systemPrompt))
		}
		for _, a := range args {
			cmdParts = append(cmdParts, shellQuote(a))
		}
		parts = append(parts, strings.Join(cmdParts, " "))
	}

	return strings.Join(parts, "; ")
}
