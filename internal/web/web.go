// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult
//
// Package web is a minimalist, mobile-first web interface for the fleet. It
// does NOT reimplement any fleet logic — it drives the EXISTING starfleetctl
// packages (comms, dashboard, task) in-process, exactly like the CLI
// subcommands do, so the web UI and `starfleetctl <cmd>` stay in lockstep.
// The frontend (embedded index.html) is plain HTML/CSS/JS with no dependencies,
// so it renders well even on tiny mobile screens and never needs a build step.
package web

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/X11Libre/go-x11proto/tk/term/termctl"
	"github.com/metux/starfleetctl/internal/comms"
	"github.com/metux/starfleetctl/internal/config"
	"github.com/metux/starfleetctl/internal/dashboard"
	"github.com/metux/starfleetctl/internal/filestore"
	"github.com/metux/starfleetctl/internal/modelproxy"
	"github.com/metux/starfleetctl/internal/ocsessions"
	"github.com/metux/starfleetctl/internal/reports"
	"github.com/metux/starfleetctl/internal/session"
	"github.com/metux/starfleetctl/internal/sop"
	"github.com/metux/starfleetctl/internal/task"
	"github.com/metux/starfleetctl/internal/timer"
	"github.com/metux/starfleetctl/internal/wormhole"
)

//go:embed index.html
var indexFS embed.FS

// Server holds the resolved workspace root + HTTP handler.
type Server struct {
	Root string
	Addr string
	bus  *comms.Bus
	dash *dashboard.Dashboard
	sop  *sop.SOP
	mux  *http.ServeMux
}

// New builds a web Server rooted at the given workspace root, bound to addr
// (e.g. ":8080" or "127.0.0.1:8080"). The comms board identity is taken
// from the environment exactly like `comms` (STARFLEET_SHIP_ID etc.).
func New(root, addr string) (*Server, error) {
	stage := time.Now()
	log.Printf("web startup: initializing comms")
	b, err := comms.New(root)
	log.Printf("web startup: comms initialization took %s", time.Since(stage))
	if err != nil {
		return nil, fmt.Errorf("web: comms: %w", err)
	}
	// Allow the web frontend's bus identity to be configured via the web
	// config file (web.ship_id / web.ship_handle) or the STARFLEET_WEB_SHIP_ID
	// env override, independent of the process environment the server was
	// launched from. Without this, the frontend would appear on the bus under
	// whatever STARFLEET_SHIP_ID the launching shell happened to
	// export (or user@host), which is why it could show the wrong ship name.
	log.Printf("web startup: loading web identity config")
	stage = time.Now()
	if cfg, cerr := config.Load(root); cerr == nil {
		log.Printf("web startup: identity config load took %s", time.Since(stage))
		shipID := os.Getenv("STARFLEET_WEB_SHIP_ID")
		if shipID == "" {
			shipID = cfg.Web.ShipID
		}
		if shipID != "" {
			b.ShipID = shipID
			b.ShipIDSet = true
			// Propagate so any spawn/child shares the same bus identity.
			_ = os.Setenv("STARFLEET_SHIP_ID", shipID)
			if h := cfg.Web.ShipHandle; h != "" {
				b.Handle = h
				_ = os.Setenv("STARFLEET_AGENT_HANDLE", h)
			}
		}
	}
	log.Printf("web startup: initializing dashboard")
	stage = time.Now()
	d, err := dashboard.New(root)
	log.Printf("web startup: dashboard initialization took %s", time.Since(stage))
	if err != nil {
		return nil, fmt.Errorf("web: dashboard: %w", err)
	}
	log.Printf("web startup: initializing SOP")
	stage = time.Now()
	sopInst, err := sop.New(root)
	log.Printf("web startup: SOP initialization took %s", time.Since(stage))
	if err != nil {
		return nil, fmt.Errorf("web: sop: %w", err)
	}
	s := &Server{Root: root, Addr: addr, bus: b, dash: d, sop: sopInst, mux: http.NewServeMux()}
	s.routes()
	return s, nil
}

// Handler returns the http.Handler for embedding / testing.
func (s *Server) Handler() http.Handler { return s.mux }

func (s *Server) routes() {
	s.mux.HandleFunc("/api/board", s.apiBoard)
	s.mux.HandleFunc("/api/wormhole/reconcile", s.apiWormholeReconcile)
	s.mux.HandleFunc("/api/msgs", s.apiMsgs)
	s.mux.HandleFunc("/api/inbox", s.apiInbox)
	s.mux.HandleFunc("/api/asks", s.apiAsks)
	s.mux.HandleFunc("/api/events", s.apiEvents)
	s.mux.HandleFunc("/api/tasks", s.apiTasks)
	s.mux.HandleFunc("/api/tasks/orphans", s.apiTasksOrphans)
	s.mux.HandleFunc("/api/tell", s.apiTell)
	s.mux.HandleFunc("/api/cmd", s.apiCmd)
	s.mux.HandleFunc("/api/task", s.apiTask)
	s.mux.HandleFunc("/api/topic/", s.apiTopicDispatch)
	s.mux.HandleFunc("/api/identity", s.apiIdentity)
	s.mux.HandleFunc("/api/fleet-info", s.apiFleetInfo)
	s.mux.HandleFunc("/api/models", s.apiModels)
	s.mux.HandleFunc("/api/models/check", s.apiModelCheck)
	s.mux.HandleFunc("/api/timers", s.apiTimers)
	s.mux.HandleFunc("/api/timer", s.apiTimerCreate)
	s.mux.HandleFunc("/api/timer/", s.apiTimerDispatch)
	s.mux.HandleFunc("/api/timer/worker", s.apiTimerWorker)
	s.mux.HandleFunc("/api/web/restart", s.apiWebRestart)
	s.mux.HandleFunc("/api/ship", s.apiShipLaunch)
	s.mux.HandleFunc("/api/ship/", s.apiShipDispatch)
	s.mux.HandleFunc("/api/ships", s.apiShips)
	s.mux.HandleFunc("/api/templates", s.apiTemplatesList)
	s.mux.HandleFunc("/api/store/", s.apiStoreFile)
	s.mux.HandleFunc("/api/files", s.apiFileList)
	s.mux.HandleFunc("/api/files/raw", s.apiFileRaw)
	s.mux.HandleFunc("/api/files/save", s.apiFileSave)
	s.mux.HandleFunc("/api/sop", s.apiSOPList)          // GET list
	s.mux.HandleFunc("/api/sop/", s.apiSOPDispatch)     // GET/POST /api/sop/<slug>
	s.mux.HandleFunc("/api/sop/reload", s.apiSOPReload) // POST broadcast reload
	s.mux.HandleFunc("/api/reports", s.apiReports)
	s.mux.HandleFunc("/api/reports/", s.apiReportDispatch)
	s.mux.HandleFunc("/api/sessions", s.apiSessions)
	s.mux.HandleFunc("/api/sessions/", s.apiSessionDispatch)
	s.mux.HandleFunc("/api/oclog", s.apiOCLog)
	s.mux.HandleFunc("/api/purge", s.apiPurge)
	s.mux.HandleFunc("/api/meta-models", s.apiMetaModels)
	s.mux.HandleFunc("/api/meta-models/", s.apiMetaModelDispatch)
	s.mux.HandleFunc("/api/meta-models/sessions", s.apiMetaModelSessions)
	s.mux.HandleFunc("/api/meta-models/switch", s.apiMetaModelSwitch)
	s.mux.HandleFunc("/api/meta-models/force", s.apiMetaModelForce)
	s.mux.HandleFunc("/", s.serveIndex)

	// logging middleware: wrap the mux
	wrapped := http.NewServeMux()
	wrapped.Handle("/", loggingMiddleware(s.mux))
	s.mux = wrapped
}

// loggingMiddleware logs requests
func loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.Printf("web: %s %s", r.Method, r.URL.Path)
		next.ServeHTTP(w, r)
	})
}

// Run starts the HTTP server (blocking). Registers the web frontend on the
// fleet board (heartbeat) and refreshes it periodically so the server appears
// as a live ship, exactly like any CLI or opencode ship.
func (s *Server) Run() error {
	cfg, cerr := config.Load(s.Root)
	if cerr != nil {
		cfg = config.DefaultConfig()
	}
	interval := time.Duration(cfg.Comms.HeartbeatMS) * time.Millisecond
	if interval <= 0 {
		interval = 300 * time.Second
	}

	// Bind before reporting readiness. The old ListenAndServe call happened
	// after the "listening" log line, so bind failures looked like successful
	// starts in web.log.
	stage := time.Now()
	listener, err := net.Listen("tcp", s.Addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", s.Addr, err)
	}
	log.Printf("web startup: socket bind on %s took %s", s.Addr, time.Since(stage))
	defer listener.Close()
	fmt.Printf("starfleet web: listening on http://%s  (workspace: %s)\n", s.Addr, s.Root)

	// Start accepting HTTP immediately after the socket is bound; initial
	// heartbeat I/O must not delay the readiness probe.
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- http.Serve(listener, s.mux)
	}()

	stage = time.Now()
	_ = s.bus.DoStatus("idle", "web console", comms.StatusPatch{
		LaunchType: "web",
	})
	log.Printf("web startup: initial comms heartbeat took %s", time.Since(stage))

	done := make(chan struct{})
	go s.heartbeatLoop(interval, done)

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sig
		close(done)
		_ = s.bus.DoClear()
		os.Exit(0)
	}()

	err = <-serveDone
	close(done)
	_ = s.bus.DoClear()
	return err
}

// heartbeatLoop refreshes the heartbeat timestamp every interval until done
// is closed.  Matches the pattern used by comms-monitor-loop (DoTouch).
func (s *Server) heartbeatLoop(interval time.Duration, done <-chan struct{}) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			_ = s.bus.DoTouch()
		case <-done:
			return
		}
	}
}

// ---- API helpers ----

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	// A nil slice encodes as `null`, not `[]`. The frontend then does
	// `taskState.rows = rows` and later `rows.length`, which throws
	// "Cannot read properties of null" on a desktop browser and "rows is
	// null" on older WebKit — i.e. an empty result surfaces as a crash
	// instead of an empty list. Normalise nil slices here, once, instead of
	// guarding each handler: apiTasksOrphans already had a local nil guard
	// and the other list endpoints did not.
	// []byte is excluded on purpose: encoding/json renders it as a base64
	// string, not an array, so it carries data rather than a list. Turning a
	// nil []byte into an empty one would silently change `null` into `""`.
	if rv := reflect.ValueOf(v); rv.Kind() == reflect.Slice &&
		rv.IsNil() && rv.Type().Elem().Kind() != reflect.Uint8 {
		v = reflect.MakeSlice(rv.Type(), 0, 0).Interface()
	}
	_ = enc.Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": msg})
}

// truncate returns s truncated to at most n characters.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// BoardEntryWithTimers extends boardEntryJSON with timer information.
type BoardEntryWithTimers struct {
	comms.BoardEntryJSON
	Timers []TimerInfo `json:"timers,omitempty"`
}

// TimerInfo represents a summary of a timer for board display.
type TimerInfo struct {
	ID          string `json:"id"`
	Description string `json:"description"`
	Kind        string `json:"kind"`
	NextFire    int64  `json:"next_fire"`
	Target      string `json:"target"`
	Status      string `json:"status"`
	Text        string `json:"text"`
	Type        string `json:"type"`
	Persistent  bool   `json:"persistent"`
}

func (s *Server) apiWormholeReconcile(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	var board []comms.BoardEntryJSON
	if s.bus != nil {
		board = s.bus.BoardEntries()
	}
	writeJSON(w, wormhole.Reconcile(s.Root, s.bus, board))
}

func (s *Server) apiBoard(w http.ResponseWriter, r *http.Request) {
	board := s.bus.BoardEntries()

	// Fetch all timers.
	timers, err := timer.ListAllTimers(s.Root)
	if err != nil {
		timers = []*timer.TimerRecord{}
	}

	// Group timers by owner.
	timersByOwner := make(map[string][]TimerInfo)
	for _, t := range timers {
		if t.Owner == "" {
			continue
		}
		kind := string(t.Schedule.Type)
		status := "active"
		if !t.Enabled {
			status = "paused"
		}
		target := targetDesc(t.Target.Type, t.Target.Value, s.bus.ShipID)
		timersByOwner[t.Owner] = append(timersByOwner[t.Owner], TimerInfo{
			ID:          t.ID,
			Description: t.Description,
			Kind:        kind,
			NextFire:    t.NextFire,
			Target:      target,
			Status:      status,
			Text:        truncate(t.Text, 60),
			Type:        t.Type,
			Persistent:  t.Persistent,
		})
	}

	// Combine board entries with timer info.
	var result []BoardEntryWithTimers
	for _, e := range board {
		entry := BoardEntryWithTimers{
			BoardEntryJSON: e,
			Timers:         timersByOwner[e.Agent],
		}
		result = append(result, entry)
	}

	writeJSON(w, result)
}

func targetDesc(tt timer.TargetType, value, self string) string {
	switch tt {
	case timer.TargetFleet:
		return "fleet"
	case timer.TargetFleetAll:
		return "fleet-all"
	default:
		if value == "" || value == self {
			return self
		}
		return value
	}
}

func (s *Server) apiMsgs(w http.ResponseWriter, r *http.Request) {
	// Optional ?ship=<name> filter: only messages involving that ship
	// (sent by it, addressed to it, or a broadcast to all). Used by the
	// per-ship conversation view in the frontend.
	ship := strings.TrimSpace(r.URL.Query().Get("ship"))

	// Optional ?limit=<n>: only the newest n messages (avoids parsing the
	// whole store on every poll — the bus tab polls this continuously).
	// When ?ship= is also given, the limit applies after the per-ship
	// conversation filter.
	var limit int
	if v := r.URL.Query().Get("limit"); v != "" {
		fmt.Sscanf(v, "%d", &limit)
	}

	if ship == "" {
		if limit > 0 {
			writeJSON(w, s.bus.RecentMsgRecordsJSON(limit))
		} else {
			writeJSON(w, s.bus.AllMsgRecordsJSON())
		}
		return
	}

	if limit > 0 {
		writeJSON(w, s.bus.ConversationRecentRecordsJSON(ship, limit))
		return
	}

	msgs := s.bus.Conversation(ship)
	// Optional sort parameter: "age" (default, newest first), "age-asc" (oldest first)
	if r.URL.Query().Get("sort") == "age-asc" {
		// Reverse the default (newest first) to get oldest first
		for i, j := 0, len(msgs)-1; i < j; i, j = i+1, j-1 {
			msgs[i], msgs[j] = msgs[j], msgs[i]
		}
	}
	writeJSON(w, msgs)
}

func (s *Server) apiInbox(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, s.bus.AllInboxRecordsJSON())
}

func (s *Server) apiAsks(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, s.bus.AllAskRecordsJSON())
}

func (s *Server) apiEvents(w http.ResponseWriter, r *http.Request) {
	n := 20
	if v := r.URL.Query().Get("n"); v != "" {
		fmt.Sscanf(v, "%d", &n)
	}
	writeJSON(w, s.bus.TailEvents(n))
}

func (s *Server) apiPurge(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "method not allowed — POST required")
		return
	}
	var req struct {
		OlderThan string `json:"olderThan"`
		All       bool   `json:"all"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, "invalid JSON: "+err.Error())
		return
	}
	if err := s.bus.DoPurgeOld(req.OlderThan, req.All); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, map[string]string{"status": "ok"})
}

func (s *Server) apiTasks(w http.ResponseWriter, r *http.Request) {
	// Topics are read live from disk (source of truth); there is no separate
	// index to refresh. Try non-strict first (skip invalid files).
	metas, err := s.dash.LoadAllTopicsJSON(false)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, metas)
}

// apiTasksOrphans handles GET /api/tasks/orphans — returns orphan tasks
// (assigned to ships that no longer exist on the board).
func (s *Server) apiTasksOrphans(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, 405, "method not allowed")
		return
	}
	orphans, err := task.RunOrphansOnly(s.Root)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if orphans == nil {
		orphans = []task.OrphanTask{}
	}
	writeJSON(w, orphans)
}

// apiTopicDispatch routes /api/topic/<slug> — full-text view/edit of a
// dashboard topic (used for the task detail view):
//
//	GET  -> full topic (frontmatter + markdown body)
//	POST {title?, body, category?, status?, assigned_to?, commit_msg?, push?}
//	      -> rewrite body/frontmatter via the sanctioned dashboard path and
//	      commit (+ push by default). Changing category relocates the topic
//	      to that subdirectory (slug prefix changes), otherwise edits in place.
func (s *Server) apiTopicDispatch(w http.ResponseWriter, r *http.Request) {
	slug := strings.TrimPrefix(r.URL.Path, "/api/topic/")
	if slug == "" {
		writeErr(w, 400, "slug required — /api/topic/<slug>")
		return
	}
	switch r.Method {
	case http.MethodGet:
		s.apiTopicGet(w, slug)
	case http.MethodPost:
		s.apiTopicUpdate(w, r, slug)
	default:
		writeErr(w, 405, "method not allowed")
	}
}

func (s *Server) apiTopicGet(w http.ResponseWriter, slug string) {
	m, body, err := s.dash.DoTopicLoad(slug)
	if err != nil {
		writeErr(w, 404, err.Error())
		return
	}
	writeJSON(w, map[string]any{
		"slug":        m.Slug,
		"category":    dashboard.SlugCategory(m.Slug),
		"title":       m.Title,
		"body":        body,
		"kind":        m.Kind,
		"status":      m.Status,
		"assigned_to": m.AssignedTo,
		"created_by":  m.CreatedBy,
		"created":     m.Created,
	})
}

// apiTopicUpdate rewrites a topic's full text (and optionally its title)
// through the sanctioned dashboard path (DoTopicLoad -> DoTopicUpdate ->
// DoTopicCommit), never touching the topic file directly. It commits and,
// unless push=false, pushes — an explicit full-text edit is meant to
// propagate to the fleet; if the git remote is unreachable the error
// surfaces to the caller instead of silently dropping the push.
func (s *Server) apiTopicUpdate(w http.ResponseWriter, r *http.Request, slug string) {
	var p struct {
		Title      string  `json:"title"`
		Body       string  `json:"body"`
		Category   *string `json:"category"`
		Status     *string `json:"status"`
		AssignedTo *string `json:"assigned_to"`
		CommitMsg  string  `json:"commit_msg"`
		Push       *bool   `json:"push"`
	}
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
		writeErr(w, 400, "bad json: "+err.Error())
		return
	}
	m, _, err := s.dash.DoTopicLoad(slug)
	if err != nil {
		writeErr(w, 404, err.Error())
		return
	}
	if p.Title != "" {
		m.Title = p.Title
	}
	if p.Status != nil && *p.Status != "" {
		m.Status = *p.Status
	}
	if p.AssignedTo != nil {
		m.AssignedTo = *p.AssignedTo
	}
	newSlug := slug
	if p.Category != nil && *p.Category != dashboard.SlugCategory(slug) {
		newSlug, err = s.dash.DoTopicMove(slug, *p.Category, m, p.Body)
		if err != nil {
			writeErr(w, 500, "move: "+err.Error())
			return
		}
	} else if err := s.dash.DoTopicUpdate(slug, m, p.Body); err != nil {
		writeErr(w, 500, "write: "+err.Error())
		return
	}
	msg := strings.TrimSpace(p.CommitMsg)
	if msg == "" {
		if newSlug != slug {
			msg = "web: topic move " + slug + " -> " + newSlug
		} else {
			msg = "web: topic update " + slug
		}
	}
	push := true
	if p.Push != nil {
		push = *p.Push
	}
	if newSlug != slug {
		if err := s.dash.DoTopicCommitMove(slug, newSlug, msg, push); err != nil {
			writeErr(w, 500, "commit: "+err.Error())
			return
		}
	} else if err := s.dash.DoTopicCommit(slug, msg, push); err != nil {
		writeErr(w, 500, "commit: "+err.Error())
		return
	}
	writeJSON(w, map[string]any{"ok": true, "slug": newSlug})
}

// apiSOPList handles GET /api/sop — returns all SOP fragments as JSON.
// Also handles POST /api/sop for creating new fragments.
func (s *Server) apiSOPList(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		category := strings.TrimSpace(r.URL.Query().Get("category"))
		metas, warnings, err := s.sop.LoadAllFragments()
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		type frag struct {
			Slug        string `json:"slug"`
			Title       string `json:"title"`
			Order       int    `json:"order"`
			Owner       string `json:"owner,omitempty"`
			IsStarfleet bool   `json:"is_starfleet"`
		}
		var out []frag
		for _, m := range metas {
			if category != "" && category != "all" {
				// Check if slug starts with category/
				if category == "starfleet-instructions" {
					if !m.IsStarfleet {
						continue
					}
				} else if !strings.HasPrefix(m.Slug, category+"/") && m.Slug != category {
					continue
				}
			}
			out = append(out, frag{m.Slug, m.Title, m.Order, m.Owner, m.IsStarfleet})
		}
		writeJSON(w, map[string]any{"fragments": out, "warnings": warnings})
	case http.MethodPost:
		s.apiSOPCreate(w, r)
	default:
		writeErr(w, 405, "method not allowed")
	}
}

// apiSOPDispatch routes /api/sop/<slug> — full fragment view/edit:
//
//	GET  /api/sop/<slug>             -> get fragment (frontmatter + body)
//	POST /api/sop/<slug>             -> update fragment
func (s *Server) apiSOPDispatch(w http.ResponseWriter, r *http.Request) {
	slug := strings.TrimPrefix(r.URL.Path, "/api/sop/")
	if slug == "" {
		writeErr(w, 400, "slug required — /api/sop/<slug>")
		return
	}
	switch r.Method {
	case http.MethodGet:
		s.apiSOPGet(w, slug)
	case http.MethodPost:
		s.apiSOPUpdate(w, r, slug)
	default:
		writeErr(w, 405, "method not allowed")
	}
}

// apiSOPCreate handles POST /api/sop — creates a new SOP fragment.
// Body: {slug, title, body, order?, owner?, is_starfleet?, commit_msg?, push?}
func (s *Server) apiSOPCreate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "method not allowed")
		return
	}
	var p struct {
		Slug        string  `json:"slug"`
		Title       string  `json:"title"`
		Body        string  `json:"body"`
		Order       *int    `json:"order"`
		Owner       *string `json:"owner"`
		IsStarfleet *bool   `json:"is_starfleet"`
		CommitMsg   string  `json:"commit_msg"`
		Push        *bool   `json:"push"`
	}
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
		writeErr(w, 400, "bad json: "+err.Error())
		return
	}
	if p.Slug == "" || p.Title == "" {
		writeErr(w, 400, "slug and title are required")
		return
	}
	order := 0
	if p.Order != nil {
		order = *p.Order
	}
	owner := ""
	if p.Owner != nil {
		owner = *p.Owner
	}
	isStarfleet := false
	if p.IsStarfleet != nil {
		isStarfleet = *p.IsStarfleet
	}
	// Determine target directory
	var targetDir string
	if isStarfleet {
		targetDir = s.sop.StarfleetFragmentsDir()
	} else {
		targetDir = s.sop.FragmentsDir()
	}
	// Check if already exists
	targetPath := filepath.Join(targetDir, p.Slug+".md")
	if _, err := os.Stat(targetPath); err == nil {
		writeErr(w, 409, "fragment already exists: "+p.Slug)
		return
	}
	// Create the fragment
	m := sop.FragmentMeta{Slug: p.Slug, Title: p.Title, Order: order, Owner: owner, IsStarfleet: isStarfleet}
	tmpDir := filepath.Join(config.WorkDir(s.Root), "tmp")
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		writeErr(w, 500, "tmp dir: "+err.Error())
		return
	}
	tmp, err := os.CreateTemp(tmpDir, "sop.*.md")
	if err != nil {
		writeErr(w, 500, "temp file: "+err.Error())
		return
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	body := p.Body
	if body == "" {
		body = "(fill in)\n"
	}
	if err := sop.WriteFragmentFile(tmpName, m, body); err != nil {
		tmp.Close()
		writeErr(w, 500, "write: "+err.Error())
		return
	}
	if err := tmp.Close(); err != nil {
		writeErr(w, 500, "close: "+err.Error())
		return
	}
	if err := s.sop.DoWrite(p.Slug, tmpName); err != nil {
		writeErr(w, 500, "write+reindex: "+err.Error())
		return
	}
	msg := strings.TrimSpace(p.CommitMsg)
	if msg == "" {
		msg = "web: sop create " + p.Slug
	}
	push := true
	if p.Push != nil {
		push = *p.Push
	}
	if err := s.sop.DoCommit(p.Slug, msg, push); err != nil {
		writeErr(w, 500, "commit: "+err.Error())
		return
	}
	writeJSON(w, map[string]any{"ok": true, "slug": p.Slug})
}

func (s *Server) apiSOPGet(w http.ResponseWriter, slug string) {
	data, err := os.ReadFile(s.sop.FragmentPath(slug))
	if err != nil {
		writeErr(w, 404, err.Error())
		return
	}
	m, body, perr := sop.ParseFragmentFile(data)
	if perr != nil && !errors.Is(perr, sop.ErrFragmentNoFrontmatter) && !errors.Is(perr, sop.ErrFragmentUnterminated) {
		writeErr(w, 500, perr.Error())
		return
	}
	writeJSON(w, map[string]any{
		"slug":         m.Slug,
		"title":        m.Title,
		"order":        m.Order,
		"owner":        m.Owner,
		"body":         body,
		"is_starfleet": m.IsStarfleet,
		"parse_error":  perr != nil,
	})
}

func (s *Server) apiSOPUpdate(w http.ResponseWriter, r *http.Request, slug string) {
	var p struct {
		Title     string  `json:"title"`
		Body      string  `json:"body"`
		Order     *int    `json:"order"`
		Owner     *string `json:"owner"`
		CommitMsg string  `json:"commit_msg"`
		Push      *bool   `json:"push"`
	}
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
		writeErr(w, 400, "bad json: "+err.Error())
		return
	}
	// Load existing fragment to preserve fields not provided
	existing, _, _ := s.sop.LoadAllFragments()
	var existingMeta sop.FragmentMeta
	found := false
	for _, m := range existing {
		if m.Slug == slug {
			existingMeta = m
			found = true
			break
		}
	}
	if !found {
		writeErr(w, 404, "fragment not found: "+slug)
		return
	}
	// Build updated metadata
	m := existingMeta
	if p.Title != "" {
		m.Title = p.Title
	}
	if p.Order != nil {
		m.Order = *p.Order
	}
	if p.Owner != nil {
		m.Owner = *p.Owner
	}
	// Write fragment to temp file, then use DoWrite (which reindexes)
	tmpDir := filepath.Join(config.WorkDir(s.Root), "tmp")
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		writeErr(w, 500, "tmp dir: "+err.Error())
		return
	}
	tmp, err := os.CreateTemp(tmpDir, "sop.*.md")
	if err != nil {
		writeErr(w, 500, "temp file: "+err.Error())
		return
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := sop.WriteFragmentFile(tmpName, m, p.Body); err != nil {
		tmp.Close()
		writeErr(w, 500, "write: "+err.Error())
		return
	}
	if err := tmp.Close(); err != nil {
		writeErr(w, 500, "close: "+err.Error())
		return
	}
	if err := s.sop.DoWrite(slug, tmpName); err != nil {
		writeErr(w, 500, "write+reindex: "+err.Error())
		return
	}
	msg := strings.TrimSpace(p.CommitMsg)
	if msg == "" {
		msg = "web: sop update " + slug
	}
	push := true
	if p.Push != nil {
		push = *p.Push
	}
	if err := s.sop.DoCommit(slug, msg, push); err != nil {
		writeErr(w, 500, "commit: "+err.Error())
		return
	}
	writeJSON(w, map[string]any{"ok": true, "slug": slug})
}

// apiSOPReload broadcasts a command to all ships to reload their SOP index.
// This is called after SOP changes so ships pick up the updated index on next session restart.
func (s *Server) apiSOPReload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "method not allowed")
		return
	}
	// Broadcast a command to all ships to reload SOPs
	// The plugin handles "sop-reload" command by clearing the session so the ship restarts
	// and reloads the SOP index on next startup.
	_, err := s.bus.Command("all", "sop-reload", "")
	if err != nil {
		writeErr(w, 500, "broadcast failed: "+err.Error())
		return
	}
	writeJSON(w, map[string]any{"ok": true, "message": "SOP reload command broadcasted to all ships"})
}

// apiIdentity reports the web server's own fleet identity (what the bus sees
// the viewer as) so the UI can show "you are: <ship>" and default the
// sender of tells appropriately.
func (s *Server) apiIdentity(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{
		"ship_id": s.bus.ShipID,
		"handle":  s.bus.Handle,
		"project": s.bus.Project,
	})
}

// apiFleetInfo returns fleet-wide identity (name, description) for the web header.
func (s *Server) apiFleetInfo(w http.ResponseWriter, r *http.Request) {
	// Get fleet config from the loaded config
	cfg, err := config.Load(s.Root)
	var name, description string
	if err == nil && cfg != nil {
		name = cfg.Fleet.Name
		description = cfg.Fleet.Description
	}
	// Fallbacks
	if name == "" {
		name = "Fleet console"
	}
	// Allow env override
	if env := os.Getenv("STARFLEET_FLEET_NAME"); env != "" {
		name = env
	}
	if env := os.Getenv("STARFLEET_FLEET_DESCRIPTION"); env != "" {
		description = env
	}
	writeJSON(w, map[string]any{
		"name":        name,
		"description": description,
	})
}

// apiTell POSTs a directive: {"target": "all"|"<ship>", "text": "..."}.
// Delegates to comms.Tell / broadcast — the same code path as
// `comms tell` / `comms broadcast`. Body via JSON or form.
func (s *Server) apiTell(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "method not allowed")
		return
	}
	target, text, replyTo := "", "", ""
	if strings.Contains(r.Header.Get("Content-Type"), "application/json") {
		var p struct {
			Target  string `json:"target"`
			Text    string `json:"text"`
			ReplyTo string `json:"reply_to"`
		}
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			writeErr(w, 400, "bad json: "+err.Error())
			return
		}
		target, text = p.Target, p.Text
		replyTo = strings.TrimSpace(p.ReplyTo)
	} else {
		target = r.FormValue("target")
		text = r.FormValue("text")
		replyTo = strings.TrimSpace(r.FormValue("reply_to"))
	}
	target = strings.TrimSpace(target)
	text = strings.TrimSpace(text)
	if target == "" || text == "" {
		writeErr(w, 400, "target and text are required")
		return
	}
	id, err := s.bus.Tell(target, text, replyTo)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, map[string]any{"id": id, "target": target, "reply_to": replyTo})
}

// apiCmd posts a command (type="command") to a ship — same as
// `comms cmd <target> <verb> [args]`. Unlike apiTell, the payload
// is dispatched through the plugin's command handler, not injected
// as a system prompt.
func (s *Server) apiCmd(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "method not allowed")
		return
	}
	var p struct {
		Target string `json:"target"`
		Verb   string `json:"verb"`
		Args   string `json:"args"`
	}
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
		writeErr(w, 400, "bad json: "+err.Error())
		return
	}
	p.Target = strings.TrimSpace(p.Target)
	p.Verb = strings.TrimSpace(p.Verb)
	if p.Target == "" || p.Verb == "" {
		writeErr(w, 400, "target and verb are required")
		return
	}
	id, err := s.bus.Command(p.Target, p.Verb, p.Args)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, map[string]any{"id": id, "target": p.Target, "verb": p.Verb})
}

// apiTask captures or mutates a dashboard task via the sanctioned task
// package — never touches topic files directly. Accepts:
//
//	POST   {title, desc?, assign?, status?}  -> task capture
//	POST   {slug, ship?}                     -> task assign
//	POST   {slug}                            -> task unassign
//	POST   {slug, status}                    -> task status
//	DELETE {slug}                            -> task delete (rm)
func (s *Server) apiTask(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodDelete:
		var p struct {
			Slug string `json:"slug"`
		}
		if strings.Contains(r.Header.Get("Content-Type"), "application/json") {
			if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
				writeErr(w, 400, "bad json: "+err.Error())
				return
			}
		} else {
			p.Slug = r.FormValue("slug")
		}
		if p.Slug == "" {
			writeErr(w, 400, "need slug")
			return
		}
		code, err := task.RunDelete(s.Root, p.Slug, true)
		if err != nil {
			writeErr(w, 400, err.Error())
			return
		}
		if code != 0 {
			writeErr(w, 422, fmt.Sprintf("task delete exited with code %d", code))
			return
		}
		writeJSON(w, map[string]any{"ok": true})
		return
	case http.MethodPost:
		// fall through to existing logic
	default:
		writeErr(w, 405, "method not allowed")
		return
	}

	var p struct {
		Title    string `json:"title"`
		Desc     string `json:"desc"`
		Slug     string `json:"slug"`
		Ship     string `json:"ship"`
		Assign   string `json:"assign"` // "" | "auto"/"__auto__" | "<ship>"
		Status   string `json:"status"`
		Unassign bool   `json:"unassign"`
		Category string `json:"category"`
	}
	if strings.Contains(r.Header.Get("Content-Type"), "application/json") {
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			writeErr(w, 400, "bad json: "+err.Error())
			return
		}
	} else {
		// ParseForm() alone makes r.Form non-nil before FormValue() runs, which
		// suppresses FormValue's implicit multipart parse — so a FormData body
		// (what the web UI's fetch() sends) would yield empty fields. Parse
		// both explicitly.
		_ = r.ParseForm()
		_ = r.ParseMultipartForm(32 << 20)
		p.Title = r.FormValue("title")
		p.Desc = r.FormValue("desc")
		p.Slug = r.FormValue("slug")
		p.Ship = r.FormValue("ship")
		p.Assign = r.FormValue("assign")
		p.Status = r.FormValue("status")
		p.Unassign = r.FormValue("unassign") == "1" || r.FormValue("unassign") == "true"
	}

	// Normalize the assign token: "auto" / "" from the UI => "__auto__"
	// sentinel understood by the task package.
	assign := strings.TrimSpace(p.Assign)
	if assign == "auto" {
		assign = "__auto__"
	}

	// Tasks are captured locally (noPush) by default: a LAN viewer must never
	// block on a (possibly unreachable) git remote. The dashboard reindex +
	// bus directive still happen; only the push to origin is skipped.
	const noPush = true

	var code int
	var err error
	switch {
	case p.Slug != "" && p.Status != "":
		code, err = task.RunCaptureStatus(s.Root, p.Slug, p.Status, noPush)
	case p.Slug != "" && p.Unassign:
		code, err = task.RunUnassignOnly(s.Root, p.Slug, noPush)
	case p.Slug != "" && (p.Ship != "" || assign != ""):
		ship := p.Ship
		if ship == "" {
			ship = assign
		}
		code, err = task.RunAssignOnly(s.Root, p.Slug, ship, noPush)
	case p.Title != "":
		code, err = task.RunCaptureOnly(s.Root, p.Title, p.Desc, assign, p.Category, s.bus.ShipID, noPush)
	default:
		writeErr(w, 400, "need title (capture) or slug+status / slug+assign / slug(unassign)")
		return
	}
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if code != 0 {
		writeErr(w, 422, fmt.Sprintf("task command exited with code %d", code))
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

// apiTimers lists all timers across all stores.
func (s *Server) apiTimers(w http.ResponseWriter, r *http.Request) {
	showAll := r.URL.Query().Get("all") == "1"
	var all []*timer.TimerRecord
	for _, td := range timer.TimerDirs(s.Root) {
		store, err := timer.NewStore(td.Dir)
		if err != nil {
			continue
		}
		timers, err := store.List()
		if err != nil {
			continue
		}
		all = append(all, timers...)
	}
	if !showAll {
		var filtered []*timer.TimerRecord
		for _, t := range all {
			if t.Owner == s.bus.ShipID {
				filtered = append(filtered, t)
			}
		}
		all = filtered
	}
	if all == nil {
		all = []*timer.TimerRecord{}
	}
	writeJSON(w, all)
}

// apiTimerCreate handles POST /api/timer for creating timers.
func (s *Server) apiTimerCreate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "method not allowed")
		return
	}
	s.timerCreate(w, r)
}

// apiTimerDispatch handles /api/timer/{id}, /api/timer/{id}/pause, /api/timer/{id}/resume, /api/timer/{id}/run.
func (s *Server) apiTimerDispatch(w http.ResponseWriter, r *http.Request) {
	// Strip /api/timer/ prefix to get the path remainder.
	rest := strings.TrimPrefix(r.URL.Path, "/api/timer/")

	if rest == "" || rest == "worker" {
		writeErr(w, 400, "need timer id")
		return
	}

	// Check for /{id}/pause or /{id}/resume.
	if strings.HasSuffix(rest, "/pause") || strings.HasSuffix(rest, "/resume") {
		s.timerToggle(w, r, rest)
		return
	}

	// Check for /{id}/run (fire timer immediately).
	if strings.HasSuffix(rest, "/run") {
		if r.Method != http.MethodPost {
			writeErr(w, 405, "method not allowed")
			return
		}
		id := strings.TrimSuffix(rest, "/run")
		s.timerRunNow(w, r, id)
		return
	}

	// Plain DELETE /api/timer/{id}.
	if r.Method == http.MethodDelete {
		s.timerDelete(w, r, rest)
		return
	}
	writeErr(w, 405, "method not allowed")
}

// timerRunNow fires a timer immediately by setting its NextFire to now
// and notifying the timer worker to pick it up on the next poll.
func (s *Server) timerRunNow(w http.ResponseWriter, r *http.Request, id string) {
	for _, td := range timer.TimerDirs(s.Root) {
		store, err := timer.NewStore(td.Dir)
		if err != nil {
			continue
		}
		rec, err := store.Get(id)
		if err == nil {
			if !rec.Enabled {
				writeErr(w, 409, "timer is disabled (pause)")
				return
			}
			// Set NextFire to now so it fires on the next worker poll.
			rec.NextFire = time.Now().Unix()
			if err := store.Update(rec); err != nil {
				writeErr(w, 500, err.Error())
				return
			}
			timer.NotifyWorker(s.Root)
			writeJSON(w, map[string]any{"ok": true, "message": "timer fired immediately"})
			return
		}
	}
	writeErr(w, 404, "timer not found")
}

func (s *Server) timerCreate(w http.ResponseWriter, r *http.Request) {
	var p struct {
		ID           string   `json:"id"`            // unique key (auto-generated if empty)
		Description  string   `json:"description"`   // human-readable description
		ScheduleType string   `json:"schedule_type"` // "once"|"interval"|"cron"
		At           string   `json:"at"`
		TZ           string   `json:"tz"`
		Every        string   `json:"every"`
		Cron         string   `json:"cron"`
		Type         string   `json:"type"`        // "ship" (directive), "command", or "system"
		Text         string   `json:"text"`        // message body or command verb+args
		Cmd          []string `json:"cmd"`         // command line (system only)
		TargetType   string   `json:"target_type"` // "ship"|"fleet"|"fleet-all"|"system"
		TargetValue  string   `json:"target_value"`
		Persistent   *bool    `json:"persistent"`
	}
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
		writeErr(w, 400, "bad json: "+err.Error())
		return
	}
	if p.ScheduleType == "" {
		writeErr(w, 400, "schedule_type required")
		return
	}

	// System timers use cmd[] instead of text.
	isSystem := p.TargetType == "system" || p.Type == "system"
	if isSystem {
		if len(p.Cmd) == 0 {
			writeErr(w, 400, "cmd required for system timers")
			return
		}
		p.Type = "system"
	} else {
		if p.Text == "" {
			writeErr(w, 400, "text required")
			return
		}
		if p.Type == "" {
			p.Type = "ship"
		}
	}

	// Auto-generate ID if not given.
	if p.ID == "" {
		p.ID = timer.GenerateName()
	}

	// Parse target type.
	tt := timer.TargetShip
	switch p.TargetType {
	case "fleet":
		tt = timer.TargetFleet
	case "fleet-all":
		tt = timer.TargetFleetAll
	case "system":
		tt = timer.TargetSystem
	}
	tgtVal := p.TargetValue
	if tt == timer.TargetShip && tgtVal == "" {
		tgtVal = s.bus.ShipID
	}

	// Parse schedule.
	var sched timer.Schedule
	var nextFire int64
	switch timer.ScheduleType(p.ScheduleType) {
	case timer.ScheduleOnce:
		sched = timer.Schedule{Type: timer.ScheduleOnce}
		t, err := timer.ParseAtTime(p.At, p.TZ)
		if err != nil {
			writeErr(w, 400, err.Error())
			return
		}
		nextFire = t.Unix()
	case timer.ScheduleInterval:
		d, err := time.ParseDuration(p.Every)
		if err != nil {
			writeErr(w, 400, "invalid every: "+err.Error())
			return
		}
		sched = timer.Schedule{Type: timer.ScheduleInterval, IntervalSec: int64(d.Seconds())}
		nextFire = time.Now().UTC().Add(d).Unix()
	case timer.ScheduleCron:
		sched = timer.Schedule{Type: timer.ScheduleCron, CronExpr: p.Cron}
		next, err := timer.CronNextFire(p.Cron, "")
		if err != nil {
			writeErr(w, 400, "invalid cron: "+err.Error())
			return
		}
		nextFire = next.Unix()
	default:
		writeErr(w, 400, "unknown schedule_type: "+p.ScheduleType)
		return
	}

	// Persistence: default cron → persistent, others → ephemeral.
	persistent := timer.ScheduleType(p.ScheduleType) == timer.ScheduleCron
	if p.Persistent != nil {
		persistent = *p.Persistent
	}

	rec := &timer.TimerRecord{
		ID:          p.ID,
		Description: p.Description,
		Owner:       s.bus.ShipID,
		Target:      timer.TargetSpec{Type: tt, Value: tgtVal},
		Type:        p.Type,
		Text:        p.Text,
		Cmd:         p.Cmd,
		Schedule:    sched,
		Timezone:    p.TZ,
		Persistent:  persistent,
		Enabled:     true,
		CreatedAt:   time.Now().Unix(),
		NextFire:    nextFire,
	}

	store, err := timer.PickStore(s.Root, persistent)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	id, err := store.Create(rec)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}

	timer.NotifyWorker(s.Root)
	writeJSON(w, map[string]any{"ok": true, "id": id})
}

func (s *Server) timerDelete(w http.ResponseWriter, r *http.Request, id string) {
	for _, td := range timer.TimerDirs(s.Root) {
		store, err := timer.NewStore(td.Dir)
		if err != nil {
			continue
		}
		if _, err := store.Get(id); err == nil {
			if err := store.Delete(id); err != nil {
				writeErr(w, 500, err.Error())
				return
			}
			timer.NotifyWorker(s.Root)
			writeJSON(w, map[string]any{"ok": true})
			return
		}
	}
	writeErr(w, 404, "timer not found")
}

func (s *Server) timerToggle(w http.ResponseWriter, r *http.Request, path string) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "method not allowed")
		return
	}
	disable := strings.HasSuffix(path, "/pause")
	id := strings.TrimSuffix(strings.TrimSuffix(path, "/pause"), "/resume")

	for _, td := range timer.TimerDirs(s.Root) {
		store, err := timer.NewStore(td.Dir)
		if err != nil {
			continue
		}
		rec, err := store.Get(id)
		if err == nil {
			rec.Enabled = !disable
			if err := store.Update(rec); err != nil {
				writeErr(w, 500, err.Error())
				return
			}
			timer.NotifyWorker(s.Root)
			writeJSON(w, map[string]any{"ok": true})
			return
		}
	}
	writeErr(w, 404, "timer not found")
}

// apiWebRestart restarts the web server daemon (stop + start).
func (s *Server) apiWebRestart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "method not allowed")
		return
	}
	if err := webRestart(s.Root); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

// webRestart stops and restarts the web server. The new process takes over
// the port after the current process is killed.
func webRestart(root string) error {
	return Restart(root)
}

// apiShipLaunch POSTs a new ship (the web console's "new ship" action).
// Body: {"name":"", "model":"provider/model", "parent":"", "unrestricted":false, "force_new":false}.
//
//	name         — optional; empty => next free ship name
//	model        — REQUIRED opencode model id (provider derived from it)
//	parent       — optional ship to hang under; empty => flagship (Enterprise),
//	               since a web-GUI launch is treated as an auto-launch under the
//	               flagship. The launch_type is always "auto" for web launches.
//	unrestricted — optional; unrestricted permissions (allow all, bypass ask/deny)
//	force_new    — optional; if true, start a fresh session (do not resume previous
//	               session for this ship name)
//
// Delegates to session.LaunchShip — the same code path as `session ship-run`,
// so the detached termctl terminal, registry, and heartbeat are identical.
func (s *Server) apiShipLaunch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "method not allowed")
		return
	}
	var p struct {
		Name         string `json:"name"`
		Model        string `json:"model"`
		Provider     string `json:"provider"`
		Parent       string `json:"parent"`
		Unrestricted bool   `json:"unrestricted"`
		Template     string `json:"template"`
		ForceNew     bool   `json:"force_new"`
	}
	if strings.Contains(r.Header.Get("Content-Type"), "application/json") {
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			writeErr(w, 400, "bad json")
			return
		}
	} else {
		p.Name = r.FormValue("name")
		p.Model = r.FormValue("model")
		p.Provider = r.FormValue("provider")
		p.Parent = r.FormValue("parent")
		p.Unrestricted = r.FormValue("unrestricted") == "true" || r.FormValue("unrestricted") == "on"
		p.Template = r.FormValue("template")
	}

	// Load template if specified
	var templateModel, templateLaunchType, templateClass string
	if p.Template != "" {
		tplCfg, err := config.LoadShipTemplates(s.Root)
		if err != nil {
			writeErr(w, 500, fmt.Sprintf("load templates: %v", err))
			return
		}
		tpl, err := tplCfg.GetTemplate(p.Template)
		if err != nil {
			writeErr(w, 400, fmt.Sprintf("%v (available: %v)", err, tplCfg.ListTemplateNames()))
			return
		}
		templateModel = tpl.Model
		templateLaunchType = tpl.SessionType
		templateClass = tpl.Name
	}

	// Template values are defaults; explicit flags override them
	model := p.Model
	if model == "" {
		model = templateModel
	}
	launchType := "auto"
	if launchType == "auto" && templateLaunchType != "" {
		launchType = templateLaunchType
	}
	class := ""
	if class == "" && templateClass != "" {
		class = templateClass
	}

	if model == "" {
		writeErr(w, 400, "model is required (or use --template)")
		return
	}
	shipID, err := session.LaunchShip(s.Root, session.LaunchShipOpts{
		Name:         p.Name,
		Model:        model,
		Provider:     p.Provider,
		Parent:       p.Parent,
		LaunchType:   launchType,
		Unrestricted: p.Unrestricted,
		Class:        class,
		ForceNew:     p.ForceNew,
	})
	if err != nil {
		writeErr(w, 409, err.Error())
		return
	}
	writeJSON(w, map[string]any{"ok": true, "ship_id": shipID})
}

// apiTemplatesList returns the list of available ship templates.
func (s *Server) apiTemplatesList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, 405, "method not allowed")
		return
	}
	tplCfg, err := config.LoadShipTemplates(s.Root)
	if err != nil {
		writeErr(w, 500, fmt.Sprintf("load templates: %v", err))
		return
	}
	type TemplateResponse struct {
		Name          string   `json:"name"`
		Description   string   `json:"description"`
		Model         string   `json:"model"`
		SessionType   string   `json:"session_type"`
		NamePrefix    string   `json:"name_prefix"`
		SkillsAlways  []string `json:"skills_always"`
		SkillOptional string   `json:"skill_optional"`
		Timeout       string   `json:"timeout"`
		AutoCleanup   bool     `json:"auto_cleanup"`
	}
	var resp []TemplateResponse
	for _, tpl := range tplCfg.Templates {
		resp = append(resp, TemplateResponse{
			Name:          tpl.Name,
			Description:   tpl.Description,
			Model:         tpl.Model,
			SessionType:   tpl.SessionType,
			NamePrefix:    tpl.NamePrefix,
			SkillsAlways:  tpl.SkillsAlways,
			SkillOptional: tpl.SkillOptional,
			Timeout:       tpl.Timeout,
			AutoCleanup:   tpl.AutoCleanup,
		})
	}
	writeJSON(w, resp)
}

// apiMetaModels handles GET /api/meta-models — list all strategies.
func (s *Server) apiMetaModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, 405, "method not allowed")
		return
	}
	// Proxy to model-proxy
	s.proxyMetaModels(w, r)
}

// apiMetaModelDispatch handles GET /api/meta-models/<strategy> — get strategy details.
func (s *Server) apiMetaModelDispatch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, 405, "method not allowed")
		return
	}
	s.proxyMetaModels(w, r)
}

// apiMetaModelSessions handles GET /api/meta-models/sessions — list all sessions.
func (s *Server) apiMetaModelSessions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, 405, "method not allowed")
		return
	}
	s.proxyMetaModels(w, r)
}

// apiMetaModelSwitch handles POST /api/meta-models/switch — manually switch a session's model.
func (s *Server) apiMetaModelSwitch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "method not allowed")
		return
	}
	s.proxyMetaModels(w, r)
}

// apiMetaModelForce handles POST /api/meta-models/force — force all sessions to use a model.
func (s *Server) apiMetaModelForce(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "method not allowed")
		return
	}
	s.proxyMetaModels(w, r)
}

// proxyMetaModels forwards requests to the model-proxy /v1/meta-models endpoints.
func (s *Server) proxyMetaModels(w http.ResponseWriter, r *http.Request) {
	// Forward to model-proxy at localhost:8443
	target := "http://127.0.0.1:8443/v1" + strings.TrimPrefix(r.URL.Path, "/api")

	// Create new request
	proxyReq, err := http.NewRequest(r.Method, target, r.Body)
	if err != nil {
		writeErr(w, 500, "proxy request: "+err.Error())
		return
	}

	// Copy headers
	for k, v := range r.Header {
		for _, vv := range v {
			proxyReq.Header.Add(k, vv)
		}
	}
	proxyReq.Header.Set("X-Forwarded-For", r.RemoteAddr)

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(proxyReq)
	if err != nil {
		writeErr(w, 502, "model-proxy: "+err.Error())
		return
	}
	defer resp.Body.Close()

	// Copy response
	for k, v := range resp.Header {
		for _, vv := range v {
			w.Header().Add(k, vv)
		}
	}
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body)
}

// apiShipDispatch routes /api/ship/<id>/... to the appropriate handler.
func (s *Server) apiShipDispatch(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/ship/")
	parts := strings.SplitN(rest, "/", 2)
	if len(parts) < 2 {
		writeErr(w, 404, "not found — use /api/ship/<id>/screen or /api/ship/<id>/stop or /api/ship/<id>/dimensions")
		return
	}
	id, action := parts[0], parts[1]
	switch action {
	case "screen":
		s.apiShipScreen(w, r, id)
	case "stop":
		s.apiShipStop(w, r, id)
	case "restart":
		s.apiShipRestart(w, r, id)
	case "dimensions":
		s.apiShipDimensions(w, r)
	case "x11term":
		s.apiShipX11Term(w, r, id)
	default:
		writeErr(w, 404, "unknown action: "+action)
	}
}

// apiShipStop stops a running ship.
func (s *Server) apiShipStop(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost && r.Method != http.MethodDelete {
		writeErr(w, 405, "method not allowed")
		return
	}
	if err := session.StopShip(s.Root, id); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, map[string]any{"ok": true, "ship_id": id})
}

// apiShipRestart restarts a ship by sending a RESTART command via the ship's control socket.
// If model is provided in the JSON body, it restarts with that model; otherwise restarts with the current model.
func (s *Server) apiShipRestart(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "method not allowed")
		return
	}
	var p struct {
		Model string `json:"model"`
	}
	if strings.Contains(r.Header.Get("Content-Type"), "application/json") {
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			writeErr(w, 400, "bad json")
			return
		}
	}
	if err := session.RestartShip(s.Root, id, p.Model); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, map[string]any{"ok": true, "ship_id": id})
}

// apiShips returns all known ships with their status, model, and health info.
func (s *Server) apiShips(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, 405, "method not allowed")
		return
	}
	records := s.bus.AllStatusRecords()
	type shipInfo struct {
		Name          string `json:"name"`
		State         string `json:"state"`
		PID           int    `json:"pid,omitempty"`
		Handle        string `json:"handle,omitempty"`
		Note          string `json:"note,omitempty"`
		Model         string `json:"model,omitempty"`
		Server        string `json:"server,omitempty"`
		Task          string `json:"task,omitempty"`
		Progress      int    `json:"progress,omitempty"`
		Blocker       string `json:"blocker,omitempty"`
		PluginVersion string `json:"plugin_version,omitempty"`
		Runtime        string `json:"runtime,omitempty"`
		Health         string `json:"health,omitempty"`
		RuntimeUpdated string `json:"runtime_updated,omitempty"`
		HealthUpdated  string `json:"health_updated,omitempty"`
		HealthReason   string `json:"health_reason,omitempty"`
		RuntimeSessionID string `json:"runtime_session_id,omitempty"`
		PluginHeartbeatMS int `json:"plugin_heartbeat_ms,omitempty"`
	}
	var ships []shipInfo
	for _, rec := range records {
		info := shipInfo{
			Name:          rec.Agent,
			State:         rec.State,
			PID:           rec.PID,
			Handle:        rec.Handle,
			Note:          rec.Note,
			Model:         rec.Model,
			Server:        rec.Server,
			Task:          rec.Task,
			Progress:      rec.Progress,
			Blocker:       rec.Blocker,
			PluginVersion: rec.PluginVersion,
			Runtime:        rec.Runtime,
			Health:         rec.Health,
			RuntimeUpdated: rec.RuntimeUpdated,
			HealthUpdated:  rec.HealthUpdated,
			HealthReason:   rec.HealthReason,
			RuntimeSessionID: rec.RuntimeSessionID,
			PluginHeartbeatMS: rec.PluginHeartbeatMS,
		}
		ships = append(ships, info)
	}
	writeJSON(w, ships)
}

// apiShipScreen returns the current terminal screen content for a ship.
func (s *Server) apiShipScreen(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodGet {
		writeErr(w, 405, "method not allowed")
		return
	}

	// Resolve the ship's termctl pipe
	pipePath, ok := session.ResolvePipe(s.Root, id)
	if !ok {
		writeErr(w, 404, "no running terminal for "+id)
		return
	}

	// Check if scrollback is requested
	scrollbackStr := r.URL.Query().Get("scrollback")
	if scrollbackStr != "" {
		n := 100
		fmt.Sscanf(scrollbackStr, "%d", &n)
		lines, err := session.ScreenDumpScrollback(pipePath, n)
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		writeJSON(w, map[string]any{"ship_id": id, "lines": lines, "type": "scrollback"})
		return
	}

	// Default: dump visible screen
	lines, err := session.ScreenDump(pipePath)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, map[string]any{"ship_id": id, "lines": lines, "type": "screen"})
}

// apiShipDimensions returns the terminal dimensions for a ship.
func (s *Server) apiShipDimensions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, 405, "method not allowed")
		return
	}

	id := strings.TrimPrefix(r.URL.Path, "/api/ship/")
	id = strings.TrimSuffix(id, "/dimensions")
	if id == "" {
		writeErr(w, 400, "need ship id")
		return
	}

	pipePath, ok := session.ResolvePipe(s.Root, id)
	if !ok {
		writeErr(w, 404, "no running terminal for "+id)
		return
	}

	rows, cols, err := session.ScreenDimensions(pipePath)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, map[string]any{"ship_id": id, "rows": rows, "cols": cols})
}

// apiShipX11Term toggles the ship's termctl terminal visibility on the host X display.
func (s *Server) apiShipX11Term(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "method not allowed")
		return
	}

	pipePath, ok := session.ResolvePipe(s.Root, id)
	if !ok {
		writeErr(w, 404, "no running terminal for "+id)
		return
	}

	// Check current attach status via termctl pipe
	rem, err := termctl.OpenPipe(pipePath)
	if err != nil {
		writeErr(w, 500, "failed to open termctl pipe: "+err.Error())
		return
	}

	// We can't query status over FIFO, so we track state via a simple file
	// or we just try detach first, if it fails we attach
	display := os.Getenv("DISPLAY")
	if display == "" {
		display = ":0"
	}

	// Try to detach first; if it fails (not attached), attach
	if err := rem.Detach(); err != nil {
		// If detach fails, try to attach
		if err := rem.Attach(display); err != nil {
			writeErr(w, 500, "failed to attach: "+err.Error())
			return
		}
		writeJSON(w, map[string]any{"ok": true, "ship_id": id, "action": "attached"})
		return
	}

	writeJSON(w, map[string]any{"ok": true, "ship_id": id, "action": "detached"})
}

// apiStoreFile serves files from the agent file store AND comms attachments.
// GET /api/store/<name>  — serves the file with infered Content-Type.
func (s *Server) apiStoreFile(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/api/store/")
	if name == "" || strings.Contains(name, "/") {
		writeErr(w, 400, "invalid file name")
		return
	}

	// Try filestore first
	store, err := filestore.New(s.Root)
	var path string
	found := false
	if err == nil && store.Exists(name) {
		path = store.Path(name)
		found = true
	}

	// Fallback: check comms attachments directory
	if !found {
		attachPath := filepath.Join(s.Root, ".starfleet-ai", "var", "comms", "attachments", name)
		if _, err := os.Stat(attachPath); err == nil {
			path = attachPath
			found = true
		}
	}

	if !found {
		writeErr(w, 404, "file not found or expired")
		return
	}

	switch r.Method {
	case http.MethodGet:
		mime.AddExtensionType(filepath.Ext(name), "")
		ctype := mime.TypeByExtension(filepath.Ext(name))
		if ctype == "" {
			ctype = "application/octet-stream"
		}
		w.Header().Set("Content-Type", ctype)
		if r.URL.Query().Get("download") == "1" {
			w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
		}
		http.ServeFile(w, r, path)

	case http.MethodPost, http.MethodPut:
		r.ParseMultipartForm(32 << 20) // 32 MB max
		file, _, err := r.FormFile("file")
		if err != nil {
			writeErr(w, 400, "need file field: "+err.Error())
			return
		}
		defer file.Close()
		data, err := io.ReadAll(file)
		if err != nil {
			writeErr(w, 500, "read upload: "+err.Error())
			return
		}
		ttl := time.Hour
		if ttlStr := r.FormValue("ttl"); ttlStr != "" {
			if d, err := time.ParseDuration(ttlStr); err == nil {
				ttl = d
			}
		}
		// Write via temp file for filestore.Put
		tmp := filepath.Join(os.TempDir(), "stf-upload-"+name)
		if err := os.WriteFile(tmp, data, 0644); err != nil {
			writeErr(w, 500, "write temp: "+err.Error())
			return
		}
		defer os.Remove(tmp)
		url, err := store.Put(tmp, ttl)
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		writeJSON(w, map[string]any{"ok": true, "name": name, "url": url})

	default:
		writeErr(w, 405, "method not allowed")
	}
}

// apiFileList returns the contents of a directory within the workspace.
// GET /api/files?path=<relpath>  — relpath defaults to "." (workspace root).
// Returns JSON array of {name, is_dir, size, mod_time}.
func (s *Server) apiFileList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, 405, "method not allowed")
		return
	}
	rel := strings.TrimSpace(r.URL.Query().Get("path"))
	if rel == "" {
		rel = "."
	}
	abs := filepath.Join(s.Root, filepath.Clean(rel))
	// Ensure the resolved path stays inside the workspace root.
	if !strings.HasPrefix(abs, filepath.Clean(s.Root)+string(filepath.Separator)) && abs != filepath.Clean(s.Root) {
		writeErr(w, 403, "path escapes workspace root")
		return
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	type fileEntry struct {
		Name    string `json:"name"`
		IsDir   bool   `json:"is_dir"`
		Size    int64  `json:"size,omitempty"`
		ModTime int64  `json:"mod_time"`
	}
	var files []fileEntry
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			continue
		}
		files = append(files, fileEntry{
			Name:    e.Name(),
			IsDir:   e.IsDir(),
			Size:    info.Size(),
			ModTime: info.ModTime().Unix(),
		})
	}
	if files == nil {
		files = []fileEntry{}
	}
	writeJSON(w, map[string]any{"path": rel, "entries": files})
}

// apiFileRaw serves a single file's content for viewing or downloading.
// GET /api/files/raw?path=<relpath>&download=1
// For text files the content is served inline; for binary files or when
// download=1 is set, Content-Disposition: attachment is used.
func (s *Server) apiFileRaw(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, 405, "method not allowed")
		return
	}
	rel := strings.TrimSpace(r.URL.Query().Get("path"))
	if rel == "" {
		writeErr(w, 400, "path required")
		return
	}
	abs := filepath.Join(s.Root, filepath.Clean(rel))
	if !strings.HasPrefix(abs, filepath.Clean(s.Root)+string(filepath.Separator)) {
		writeErr(w, 403, "path escapes workspace root")
		return
	}
	info, err := os.Stat(abs)
	if err != nil {
		writeErr(w, 404, err.Error())
		return
	}
	if info.IsDir() {
		writeErr(w, 400, "path is a directory — use /api/files to list")
		return
	}
	// Limit to 2 MB for inline viewing.
	const maxSize = 2 * 1024 * 1024
	if info.Size() > maxSize && r.URL.Query().Get("download") != "1" {
		writeErr(w, 413, fmt.Sprintf("file too large (%d bytes) — use ?download=1", info.Size()))
		return
	}
	ext := filepath.Ext(abs)
	mimeType := mime.TypeByExtension(ext)
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	w.Header().Set("Content-Type", mimeType)
	if r.URL.Query().Get("download") == "1" {
		w.Header().Set("Content-Disposition", "attachment; filename="+filepath.Base(abs))
	}
	http.ServeFile(w, r, abs)
}

// apiFileSave saves a file with YAML comment preservation.
// POST /api/files/save with JSON body: {"path": "<relpath>", "content": "<new content>"}
// Uses gopkg.in/yaml.v3 to round-trip YAML files while preserving comments.
func (s *Server) apiFileSave(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "method not allowed")
		return
	}
	var p struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
		writeErr(w, 400, "bad json: "+err.Error())
		return
	}
	p.Path = strings.TrimSpace(p.Path)
	if p.Path == "" {
		writeErr(w, 400, "path required")
		return
	}
	abs := filepath.Join(s.Root, filepath.Clean(p.Path))
	if !strings.HasPrefix(abs, filepath.Clean(s.Root)+string(filepath.Separator)) && abs != filepath.Clean(s.Root) {
		writeErr(w, 403, "path escapes workspace root")
		return
	}
	// Check if file exists
	if _, err := os.Stat(abs); err != nil {
		writeErr(w, 404, "file not found")
		return
	}
	// For YAML files, use round-trip to preserve comments
	ext := strings.ToLower(filepath.Ext(abs))
	if ext == ".yaml" || ext == ".yml" {
		if err := saveYAMLWithComments(abs, p.Content); err != nil {
			writeErr(w, 500, "failed to save YAML: "+err.Error())
			return
		}
	} else {
		// For non-YAML files, just write the content
		if err := os.WriteFile(abs, []byte(p.Content), 0o644); err != nil {
			writeErr(w, 500, "failed to save file: "+err.Error())
			return
		}
	}
	writeJSON(w, map[string]any{"ok": true, "path": p.Path})
}

// saveYAMLWithComments preserves comments when saving YAML files.
// It loads the original YAML with comments, updates the values from newContent,
// and writes back preserving the comment structure.
func saveYAMLWithComments(path, newContent string) error {
	// Read original file to preserve comments
	origData, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	// Parse new content to get the updated values
	var newNode yaml.Node
	if err := yaml.Unmarshal([]byte(newContent), &newNode); err != nil {
		return fmt.Errorf("invalid YAML in new content: %w", err)
	}
	// Parse original with comments
	var origNode yaml.Node
	if err := yaml.Unmarshal(origData, &origNode); err != nil {
		// If original has parse errors, fall back to writing new content directly
		return os.WriteFile(path, []byte(newContent), 0o644)
	}
	// Merge: replace original document content with new content but keep original comments
	// by copying the new content into the original document structure
	mergedNode := mergeYAMLNodes(&origNode, &newNode)
	// Marshal back to YAML
	out, err := yaml.Marshal(mergedNode)
	if err != nil {
		return err
	}
	return os.WriteFile(path, out, 0o644)
}

// mergeYAMLNodes recursively merges newNode into origNode, preserving origNode's comments.
// It replaces the content but keeps comments attached to nodes.
func mergeYAMLNodes(origNode, newNode *yaml.Node) *yaml.Node {
	if origNode == nil {
		return newNode
	}
	if newNode == nil {
		return origNode
	}
	// For document nodes, merge the first (and usually only) content
	if origNode.Kind == yaml.DocumentNode && newNode.Kind == yaml.DocumentNode {
		if len(origNode.Content) > 0 && len(newNode.Content) > 0 {
			merged := mergeYAMLNodes(origNode.Content[0], newNode.Content[0])
			return &yaml.Node{
				Kind:        yaml.DocumentNode,
				Content:     []*yaml.Node{merged},
				HeadComment: origNode.HeadComment,
				LineComment: origNode.LineComment,
				FootComment: origNode.FootComment,
			}
		}
	}
	// For mapping nodes (objects), merge keys
	if origNode.Kind == yaml.MappingNode && newNode.Kind == yaml.MappingNode {
		// Build a map of new values for quick lookup
		newMap := make(map[string]*yaml.Node)
		for i := 0; i < len(newNode.Content); i += 2 {
			if i+1 < len(newNode.Content) {
				key := newNode.Content[i].Value
				newMap[key] = newNode.Content[i+1]
			}
		}
		// Build merged content preserving original order and comments
		var mergedContent []*yaml.Node
		for i := 0; i < len(origNode.Content); i += 2 {
			if i+1 >= len(origNode.Content) {
				continue
			}
			keyNode := origNode.Content[i]
			valNode := origNode.Content[i+1]
			key := keyNode.Value
			if newVal, ok := newMap[key]; ok {
				// Key exists in new - merge recursively
				mergedVal := mergeYAMLNodes(valNode, newVal)
				mergedContent = append(mergedContent, keyNode, mergedVal)
				delete(newMap, key)
			} else {
				// Key only in original - keep it
				mergedContent = append(mergedContent, keyNode, valNode)
			}
		}
		// Add new keys that weren't in original
		for _, newVal := range newMap {
			// Need to find the key node for this value
			for i := 0; i < len(newNode.Content); i += 2 {
				if i+1 < len(newNode.Content) && newNode.Content[i+1] == newVal {
					mergedContent = append(mergedContent, newNode.Content[i], newVal)
					break
				}
			}
		}
		return &yaml.Node{
			Kind:        yaml.MappingNode,
			Content:     mergedContent,
			HeadComment: origNode.HeadComment,
			LineComment: origNode.LineComment,
			FootComment: origNode.FootComment,
		}
	}
	// For sequence nodes (arrays), replace entirely (complex to merge)
	if origNode.Kind == yaml.SequenceNode && newNode.Kind == yaml.SequenceNode {
		// Keep original's comments, use new content
		newContent := make([]*yaml.Node, len(newNode.Content))
		copy(newContent, newNode.Content)
		return &yaml.Node{
			Kind:        yaml.SequenceNode,
			Content:     newContent,
			HeadComment: origNode.HeadComment,
			LineComment: origNode.LineComment,
			FootComment: origNode.FootComment,
		}
	}
	// For scalar nodes and others, use new node but preserve original comments
	return &yaml.Node{
		Kind:        newNode.Kind,
		Value:       newNode.Value,
		Tag:         newNode.Tag,
		HeadComment: origNode.HeadComment,
		LineComment: origNode.LineComment,
		FootComment: origNode.FootComment,
	}
}

// apiModels returns the unified model catalog from the model proxy.
// The proxy's /v1/models endpoint serves the consolidated list of all
// upstream models (proxied + direct) enriched with label/context/caps.
func (s *Server) apiModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, 405, "method not allowed")
		return
	}
	// Check for free_only query parameter (filter zen-proxy to free models only)
	freeOnly := r.URL.Query().Get("free_only") == "true"
	providerID := r.URL.Query().Get("provider")

	// Load one provider catalog snapshot for both the advertised model list
	// and the served-model filter below. This avoids duplicate upstream lookups
	// and keeps the dropdown's availability decision internally consistent.
	mpCfg, err := modelproxy.Load(s.Root)
	if err != nil || len(mpCfg.Providers) == 0 {
		writeErr(w, 503, "no model proxy configuration or failed to load models")
		return
	}
	catalog := mpCfg.LoadProviderCatalog()
	infos := mpCfg.ModelInfosFromCatalog(catalog)
	if infos == nil {
		writeErr(w, 503, "no model proxy configuration or failed to load models")
		return
	}

	// Filter by provider if requested
	if providerID != "" {
		filtered := infos[:0]
		for _, m := range infos {
			if m.OwnedBy == providerID {
				filtered = append(filtered, m)
			}
		}
		infos = filtered
	}

	// Apply free_only filter for zen-proxy models if requested
	if freeOnly {
		filtered := infos[:0]
		for _, m := range infos {
			if m.OwnedBy == "zen-proxy" {
				if strings.HasSuffix(m.ID, "-free") {
					filtered = append(filtered, m)
				}
			} else {
				filtered = append(filtered, m)
			}
		}
		infos = filtered
	}

	// Convert proxy ModelInfo format to frontend modelEntry format
	var models []modelEntry
	for _, info := range infos {
		entry := modelEntry{
			ID:       info.ID,
			Provider: info.OwnedBy,
			Label:    info.Label,
			Context:  info.Context,
		}
		if entry.Context == 0 {
			entry.Context = info.ContextWindow
		}
		models = append(models, entry)
	}

	// Enrich with health state from persisted check.
	healthState := modelproxy.LoadHealthState(s.Root)
	for i := range models {
		if mh, ok := healthState.Get(models[i].ID); ok {
			models[i].Health = &mh
		}
	}
	writeJSON(w, filterAvailableModelsWithCatalog(mpCfg, catalog, models))
}

// apiModelCheck runs a model health check and persists the state.
// POST /api/models/check?probe=1 triggers a listing+probe check.
// Returns the check report as JSON.
func (s *Server) apiModelCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "method not allowed")
		return
	}
	probe := r.URL.Query().Get("probe") == "1"
	report, err := modelproxy.RunCheck(s.Root, probe)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	state := modelproxy.LoadHealthState(s.Root)
	state.Merge(report)
	if err := modelproxy.WriteHealthState(s.Root, state); err != nil {
		writeErr(w, 500, "persist state: "+err.Error())
		return
	}
	writeJSON(w, report)
}

// modelEntry mirrors the JSON shape apiModels returns to the frontend.
type modelEntry struct {
	ID       string                  `json:"id"`
	Provider string                  `json:"provider"`
	Label    string                  `json:"label"`
	Context  int                     `json:"context"`
	Health   *modelproxy.ModelHealth `json:"health,omitempty"`
}

// filterAvailableModels drops models whose provider is proxied through the
// model-proxy but which the provider currently does NOT serve (e.g. filtered
// out of the free tier by the model filter). Selecting such a model would make
// opencode silently fall back to the last-used/default model instead of the
// chosen one, so the web model dropdown must not offer it. Models from
// providers that are not in the model-proxy config are kept as-is, and if a
// proxied provider cannot be queried the affected models are kept too (an
// empty dropdown would be worse than showing all).
func filterAvailableModels(root string, models []modelEntry) []modelEntry {
	mpCfg, err := modelproxy.Load(root)
	if err != nil || len(mpCfg.Providers) == 0 {
		return models
	}
	return filterAvailableModelsWithCatalog(mpCfg, mpCfg.LoadProviderCatalog(), models)
}

// filterAvailableModelsWithCatalog applies provider availability using an
// already-loaded catalog snapshot. Discovery failures are unknown, not proof
// that a model is unserved, so keep that provider's models in the dropdown.
func filterAvailableModelsWithCatalog(mpCfg *modelproxy.Config, catalog *modelproxy.ProviderCatalog, models []modelEntry) []modelEntry {
	if mpCfg == nil || len(mpCfg.Providers) == 0 || catalog == nil {
		return models
	}
	proxied := make(map[string]bool, len(mpCfg.Providers))
	failed := make(map[string]bool)
	available := make(map[string]modelSet, len(mpCfg.Providers))
	for _, prov := range mpCfg.Providers {
		proxied[prov.ID] = true
		if mpCfg.ProviderErrorFromCatalog(catalog, prov.ID) != nil {
			failed[prov.ID] = true
			continue
		}
		available[prov.ID] = make(modelSet)
	}
	for _, info := range mpCfg.ModelInfosFromCatalog(catalog) {
		if set, ok := available[info.OwnedBy]; ok && info.ID != "" {
			set[info.ID] = true
		}
	}

	filtered := make([]modelEntry, 0, len(models))
	for _, m := range models {
		if !proxied[m.Provider] || failed[m.Provider] {
			filtered = append(filtered, m)
			continue
		}
		set, ok := available[m.Provider]
		if !ok {
			// No reliable provider catalog is available — keep the model rather
			// than risk an empty dropdown.
			filtered = append(filtered, m)
			continue
		}
		bare := bareModelID(m.Provider, m.ID)
		if set.has(bare) {
			filtered = append(filtered, m)
			continue
		}
		// A successful catalog omitted the model, so it is not served.
	}
	return filtered
}

// modelSet is a small set of model IDs for availability lookup.
type modelSet map[string]bool

func (s modelSet) has(id string) bool { return s[id] }

// bareModelID strips the leading "<provider>/" prefix from a proxied model id
// (e.g. "nim-proxy/nvidia/nemotron-3-ultra-550b-a55b" -> "nvidia/nemotron-3-
// ultra-550b-a55b"), which is the form the proxy reports in /v1/models. If the
// id does not start with the provider prefix it is returned unchanged.
func bareModelID(provider, id string) string {
	prefix := provider + "/"
	if strings.HasPrefix(id, prefix) {
		return id[len(prefix):]
	}
	return id
}

// apiTimerWorker handles worker start/stop/status.
func (s *Server) apiTimerWorker(w http.ResponseWriter, r *http.Request) {
	running, pid := timer.WorkerStatus(s.Root)

	if r.Method == http.MethodGet {
		writeJSON(w, map[string]any{"running": running, "pid": pid})
		return
	}

	if r.Method == http.MethodPost {
		var p struct {
			Action string `json:"action"` // "start"|"stop"|"restart"
		}
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			writeErr(w, 400, "bad json")
			return
		}
		switch p.Action {
		case "start":
			if running {
				writeJSON(w, map[string]any{"ok": true, "already_running": true, "pid": pid})
				return
			}
			if err := timer.StartWorker(s.Root); err != nil {
				writeErr(w, 500, err.Error())
				return
			}
			writeJSON(w, map[string]any{"ok": true})
		case "stop":
			if !running {
				writeJSON(w, map[string]any{"ok": true, "not_running": true})
				return
			}
			if err := timer.StopWorker(s.Root); err != nil {
				writeErr(w, 500, err.Error())
				return
			}
			writeJSON(w, map[string]any{"ok": true})
		case "restart":
			if err := timer.RestartWorker(s.Root); err != nil {
				writeErr(w, 500, err.Error())
				return
			}
			writeJSON(w, map[string]any{"ok": true})
		default:
			writeErr(w, 400, "action must be start, stop, or restart")
		}
		return
	}
	writeErr(w, 405, "method not allowed")
}

// apiReports handles GET /api/reports (list, with optional ?ship= and ?tag=)
// and POST /api/reports (submit).
func (s *Server) apiReports(w http.ResponseWriter, r *http.Request) {
	store, err := reports.NewStore(s.Root)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}

	switch r.Method {
	case http.MethodGet:
		filterShip := r.URL.Query().Get("ship")
		filterTag := r.URL.Query().Get("tag")
		all, err := store.ListJSON()
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		var out []reports.ReportJSON
		for _, rec := range all {
			if filterShip != "" && rec.From != filterShip {
				continue
			}
			if filterTag != "" {
				hasTag := false
				for _, t := range rec.Tags {
					if t == filterTag {
						hasTag = true
						break
					}
				}
				if !hasTag {
					continue
				}
			}
			out = append(out, rec)
		}
		if out == nil {
			out = []reports.ReportJSON{}
		}
		writeJSON(w, out)

	case http.MethodPost:
		var p struct {
			Subject     string   `json:"subject"`
			Subtitle    string   `json:"subtitle"`
			Body        string   `json:"body"`
			Tags        []string `json:"tags"`
			TaskRef     string   `json:"task_ref"`
			Attachments []string `json:"attachments"`
		}
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			writeErr(w, 400, "bad json: "+err.Error())
			return
		}
		if p.Subject == "" {
			writeErr(w, 400, "subject required")
			return
		}
		// Prepend subtitle to body if present
		if p.Subtitle != "" {
			p.Body = p.Subtitle + "\n\n" + p.Body
		}
		now := time.Now()
		messageID := fmt.Sprintf("%d", now.UnixNano())
		rec := &reports.ReportRecord{
			MessageID:   messageID,
			Date:        now.Format(time.RFC3339),
			From:        s.bus.ShipID,
			Subject:     p.Subject,
			To:          "",
			Tags:        p.Tags,
			TaskRef:     p.TaskRef,
			Attachments: p.Attachments,
			Body:        p.Body,
			Created:     now.Unix(),
		}
		id, err := store.Create(rec)
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		writeJSON(w, map[string]any{"ok": true, "id": id})

	default:
		writeErr(w, 405, "method not allowed")
	}
}

// apiReportDispatch handles GET /api/reports/<id> (show) and DELETE /api/reports/<id>.
func (s *Server) apiReportDispatch(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/reports/")
	if id == "" {
		writeErr(w, 400, "need report id")
		return
	}
	store, err := reports.NewStore(s.Root)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	switch r.Method {
	case http.MethodGet:
		rec, err := store.Get(id)
		if err != nil {
			writeErr(w, 404, "report not found")
			return
		}
		writeJSON(w, rec)
	case http.MethodDelete:
		if err := store.Delete(id); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		writeJSON(w, map[string]any{"ok": true})
	default:
		writeErr(w, 405, "method not allowed")
	}
}

// apiSessions handles GET /api/sessions — list opencode sessions, most
// recently updated first. Optional filters: ?title=<ship name> and
// ?agent=<mode> (build / plan / explore / general), plus ?limit=.
func (s *Server) apiSessions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, 405, "method not allowed")
		return
	}
	q := r.URL.Query()
	limit := 0
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			writeErr(w, 400, "limit must be a number")
			return
		}
		limit = n
	}
	sessions, err := ocsessions.List(ocsessions.ListOpts{
		Title: q.Get("title"),
		Mode:  q.Get("agent"),
		Limit: limit,
	})
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	s.markRunning(sessions)
	writeJSON(w, map[string]any{"sessions": sessions})
}

// apiSessionDispatch handles GET /api/sessions/<id> — the session's meta plus
// a chronological transcript window (?limit=, ?offset=).
// Also handles DELETE /api/sessions/<id> to delete a session via opencode session delete.
func (s *Server) apiSessionDispatch(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/sessions/")
	if id == "" {
		writeErr(w, 400, "need session id")
		return
	}

	switch r.Method {
	case http.MethodGet:
		q := r.URL.Query()
		limit, offset := 0, 0
		if v := q.Get("limit"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil {
				writeErr(w, 400, "limit must be a number")
				return
			}
			limit = n
		}
		if v := q.Get("offset"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil {
				writeErr(w, 400, "offset must be a number")
				return
			}
			offset = n
		}
		tr, err := ocsessions.SessionTranscript(id, limit, offset)
		if err != nil {
			code := 500
			if strings.Contains(err.Error(), "not found") || strings.Contains(err.Error(), "invalid") {
				code = 404
			}
			writeErr(w, code, err.Error())
			return
		}
		tr.Session.Running = s.liveShip(tr.Session.Title)
		writeJSON(w, tr)

	case http.MethodDelete:
		// Check if session exists
		tr, err := ocsessions.SessionTranscript(id, 1, 0)
		if err != nil {
			code := 500
			if strings.Contains(err.Error(), "not found") || strings.Contains(err.Error(), "invalid") {
				code = 404
			}
			writeErr(w, code, err.Error())
			return
		}

		// Check if session is running (PID liveness check)
		// Check if session is associated with a live ship process
		sess := tr.Session
		if sess.Running {
			writeErr(w, 409, fmt.Sprintf("session %s is running (pid check passed), cannot delete", id))
			return
		}

		// Call opencode session delete
		cmd := exec.Command("opencode", "session", "delete", id)
		cmd.Stderr = os.Stderr
		output, err := cmd.Output()
		if err != nil {
			// Check if session not found
			if strings.Contains(err.Error(), "not found") || strings.Contains(string(output), "not found") {
				writeErr(w, 404, "session not found")
			} else {
				writeErr(w, 500, fmt.Sprintf("failed to delete session: %v, output: %s", err, string(output)))
			}
			return
		}

		writeJSON(w, map[string]any{"ok": true, "deleted": id})

	default:
		writeErr(w, 405, "method not allowed")
	}
}

// apiOCLog handles GET /api/oclog?n= — the last n lines (default 200) of the
// opencode client log.
func (s *Server) apiOCLog(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, 405, "method not allowed")
		return
	}
	n := 0
	if v := r.URL.Query().Get("n"); v != "" {
		parsed, err := strconv.Atoi(v)
		if err != nil {
			writeErr(w, 400, "n must be a number")
			return
		}
		n = parsed
	}
	if n < 0 || n > 5000 {
		writeErr(w, 400, "n must be between 0 and 5000")
		return
	}
	lines, err := ocsessions.TailLog(n)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, map[string]any{"lines": lines})
}

// liveShip reports whether a live (non-stale) board entry uses the given
// agent name — used to flag opencode sessions whose ship is currently up.
func (s *Server) liveShip(agent string) bool {
	if agent == "" {
		return false
	}
	for _, e := range s.bus.BoardEntries() {
		if !e.Stale && e.Agent == agent {
			return true
		}
	}
	return false
}

// markRunning flags each session whose title matches a live board entry.
func (s *Server) markRunning(list []ocsessions.Session) {
	for i := range list {
		list[i].Running = s.liveShip(list[i].Title)
	}
}

// serveIndex serves the embedded single-page frontend.
func (s *Server) serveIndex(w http.ResponseWriter, r *http.Request) {
	data, err := indexFS.ReadFile("index.html")
	if err != nil {
		writeErr(w, 500, "index.html missing: "+err.Error())
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = io.Copy(w, strings.NewReader(string(data)))
}

// usage is the `web` subcommand help text.
const usage = `web [start|stop|autostart|restart] [options]

  Minimalist mobile-first fleet web console. Reuses the same in-process
  comms / dashboard / task code as the CLI subcommands, so the web UI
  and 'starfleetctl <cmd>' stay in lockstep. Defaults to listening on
  0.0.0.0:8080 (all interfaces, so it is reachable from other devices —
  e.g. a phone on the LAN).

  Subcommands:
    (none)           Show this help
    start            Start the web server in the foreground
    stop             Stop the web server daemon
    autostart        Start as daemon if not already running (cron-friendly)
    restart          Stop if running, then start as daemon

  Options (for start):
    --addr HOST:PORT Listen address (default: 0.0.0.0:8080)
    --no-browser     Accepted for CLI parity (no effect)

  Examples:
    starfleetctl web start              # foreground, http://:8080
    starfleetctl web start --addr :9090
    starfleetctl web autostart          # daemon, skip if running
    starfleetctl web stop               # kill daemon
    starfleetctl web restart            # stop + autostart
`

// Run dispatches a `web` invocation given the resolved workspace root.
// Returns the process exit code.
func Run(root string, args []string) int {
	// No args → show help
	if len(args) == 0 {
		fmt.Print(usage)
		return 0
	}

	// Subcommand dispatch
	switch args[0] {
	case "-h", "--help", "help":
		fmt.Print(usage)
		return 0

	case "start":
		return runStart(root, args[1:])

	case "stop":
		if err := Stop(root); err != nil {
			fmt.Fprintln(os.Stderr, "web stop:", err)
			return 1
		}
		fmt.Println("web server stopped")
		return 0

	case "autostart":
		ok, err := Autostart(root)
		if err != nil {
			fmt.Fprintln(os.Stderr, "web autostart:", err)
			return 1
		}
		if ok {
			fmt.Println("web server running")
		} else {
			fmt.Println("web server start failed")
		}
		return 0

	case "restart":
		if err := Restart(root); err != nil {
			fmt.Fprintln(os.Stderr, "web restart:", err)
			return 1
		}
		fmt.Println("web server restarted")
		return 0

	default:
		fmt.Fprintf(os.Stderr, "web: unknown subcommand: %s\n\n%s", args[0], usage)
		return 2
	}
}

// runStart handles `web start [--addr …] [--no-browser]`.
func runStart(root string, args []string) int {
	stage := time.Now()
	log.Printf("web startup: loading listener config")
	cfg, err := config.Load(root)
	log.Printf("web startup: listener config load took %s", time.Since(stage))
	if err != nil {
		fmt.Fprintln(os.Stderr, "web start:", err)
		return 1
	}
	addr := cfg.Web.ListenAddr

	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--addr":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "web start: --addr needs a value")
				return 2
			}
			i++
			addr = args[i]
		case "--no-browser":
			// accepted for CLI parity; the server has no browser control
		default:
			fmt.Fprintf(os.Stderr, "web start: unknown option: %s\n\n%s", args[i], usage)
			return 2
		}
	}

	s, err := New(root, addr)
	if err != nil {
		fmt.Fprintln(os.Stderr, "web start:", err)
		return 1
	}
	if err := s.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "web start:", err)
		return 1
	}
	return 0
}
