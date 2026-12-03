// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package web

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// newTestServer returns a web Server rooted at a fresh temp git repo.
func newTestServer(t *testing.T) *Server {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		cmd := exec.Command(args[0], args[1:]...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("git", "init", "-q")
	run("git", "config", "user.email", "test@test")
	run("git", "config", "user.name", "test")

	s, err := New(dir, "127.0.0.1:0")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s
}

// seedTopic writes a topic file directly (simulating task capture output).
func seedTopic(t *testing.T, s *Server, slug, title, body string) {
	t.Helper()
	path := filepath.Join(s.dash.TopicsDir(), slug+".md")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	src := "---\ntitle: " + title + "\n" +
		"category: active\nkind: task\nstatus: open\n" +
		"assigned-to: \"—\"\ncreated-by: \"Enterprise\"\n" +
		"created: \"2026-07-15T00:00:00Z\"\ndoc_ref: \"—\"\n" +
		"---\n\n" + body
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
}

// apiGet/apiPost drive the mux directly, returning status + decoded body.
func apiGet(t *testing.T, h http.Handler, url string) (int, map[string]any) {
	t.Helper()
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, url, nil))
	var m map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &m)
	return rr.Code, m
}

// apiGetRaw returns the raw response body for array-returning endpoints.
func apiGetRaw(t *testing.T, h http.Handler, url string) (int, []byte) {
	t.Helper()
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, url, nil))
	return rr.Code, rr.Body.Bytes()
}

func apiPost(t *testing.T, h http.Handler, url string, v any) (int, string) {
	t.Helper()
	buf, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, url, bytes.NewReader(buf)))
	return rr.Code, rr.Body.String()
}

// TestTopicAPIRoundTrip exercises the full-text view/edit flow:
// GET returns the seeded body, POST rewrites body + title through the
// sanctioned dashboard path (committing locally with push=false), and the
// change is visible on a subsequent GET.
func TestTopicAPIRoundTrip(t *testing.T) {
	s := newTestServer(t)
	slug := "task-round-trip"
	seedTopic(t, s, slug, "Round Trip Task", "Some body text.\n")
	h := s.Handler()

	code, got := apiGet(t, h, "/api/topic/"+slug)
	if code != http.StatusOK {
		t.Fatalf("GET status %d", code)
	}
	if got["body"] != "Some body text.\n" || got["title"] != "Round Trip Task" {
		t.Fatalf("GET content wrong: %+v", got)
	}

	code, resp := apiPost(t, h, "/api/topic/"+slug,
		map[string]any{"title": "Edited Title", "body": "Edited body text.\n", "push": false})
	if code != http.StatusOK {
		t.Fatalf("POST status %d: %s", code, resp)
	}

	code, got = apiGet(t, h, "/api/topic/"+slug)
	if code != http.StatusOK {
		t.Fatalf("GET after POST status %d", code)
	}
	if got["body"] != "Edited body text.\n" || got["title"] != "Edited Title" {
		t.Fatalf("updated content wrong: %+v", got)
	}

	// The sanctioned commit ran (single-file, local only).
	out, err := exec.Command("git", "-C", s.Root, "log", "--oneline").Output()
	if err != nil {
		t.Fatalf("git log: %v", err)
	}
	if !strings.Contains(string(out), "web: topic update "+slug) {
		t.Fatalf("expected commit message not found in log:\n%s", out)
	}
}

// TestTopicAPISubdirSlug verifies the path-based route keeps a category slug's
// slashes intact (starfleet/task-x -> topics/starfleet/task-x.md).
func TestTopicAPISubdirSlug(t *testing.T) {
	s := newTestServer(t)
	slug := "starfleet/task-x"
	seedTopic(t, s, slug, "Subdir Task", "subdir body\n")
	h := s.Handler()

	code, got := apiGet(t, h, "/api/topic/"+slug)
	if code != http.StatusOK {
		t.Fatalf("GET status %d (body %v)", code, got)
	}
	if got["body"] != "subdir body\n" || got["slug"] != slug {
		t.Fatalf("subdir content wrong: %+v", got)
	}
}

// TestTopicAPICategoryMove verifies relocating a topic to another category
// through the edit API: the slug gains the category prefix, the file moves
// into the category subdirectory, frontmatter status/assignment/category are
// updated, and moving back to toplevel (category "") works too.
func TestTopicAPICategoryMove(t *testing.T) {
	s := newTestServer(t)
	slug := "task-x"
	seedTopic(t, s, slug, "Task X", "body\n")
	h := s.Handler()

	// Move toplevel -> starfleet/.
	code, resp := apiPost(t, h, "/api/topic/"+slug,
		map[string]any{"title": "Task X", "body": "body\n", "category": "starfleet",
			"status": "assigned", "assigned_to": "Reliant", "push": false})
	if code != http.StatusOK {
		t.Fatalf("POST move status %d: %s", code, resp)
	}
	newSlug := "starfleet/task-x"
	if _, err := os.Stat(filepath.Join(s.dash.TopicsDir(), newSlug+".md")); err != nil {
		t.Fatalf("moved file missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(s.dash.TopicsDir(), slug+".md")); !os.IsNotExist(err) {
		t.Fatalf("old file still present: %v", err)
	}
	if code, got := apiGet(t, h, "/api/topic/"+newSlug); code != http.StatusOK {
		t.Fatalf("GET new slug status %d", code)
	} else {
		if got["category"] != "starfleet" || got["status"] != "assigned" || got["assigned_to"] != "Reliant" {
			t.Fatalf("moved topic fields wrong: %+v", got)
		}
	}
	if code, _ := apiGet(t, h, "/api/topic/"+slug); code != http.StatusNotFound {
		t.Fatalf("GET old slug: want 404, got %d", code)
	}

	// Move back starfleet/ -> toplevel.
	code, resp = apiPost(t, h, "/api/topic/"+newSlug,
		map[string]any{"title": "Task X", "body": "body\n", "category": "", "push": false})
	if code != http.StatusOK {
		t.Fatalf("POST move-back status %d: %s", code, resp)
	}
	if _, err := os.Stat(filepath.Join(s.dash.TopicsDir(), slug+".md")); err != nil {
		t.Fatalf("back-moved file missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(s.dash.TopicsDir(), newSlug+".md")); !os.IsNotExist(err) {
		t.Fatalf("starfleet/ file still present: %v", err)
	}
	if code, got := apiGet(t, h, "/api/topic/"+slug); code != http.StatusOK {
		t.Fatalf("GET original slug status %d", code)
	} else if got["category"] != "" {
		t.Fatalf("toplevel category wrong: %+v", got)
	}

	// The sanctioned move commits ran (git log contains both messages).
	out, err := exec.Command("git", "-C", s.Root, "log", "--oneline").Output()
	if err != nil {
		t.Fatalf("git log: %v", err)
	}
	for _, want := range []string{"web: topic move task-x -> starfleet/task-x",
		"web: topic move starfleet/task-x -> task-x"} {
		if !strings.Contains(string(out), want) {
			t.Fatalf("expected commit %q not found in log:\n%s", want, out)
		}
	}
}

// TestTopicAPIErrors checks the failure paths: unknown slug -> 404, bad JSON
// and unknown method -> 4xx.
func TestTopicAPIErrors(t *testing.T) {
	s := newTestServer(t)
	seedTopic(t, s, "task-x", "X", "body\n")
	h := s.Handler()

	if code, _ := apiGet(t, h, "/api/topic/does-not-exist"); code != http.StatusNotFound {
		t.Fatalf("GET unknown slug: want 404, got %d", code)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/topic/task-x", bytes.NewReader([]byte("{bad"))))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("POST bad json: want 400, got %d", rr.Code)
	}
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodDelete, "/api/topic/task-x", nil))
	if rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE: want 405, got %d", rr.Code)
	}
	if code, _ := apiGet(t, h, "/api/topic/"); code != http.StatusBadRequest {
		t.Fatalf("GET empty slug: want 400, got %d", code)
	}
}

// TestDaemonPath verifies the web daemon's PATH is expanded with the standard
// bin/sbin dirs so exec'd helpers (ss, git) are found even when the daemon is
// spawned by cron with a minimal PATH.
func TestDaemonPath(t *testing.T) {
	t.Setenv("PATH", "/usr/bin:/bin")
	got := daemonPath()
	for _, want := range []string{"/usr/bin", "/usr/sbin", "/usr/local/sbin", "/usr/local/bin"} {
		if !strings.Contains(got, want) {
			t.Errorf("daemonPath() = %q, want it to contain %q", got, want)
		}
	}
}

// TestWebStartArgs verifies the /proc cmdline detection for daemon processes.
func TestWebStartArgs(t *testing.T) {
	if !webStartArgs([]string{"./.starfleet-ai/bin/starfleetctl", "web", "start", "--addr", "0.0.0.0:8080"}) {
		t.Error("webStartArgs: expected 'web start' to be detected")
	}
	if webStartArgs([]string{"starfleetctl", "web", "restart"}) {
		t.Error("webStartArgs: 'web restart' must not be detected as 'web start'")
	}
	if webStartArgs([]string{"git", "status"}) {
		t.Error("webStartArgs: unrelated process detected")
	}
}

// TestWebAddrPort verifies --addr port extraction from cmdline args.
func TestWebAddrPort(t *testing.T) {
	args := []string{"./.starfleet-ai/bin/starfleetctl", "web", "start", "--addr", "0.0.0.0:8080"}
	if port := webAddrPort(args); port != "8080" {
		t.Errorf("webAddrPort(%v) = %q, want 8080", args, port)
	}
}

// TestAPIBoardIncludesTimers verifies that the board API attaches each
// ship's timers to its board entry.
func TestAPIBoardIncludesTimers(t *testing.T) {
	s := newTestServer(t)
	root := s.Root

	statusDir := filepath.Join(root, ".starfleet-ai", "var", "comms", "status")
	if err := os.MkdirAll(statusDir, 0o755); err != nil {
		t.Fatal(err)
	}
	status := `{"agent":"Alpha","state":"working","project":"proj"}`
	if err := os.WriteFile(filepath.Join(statusDir, "Alpha.json"), []byte(status), 0o644); err != nil {
		t.Fatal(err)
	}

	timersDir := filepath.Join(root, ".starfleet-ai", "var", "timers")
	if err := os.MkdirAll(timersDir, 0o755); err != nil {
		t.Fatal(err)
	}
	timerJSON := `{"id":"t-1","description":"poll CI","owner":"Alpha","type":"ship","text":"check CI","schedule":{"type":"interval","interval_sec":900},"enabled":true,"next_fire":0,"persistent":false}`
	if err := os.WriteFile(filepath.Join(timersDir, "t-1.json"), []byte(timerJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	code, raw := apiGetRaw(t, s.Handler(), "/api/board")
	if code != 200 {
		t.Fatalf("status = %d, want 200", code)
	}
	var rows []map[string]any
	if err := json.Unmarshal(raw, &rows); err != nil {
		t.Fatalf("unmarshal board: %v (body: %s)", err, raw)
	}
	if len(rows) != 1 {
		t.Fatalf("got %d board rows, want 1 (body: %s)", len(rows), raw)
	}
	timers, ok := rows[0]["timers"].([]any)
	if !ok {
		t.Fatalf("board row has no timers array: %s", raw)
	}
	if len(timers) != 1 {
		t.Fatalf("got %d timers, want 1", len(timers))
	}
	tm := timers[0].(map[string]any)
	if tm["id"] != "t-1" {
		t.Errorf("timer id = %v, want t-1", tm["id"])
	}
	if tm["owner"] != nil {
		t.Errorf("unexpected owner field leaked into TimerInfo: %v", tm["owner"])
	}
}

// writeOrphanFixture creates a task assigned to a ship with (a) no board
// entry = orphan, and (b) a live board entry = not an orphan.
func writeOrphanFixture(t *testing.T, s *Server) {
	t.Helper()
	writeTopicAssigned := func(slug, assigned, status string) {
		path := filepath.Join(s.dash.TopicsDir(), slug+".md")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		src := "---\ntitle: " + slug + "\n" +
			"category: active\nkind: task\nstatus: " + status + "\n" +
			"assigned-to: \"" + assigned + "\"\ncreated-by: \"Enterprise\"\n" +
			"created: \"2026-09-07T00:00:00Z\"\ndoc_ref: \"—\"\n" +
			"---\n\nBody\n"
		if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeTopicAssigned("task-vanished", "Stargazer", "assigned")
	writeTopicAssigned("task-live", "Galactica", "assigned")
	// Live heartbeat for Galactica only.
	statusDir := filepath.Join(s.Root, ".starfleet-ai", "var", "comms", "status")
	if err := os.MkdirAll(statusDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(statusDir, "Galactica.json"),
		[]byte(`{"agent":"Galactica","state":"idle","epoch":0}`), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestAPITasksOrphans verifies GET /api/tasks/orphans returns only the tasks
// assigned to ships missing from the board.
func TestAPITasksOrphans(t *testing.T) {
	s := newTestServer(t)
	writeOrphanFixture(t, s)

	code, raw := apiGetRaw(t, s.Handler(), "/api/tasks/orphans")
	if code != 200 {
		t.Fatalf("status = %d, want 200", code)
	}
	var rows []struct {
		Slug       string `json:"slug"`
		AssignedTo string `json:"assigned_to"`
		Status     string `json:"status"`
	}
	if err := json.Unmarshal(raw, &rows); err != nil {
		t.Fatalf("unmarshal orphans: %v (body: %s)", err, raw)
	}
	if len(rows) != 1 || rows[0].Slug != "task-vanished" || rows[0].AssignedTo != "Stargazer" {
		t.Fatalf("got %+v, want [task-vanished/Stargazer]", rows)
	}
}

// TestAPITasksOrphansEmpty verifies the endpoint returns an empty JSON array
// (not null) when no orphans exist.
func TestAPITasksOrphansEmpty(t *testing.T) {
	s := newTestServer(t)
	writeOrphanFixture(t, s)
	// Give Stargazer a board entry too -> no orphans remain.
	statusDir := filepath.Join(s.Root, ".starfleet-ai", "var", "comms", "status")
	if err := os.WriteFile(filepath.Join(statusDir, "Stargazer.json"),
		[]byte(`{"agent":"Stargazer","state":"idle","epoch":0}`), 0o644); err != nil {
		t.Fatal(err)
	}

	code, raw := apiGetRaw(t, s.Handler(), "/api/tasks/orphans")
	if code != 200 {
		t.Fatalf("status = %d, want 200", code)
	}
	if strings.TrimSpace(string(raw)) != "[]" {
		t.Fatalf("body = %s, want []", raw)
	}
}


func TestAPIShipsIncludesRuntimeHealth(t *testing.T) {
	s := newTestServer(t)
	statusDir := filepath.Join(s.Root, ".starfleet-ai", "var", "comms", "status")
	if err := os.MkdirAll(statusDir, 0o755); err != nil {
		t.Fatal(err)
	}
	status := `{"agent":"TestShip","state":"working","runtime":"waiting","health":"degraded","runtime_updated":"2026-11-27T12:00:00Z","health_updated":"2026-11-27T12:01:00Z","health_reason":"provider retry"}`
	if err := os.WriteFile(filepath.Join(statusDir, "TestShip.json"), []byte(status), 0o644); err != nil {
		t.Fatal(err)
	}

	code, raw := apiGetRaw(t, s.Handler(), "/api/ships")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", code, raw)
	}
	var rows []map[string]any
	if err := json.Unmarshal(raw, &rows); err != nil {
		t.Fatalf("unmarshal ships: %v (body: %s)", err, raw)
	}
	if len(rows) != 1 {
		t.Fatalf("got %d ships, want 1 (body: %s)", len(rows), raw)
	}
	row := rows[0]
	for key, want := range map[string]string{
		"runtime": "waiting",
		"health": "degraded",
		"runtime_updated": "2026-11-27T12:00:00Z",
		"health_updated": "2026-11-27T12:01:00Z",
		"health_reason": "provider retry",
	} {
		if row[key] != want {
			t.Errorf("%s = %v, want %q (row: %+v)", key, row[key], want, row)
		}
	}
}


func TestAPIWormholeReconcileWithoutCommsBus(t *testing.T) {
	s := &Server{Root: t.TempDir()}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/api/wormhole/reconcile", nil)
	s.apiWormholeReconcile(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d: %s", recorder.Code, http.StatusOK, recorder.Body.String())
	}
	if recorder.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", recorder.Header().Get("Cache-Control"))
	}
	var snapshot map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &snapshot); err != nil {
		t.Fatalf("decode reconciliation response: %v", err)
	}
}

func TestAPIWormholeReconcileIsReadOnlyGET(t *testing.T) {
	s := newTestServer(t)
	code, raw := apiGetRaw(t, s.Handler(), "/api/wormhole/reconcile")
	if code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200: %s", code, raw)
	}
	var snapshot map[string]any
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		t.Fatalf("decode reconciliation: %v: %s", err, raw)
	}
	board, ok := snapshot["board_source"].(map[string]any)
	if !ok || board["available"] != true {
		t.Fatalf("board source = %#v", snapshot["board_source"])
	}
	wormholeSource, ok := snapshot["wormhole_source"].(map[string]any)
	if !ok || wormholeSource["available"] != true || wormholeSource["enabled"] != false {
		t.Fatalf("wormhole source = %#v", snapshot["wormhole_source"])
	}
	if _, ok := snapshot["generated_at"].(string); !ok {
		t.Fatalf("generated_at missing: %#v", snapshot["generated_at"])
	}

	status, body := apiPost(t, s.Handler(), "/api/wormhole/reconcile", map[string]any{})
	if status != http.StatusMethodNotAllowed {
		t.Fatalf("POST status = %d, want 405: %s", status, body)
	}
}
