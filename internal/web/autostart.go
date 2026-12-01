// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult
//
// Package web provides the autostart/daemon functionality for the web server.
// Designed to be called from cron every minute to ensure the web console is running.
package web

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/metux/starfleetctl/internal/config"
	"github.com/metux/starfleetctl/internal/envkeys"
)

const (
	defaultListenAddr = "0.0.0.0:8080"
	defaultPIDFile    = ".starfleet-ai/var/web.pid"
	defaultStartingPIDFile = ".starfleet-ai/var/web.starting.pid"
	defaultLogFile    = ".starfleet-ai/var/log/web.log"

	webStartupTimeout = 2 * time.Minute
	webStartupPoll    = 250 * time.Millisecond
)

// autostartConfig holds resolved paths for autostart.
type autostartConfig struct {
	PIDFile         string
	StartingPIDFile string
	LogFile         string
}

// DefaultAutostartConfig returns default paths resolved to absolute.
func DefaultAutostartConfig(root string) autostartConfig {
	return autostartConfig{
		PIDFile:         filepath.Join(root, defaultPIDFile),
		StartingPIDFile: filepath.Join(root, defaultStartingPIDFile),
		LogFile: filepath.Join(root, defaultLogFile),
	}
}

// IsWebServerRunning reports whether the web server is actually serving.
//
// This used to be a bare TCP dial, which cannot tell a healthy server from a
// hung one: a listening socket with a full accept queue still completes the
// handshake in the kernel, even though the application never calls accept().
// That blindness is what let the frontend stay dead for 18 hours while the
// minute-cron called `web autostart` every minute and got "web server
// running" back — the port was open, the process just could not accept.
//
// So probe the application, not the socket: one real HTTP request, a bounded
// timeout, and require a 2xx. Autostart can then distinguish a serving daemon
// from one that is still starting or no longer accepting requests; it never
// spawns a duplicate while the original workspace process is still alive.
func IsWebServerRunning(addr string) bool {
	client := &http.Client{
		Timeout: 5 * time.Second,
		// Redirects are irrelevant for a liveness probe and following them
		// would only add round trips to a server that may be struggling.
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Get("http://" + addr + "/")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	// Drain a little so the connection can be reused/closed cleanly.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return resp.StatusCode >= 200 && resp.StatusCode < 300
}

// IsPIDAlive checks if a process with the given PID exists.
func IsPIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	process, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	// On Unix, FindProcess always succeeds, so send signal 0 to check.
	// NOTE: os.Signal(nil) is NOT a valid "probe" — Process.Signal rejects it
	// with "os: unsupported signal type", so the check would always report the
	// process as dead. Use syscall.Signal(0) (the real signal-0 probe).
	err = process.Signal(syscall.Signal(0))
	return err == nil
}

// ReadPID reads the PID from the PID file.
func ReadPID(pidFile string) (int, error) {
	data, err := os.ReadFile(pidFile)
	if err != nil {
		return 0, err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		return 0, err
	}
	return pid, nil
}

// WritePID writes the current process PID to the PID file.
func WritePID(pidFile string) error {
	if err := os.MkdirAll(filepath.Dir(pidFile), 0o755); err != nil {
		return err
	}
	return os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())), 0o644)
}

// RemovePID removes the PID file.
func RemovePID(pidFile string) error {
	return os.Remove(pidFile)
}

// EnsureLogDir creates the log directory.
func EnsureLogDir(logFile string) error {
	return os.MkdirAll(filepath.Dir(logFile), 0o755)
}

// Daemonize starts the web server as a background daemon.
// Returns the child PID.
func Daemonize(root, addr, logFile string) (int, error) {
	logF, err := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return 0, err
	}

	// Start with parent environment
	env := os.Environ()

	// Ensure API keys are available for background ships launched by this web server.
	// Cron-spawned daemons may lack NIM_API_KEY/GROQ_API_KEY/OPENCODE_API_KEY in
	// env — load from user opencode config, falling back to the shell profile.
	if !hasEnv(env, "NIM_API_KEY") || !hasEnv(env, "GROQ_API_KEY") || !hasEnv(env, "OPENCODE_API_KEY") {
		if keys, err := loadOpencodeAPIKeys(); err == nil {
			for k, v := range keys {
				if !hasEnv(env, k) {
					env = append(env, k+"="+v)
				}
			}
		}
		// Keys that live only in ~/.profile (e.g. OPENCODE_API_KEY) are not in
		// the opencode config — back-fill those from the shell profile too.
		for _, k := range []string{"NIM_API_KEY", "GROQ_API_KEY", "OPENCODE_API_KEY"} {
			if hasEnv(env, k) {
				continue
			}
			if v, ok := envkeys.ResolveMissing(k); ok {
				env = append(env, k+"="+v)
			}
		}
	}

	cmd := exec.Command(os.Args[0], "web", "start", "--addr", addr)
	cmd.Dir = root
	cmd.Stdout = logF
	cmd.Stderr = logF
	cmd.Stdin = nil
	// The daemon is often spawned by cron with a minimal PATH
	// (PATH=/usr/bin:/bin), which its children then inherit. Expand the PATH
	// so exec'd helpers (ss, git, ...) are found regardless of the caller's
	// environment.
	cmd.Env = append(env, "PATH="+daemonPath())
	// Detach from parent
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
		Pgid:    0,
	}

	if err := cmd.Start(); err != nil {
		logF.Close()
		return 0, err
	}
	pid := cmd.Process.Pid
	logF.Close()
	cmd.Process.Release()
	return pid, nil
}

// hasEnv checks if an environment variable is already set.
func hasEnv(env []string, key string) bool {
	prefix := key + "="
	for _, e := range env {
		if len(e) >= len(prefix) && e[:len(prefix)] == prefix {
			return true
		}
	}
	return false
}

// loadOpencodeAPIKeys reads NIM_API_KEY and GROQ_API_KEY from the user's
// opencode config file (~/.config/opencode/opencode.json) and returns them
// as a map. This ensures the web server daemon (started by cron with minimal
// env) can pass them to background ships.
func loadOpencodeAPIKeys() (map[string]string, error) {
	// User config location
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	configPath := filepath.Join(home, ".config", "opencode", "opencode.json")
	data, err := os.ReadFile(configPath)
	if err != nil {
		return nil, err
	}

	// Parse JSON to extract provider API keys
	var cfg struct {
		Provider map[string]struct {
			Options struct {
				APIKey string `json:"apiKey"`
			} `json:"options"`
		} `json:"provider"`
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, err
	}

	keys := make(map[string]string)
	for _, prov := range cfg.Provider {
		apiKey := prov.Options.APIKey
		// Resolve {env:VAR} references
		if strings.HasPrefix(apiKey, "{env:") && strings.HasSuffix(apiKey, "}") {
			varName := apiKey[5 : len(apiKey)-1]
			if val := os.Getenv(varName); val != "" {
				keys[varName] = val
			}
		}
	}
	return keys, nil
}

// lockAutostart serializes cron, flagship and manual autostart callers for
// one workspace. The lock is held through readiness confirmation so a slow
// startup cannot cause a second daemon to be spawned.
func lockAutostart(root string) (*os.File, error) {
	path := filepath.Join(root, ".starfleet-ai", "var", "web-autostart.lock")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func unlockAutostart(f *os.File) {
	if f == nil {
		return
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	_ = f.Close()
}

// webProcessForRoot finds an existing web-start process for this workspace and
// configured port. It is intentionally independent of the PID file: that file
// is only bookkeeping and may be stale or may not yet have been written.
func webProcessForRoot(root, port string) int {
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		rootAbs = root
	}
	for _, p := range webStartProcs() {
		if port != "" && p.Port != port {
			continue
		}
		cwd, err := os.Readlink(filepath.Join("/proc", strconv.Itoa(p.PID), "cwd"))
		if err != nil {
			continue
		}
		if samePath(procWorkspaceRoot(cwd), rootAbs) {
			return p.PID
		}
	}
	return 0
}

// webProcessBelongsToRoot verifies a specific PID against the command line
// and exact workspace root before any lifecycle signal is sent.
func webProcessBelongsToRoot(root string, pid int) bool {
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		rootAbs = root
	}
	for _, p := range webStartProcs() {
		if p.PID != pid {
			continue
		}
		cwd, err := os.Readlink(filepath.Join("/proc", strconv.Itoa(pid), "cwd"))
		if err != nil {
			return false
		}
		return samePath(procWorkspaceRoot(cwd), rootAbs)
	}
	return false
}

// waitForWebServer gives a newly spawned or already-starting daemon time to
// finish initialization. A live but not-yet-ready process is never duplicated.
func waitForWebServer(addr string, pid int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if IsWebServerRunning(addr) {
			return true
		}
		if pid > 0 && !IsPIDAlive(pid) {
			return false
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(webStartupPoll)
	}
}

// Autostart checks if web server is running, starts it as daemon if not.
// Returns true if server is running (either was already running or was started).
// Designed to be called from cron every minute.
func Autostart(root string) (bool, error) {
	lock, err := lockAutostart(root)
	if err != nil {
		return false, fmt.Errorf("lock web autostart: %w", err)
	}
	defer unlockAutostart(lock)

	cfg, err := config.Load(root)
	if err != nil {
		return false, err
	}
	addr := cfg.Web.ListenAddr
	_, expectedPort, err := net.SplitHostPort(addr)
	if err != nil {
		return false, fmt.Errorf("invalid web listen address %q: %w", addr, err)
	}
	ac := DefaultAutostartConfig(root)

	if err := cleanupWrongPortProcesses(addr, root); err != nil {
		return false, err
	}
	if IsWebServerRunning(addr) {
		if pid := webProcessForRoot(root, expectedPort); pid > 0 {
			if err := os.WriteFile(ac.PIDFile, []byte(strconv.Itoa(pid)), 0o644); err != nil {
				return false, fmt.Errorf("write web PID file after readiness: %w", err)
			}
			_ = RemovePID(ac.StartingPIDFile)
		}
		return true, nil
	}

	// A live process may simply still be in New()/startup. Wait for that
	// process instead of spawning another one and racing for the same port.
	if pid := webProcessForRoot(root, expectedPort); pid != 0 {
		if waitForWebServer(addr, pid, webStartupTimeout) {
			if err := os.WriteFile(ac.PIDFile, []byte(strconv.Itoa(pid)), 0o644); err != nil {
				return false, fmt.Errorf("write web PID file after readiness: %w", err)
			}
			_ = RemovePID(ac.StartingPIDFile)
			return true, nil
		}
		if IsPIDAlive(pid) {
			return false, fmt.Errorf("web process %d is still alive but did not become ready on %s within %s; refusing to start a duplicate", pid, addr, webStartupTimeout)
		}
	}

	// Remove only a stale PID file. A live PID that is not one of our
	// workspace/port processes is not ours to signal or otherwise disturb.
	if pid, err := ReadPID(ac.PIDFile); err == nil && !IsPIDAlive(pid) {
		_ = RemovePID(ac.PIDFile)
	}
	if err := EnsureLogDir(ac.LogFile); err != nil {
		return false, err
	}

	daemonStarted := time.Now()
	pid, err := Daemonize(root, addr, ac.LogFile)
	fmt.Fprintf(os.Stderr, "web autostart: daemonize preparation/spawn took %s\n", time.Since(daemonStarted))
	if err != nil {
		return false, fmt.Errorf("daemonize: %w", err)
	}
	// Separate startup marker lets web stop find this process before the
	// canonical PID file is published after successful HTTP readiness.
	if err := os.WriteFile(ac.StartingPIDFile, []byte(strconv.Itoa(pid)), 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "web autostart: write startup marker: %v\n", err)
	}
	readyStarted := time.Now()
	if waitForWebServer(addr, pid, webStartupTimeout) {
		fmt.Fprintf(os.Stderr, "web autostart: pid %d became HTTP-ready after %s\n", pid, time.Since(readyStarted))
		// Publish the PID only after the process has successfully bound and
		// served an HTTP request. Before that, /proc process discovery is the
		// source of truth for an in-progress startup.
		if err := os.WriteFile(ac.PIDFile, []byte(strconv.Itoa(pid)), 0o644); err != nil {
			return false, fmt.Errorf("write web PID file after readiness: %w", err)
		}
		_ = RemovePID(ac.StartingPIDFile)
		return true, nil
	}
	if !IsPIDAlive(pid) {
		if recorded, readErr := ReadPID(ac.PIDFile); readErr == nil && recorded == pid {
			_ = RemovePID(ac.PIDFile)
		}
		if recorded, readErr := ReadPID(ac.StartingPIDFile); readErr == nil && recorded == pid {
			_ = RemovePID(ac.StartingPIDFile)
		}
		return false, fmt.Errorf("web process %d exited before becoming ready on %s; inspect %s", pid, addr, ac.LogFile)
	}
	return false, fmt.Errorf("web process %d is still starting but did not become ready on %s within %s; inspect %s", pid, addr, webStartupTimeout, ac.LogFile)
}

// cleanupWrongPortProcesses finds and kills any starfleetctl web processes
// from the SAME ROOT that are listening on ports other than the configured address.
func cleanupWrongPortProcesses(expectedAddr string, root string) error {
	// Parse expected port
	_, expectedPort, err := net.SplitHostPort(expectedAddr)
	if err != nil {
		return nil // not our problem
	}

	// Get our root's absolute path for comparison
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		rootAbs = root
	}

	for _, p := range webStartProcs() {
		if p.Port == "" || p.Port == expectedPort {
			continue
		}
		// Check if this process belongs to our root by comparing cwd
		cwdPath := filepath.Join("/proc", strconv.Itoa(p.PID), "cwd")
		target, err := os.Readlink(cwdPath)
		if err != nil {
			continue // cannot determine cwd, skip
		}
		targetAbs, err := filepath.Abs(target)
		if err != nil {
			continue
		}
		// Only kill processes that belong to OUR workspace root. Compare the
		// process's own workspace root (the nearest ancestor carrying a
		// .starfleet-ai/ marker) for EXACT equality — not a path prefix: a
		// nested workspace (e.g. an isolated testbed under _WORK_/) has its
		// own .starfleet-ai/ and must not be treated as ours. A prefix check
		// wrongly killed such nested instances on every autostart run.
		procRoot := procWorkspaceRoot(targetAbs)
		if procRoot == "" || !samePath(procRoot, rootAbs) {
			continue // different (or undeterminable) workspace root, don't touch
		}
		// Kill process on wrong port from same root
		process, err := os.FindProcess(p.PID)
		if err == nil {
			process.Kill()
		}
	}
	return nil
}

// procWorkspaceRoot returns the mpbt-workspace root that the process working in
// cwd belongs to: the nearest ancestor directory carrying a .starfleet-ai/
// marker (the defining per-workspace landmark). Returns "" when none is found
// (unrelated process), so the caller must not treat it as its own.
func procWorkspaceRoot(cwd string) string {
	dir := cwd
	for {
		if fi, err := os.Stat(filepath.Join(dir, ".starfleet-ai")); err == nil && fi.IsDir() {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// samePath reports whether a and b denote the same filesystem location after
// resolving to absolute, cleaned paths.
func samePath(a, b string) bool {
	aa, err1 := filepath.Abs(a)
	bb, err2 := filepath.Abs(b)
	if err1 != nil || err2 != nil {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	return filepath.Clean(aa) == filepath.Clean(bb)
}

// webProcInfo holds info about a starfleetctl web process
type webProcInfo struct {
	PID  int
	Port string
}

// webStartProcs finds all starfleetctl "web start" processes (the daemon and
// any foreground instance) via /proc, along with the port from their
// "--addr HOST:PORT" argument. Pure /proc scan — no external tools, so it
// works regardless of the daemon's PATH.
func webStartProcs() []webProcInfo {
	var procs []webProcInfo
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		cmdline, err := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline"))
		if err != nil {
			continue
		}
		args := strings.Split(strings.TrimSuffix(string(cmdline), "\x00"), "\x00")
		if !webStartArgs(args) {
			continue
		}
		procs = append(procs, webProcInfo{PID: pid, Port: webAddrPort(args)})
	}
	return procs
}

// webStartArgs reports whether the /proc cmdline args belong to a
// "starfleetctl web start" invocation.
func webStartArgs(args []string) bool {
	for i := 0; i < len(args)-1; i++ {
		if args[i] == "web" && args[i+1] == "start" {
			return true
		}
	}
	return false
}

// webAddrPort extracts the port from a "--addr HOST:PORT" argument pair.
func webAddrPort(args []string) string {
	for i := 0; i < len(args)-1; i++ {
		if args[i] == "--addr" {
			if _, port, err := net.SplitHostPort(args[i+1]); err == nil {
				return port
			}
		}
	}
	return ""
}

// daemonPath returns the PATH the web daemon should run with: the caller's
// PATH first, then the standard bin/sbin dirs (and the user's ~/.local/bin and
// ~/bin). This makes the daemon independent of a minimal environment passed
// down by cron.
func daemonPath() string {
	extra := []string{"/usr/local/sbin", "/usr/sbin", "/usr/local/bin"}
	if home, err := os.UserHomeDir(); err == nil {
		extra = append(extra, filepath.Join(home, ".local", "bin"), filepath.Join(home, "bin"))
	}
	seen := map[string]bool{}
	var parts []string
	for _, d := range append(filepath.SplitList(os.Getenv("PATH")), extra...) {
		if d == "" || seen[d] {
			continue
		}
		seen[d] = true
		parts = append(parts, d)
	}
	return strings.Join(parts, string(os.PathListSeparator))
}

// killWebProcOnPort kills a starfleetctl web process bound to the given listen
// address (e.g. "0.0.0.0:8080") that belongs to OUR workspace root. Scoping by
// root — not just port — matters because nested workspaces (e.g. the testbed)
// share the port-matching space; killing by port alone could take down an
// unrelated instance on the same port.
func killWebProcOnPort(root, addr string) error {
	_, expectedPort, err := net.SplitHostPort(addr)
	if err != nil {
		return nil
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		rootAbs = root
	}
	for _, p := range webStartProcs() {
		if p.Port != expectedPort {
			continue
		}
		cwd, err := os.Readlink(filepath.Join("/proc", strconv.Itoa(p.PID), "cwd"))
		if err != nil {
			continue
		}
		if !samePath(procWorkspaceRoot(cwd), rootAbs) {
			continue // different workspace root, don't touch
		}
		if process, err := os.FindProcess(p.PID); err == nil {
			process.Kill()
		}
	}
	return nil
}

// Stop stops the web server daemon.
func Stop(root string) error {
	ac := DefaultAutostartConfig(root)
	// Check both the published PID and the in-progress startup marker. Verify
	// each PID against its command line and exact workspace before signalling.
	for _, pidFile := range []string{ac.PIDFile, ac.StartingPIDFile} {
		pid, err := ReadPID(pidFile)
		if err == nil && webProcessBelongsToRoot(root, pid) {
			if process, err := os.FindProcess(pid); err == nil {
				_ = process.Kill()
			}
		}
		if err := RemovePID(pidFile); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// Restart stops the web server if running, then starts it again.
func Restart(root string) error {
	cfg, err := config.Load(root)
	if err != nil {
		return err
	}
	addr := cfg.Web.ListenAddr

	Stop(root)
	// Wait for the port to be freed.
	time.Sleep(500 * time.Millisecond)

	// If the port is still busy, the PID file was missing or stale and Stop
	// could not kill the daemon. Kill the starfleetctl web process bound to
	// the configured address so Autostart actually replaces it instead of
	// seeing the port as busy and returning early.
	if IsWebServerRunning(addr) {
		if err := killWebProcOnPort(root, addr); err != nil {
			return err
		}
		time.Sleep(300 * time.Millisecond)
	}

	_, err = Autostart(root)
	return err
}
