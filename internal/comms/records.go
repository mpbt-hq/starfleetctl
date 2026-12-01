// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package comms

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// parseIDNum extracts the numeric part from a message ID like "m12345".
// Returns 0 for non-parseable IDs so they sort to the front (oldest).
func parseIDNum(id string) uint64 {
	n, err := strconv.ParseUint(strings.TrimPrefix(id, "m"), 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// StatusRecord is the unified per-ship status file (status/<agent>.json).
// It carries both the legacy heartbeat fields (Epoch, ISO, Agent, Project,
// State, PID, Handle, Note) and the plugin-liveness / task-status fields
// that were previously in a separate health/<ship>.json.
type StatusRecord struct {
	// Legacy heartbeat fields (always present when written by Go code).
	Epoch   int64  `json:"epoch"`
	ISO     string `json:"iso"`
	Agent   string `json:"agent"`
	Project string `json:"project"`
	State   string `json:"state"`
	PID     int    `json:"pid"`
	Handle  string `json:"handle"`
	Note    string `json:"note"`

	// Plugin-liveness fields (written by the opencode plugin).
	PluginLastRun   string `json:"plugin_last_run,omitempty"`
	ModelLastAction string `json:"model_last_action,omitempty"`
	Model           string `json:"model,omitempty"`
	Server          string `json:"server,omitempty"`
	ErrorTag        string `json:"error_tag,omitempty"`
	PluginVersion      string `json:"plugin_version,omitempty"`
	PluginHeartbeatMS  int    `json:"plugin_heartbeat_ms,omitempty"`
	// PluginStart* is a process-correlated startup receipt. Unlike RuntimeEventID,
	// it survives later runtime transitions so a supervisor can prove that the
	// current OpenCode PID loaded the plugin.
	PluginStartEventID string `json:"plugin_start_event_id,omitempty"`
	PluginStartPID     int    `json:"plugin_start_pid,omitempty"`
	PluginStartAt      string `json:"plugin_start_at,omitempty"`

	// Runtime/model health are independent of manual task state.
	Runtime           string `json:"runtime,omitempty"`
	Health            string `json:"health,omitempty"`
	RuntimeUpdated    string `json:"runtime_updated,omitempty"`
	HealthUpdated     string `json:"health_updated,omitempty"`
	RuntimeEventID    string `json:"runtime_event_id,omitempty"`
	HealthEventID     string `json:"health_event_id,omitempty"`
	RuntimeSessionID  string `json:"runtime_session_id,omitempty"`
	HealthReason      string `json:"health_reason,omitempty"`

	// Toast fields (from plugin commands, shown in web UI).
	ToastVariant string `json:"toast_variant,omitempty"`
	ToastTitle   string `json:"toast_title,omitempty"`
	ToastMessage string `json:"toast_message,omitempty"`

	// Task-status fields (written by Go CLI / status report).
	Task       string `json:"task,omitempty"`
	Progress   int    `json:"progress,omitempty"`
	Blocker    string `json:"blocker,omitempty"`
	ETA        string `json:"eta,omitempty"`
	Branch     string `json:"branch,omitempty"`
	LaunchType string `json:"launch_type,omitempty"`
	Parent     string `json:"parent,omitempty"`
	Provider   string `json:"provider,omitempty"`
	Class      string `json:"class,omitempty"`
	Updated    string `json:"updated,omitempty"`
	// Unattached indicates a working/building status without a task reference.
	// Set when a ship reports working/building but provides neither --task nor --note.
	Unattached bool `json:"unattached,omitempty"`
}

// StatusPatch carries the fields a `status report` invocation wants to
// set. Progress < 0 means "not specified" so a caller can distinguish "leave
// unchanged" from "set to 0".
type StatusPatch struct {
	// PID explicitly identifies the long-lived process represented by a
	// launch status. Zero keeps the normal status-writer fallback behavior.
	PID          int
	Task         string
	TaskSet      bool // explicitly set Task even to "" (clear) — status report leaves it unset
	Progress     int
	Blocker      string
	ETA          string
	Branch       string
	Note         string
	LaunchType   string
	Parent       string
	Provider     string
	Class        string
	Model        string
	ToastVariant string
	ToastTitle   string
	ToastMessage string
	Unattached   bool
}

// msgRecord mirrors one msgs/<id>.json line (new format) or legacy .tsv line.
// Message type: "ship" (fleet ship), "user" (web frontend/user), "control" (automation/CLI).
type msgRecord struct {
	ID      string `json:"id"`
	Epoch   int64  `json:"epoch"`
	ISO     string `json:"iso"`
	From    string `json:"from"`
	Target  string `json:"target"`
	Text    string `json:"text"`
	ReplyTo string `json:"reply_to,omitempty"`
	Type    string `json:"type,omitempty"`   // "ship", "user", "control"
	Attach  string `json:"attach,omitempty"` // attachment filename if present
	// ExternalHosting fields are populated only for messages delivered
	// via PostExternal (wormhole / external source). They enable crash-idempotent
	// re-delivery and survive ACK/Purge/Purge-old as durable tombstones.
	ExternalSource string `json:"external_source,omitempty"`
	ExternalID     string `json:"external_id,omitempty"`
	ExternalHash   string `json:"external_sha256,omitempty"`
}

func readFirstLine(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	line := string(data)
	if i := strings.IndexByte(line, '\n'); i >= 0 {
		line = line[:i]
	}
	return line, nil
}

// parseStatusFile reads a unified status/<agent>.json and returns it.
func parseStatusFile(path string) (StatusRecord, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return StatusRecord{}, false
	}
	var rec StatusRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return StatusRecord{}, false
	}
	return rec, true
}

func parseMsgFile(id, path string) (msgRecord, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return msgRecord{}, false
	}

	var msg msgRecord
	if err := json.Unmarshal(data, &msg); err == nil && msg.ID != "" {
		return msg, true
	}

	return msgRecord{}, false
}

// globSortedFiles lists <dir>/<prefix>*.ext basenames (without extension),
// sorted lexicographically.
func globSortedFiles(dir, prefix, ext string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		n := e.Name()
		if !strings.HasSuffix(n, ext) {
			continue
		}
		if prefix != "" && !strings.HasPrefix(n, prefix) {
			continue
		}
		names = append(names, strings.TrimSuffix(n, ext))
	}
	sort.Strings(names)
	return names
}

func (b *Bus) AllStatusRecords() []StatusRecord {
	var out []StatusRecord
	for _, agent := range globSortedFiles(b.StatusDir, "", ".json") {
		path := filepath.Join(b.StatusDir, agent+".json")
		if r, ok := parseStatusFile(path); ok {
			// If Agent field is empty, use the filename (without .json)
			if r.Agent == "" {
				r.Agent = agent
			}
			out = append(out, r)
		}
	}
	return out
}

// ActiveStatusRecords returns the status records of ships that are demonstrably
// still alive. It reuses the lifecycle information the health watchdog works
// with: a record belongs to a ship that has ended when the ship announced an
// intentional shutdown (state "offline") or when the recorded PID is no longer
// alive — such ships crash or get stopped and leave their status file behind.
//
// Every current status writer records a PID (the opencode plugin passes its own
// long-lived process PID, the CLI writers their own), so a record qualifies as
// active only when it carries a valid, still-alive PID. A record without a
// valid PID — possible only for files not written by the current code — cannot
// prove liveness and is deliberately treated as not active rather than being
// silently counted as alive.
//
// Unlike AllStatusRecords this never reports a ship that has ended, so stale
// status files cannot keep a ship alive indefinitely.
func (b *Bus) ActiveStatusRecords() []StatusRecord {
	var out []StatusRecord
	for _, r := range b.AllStatusRecords() {
		if !statusRecordAlive(r) {
			continue
		}
		out = append(out, r)
	}
	return out
}

// statusRecordAlive reports whether the ship behind rec is demonstrably still
// running: not intentionally offline and carrying a valid, still-alive PID.
func statusRecordAlive(rec StatusRecord) bool {
	if rec.State == "offline" {
		return false
	}
	if rec.PID <= 0 {
		return false
	}
	return pidAliveCheck(rec.PID)
}

// statusPIDForWrite returns the PID a status write by the current process must
// record. The PID field describes the long-lived ship process, so a still-alive
// recorded PID is always preserved: a short-lived helper process (comms
// status/ack invoked through the ship's shell, the opencode plugin's dispatch
// subprocess) must never replace it with its own PID, which would make the ship
// look dead as soon as the helper exits. Only when no live PID is recorded does
// the writer install its own PID as the best available hint — it keeps proving
// liveness while the writer is long-lived (ship supervisor, web daemon) and
// stops proving it as soon as a short-lived writer exits.
func statusPIDForWrite(prevPID int) int {
	if prevPID > 0 && pidAliveCheck(prevPID) {
		return prevPID
	}
	return os.Getpid()
}

func (b *Bus) allMsgRecords() []msgRecord {
	var out []msgRecord

	// Scan legacy flat structure (for migration compat)
	for _, id := range globSortedFiles(b.MsgDir, "m", ".json") {
		if r, ok := parseMsgFile(id, filepath.Join(b.MsgDir, id+".json")); ok {
			out = append(out, r)
		}
	}
	for _, id := range globSortedFiles(b.MsgDir, "m", ".tsv") {
		jsonPath := filepath.Join(b.MsgDir, id+".json")
		if _, err := os.Stat(jsonPath); err == nil {
			continue
		}
		if r, ok := parseMsgFile(id, filepath.Join(b.MsgDir, id+".tsv")); ok {
			out = append(out, r)
		}
	}

	// Scan new per-target directory structure: <target>/unseen/ and <target>/seen/
	entries, err := os.ReadDir(b.MsgDir)
	if err == nil {
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			target := e.Name()
			// Skip hidden dirs
			if strings.HasPrefix(target, ".") {
				continue
			}
			// Scan unseen
			unseenDir := filepath.Join(b.MsgDir, target, "unseen")
			for _, id := range globSortedFiles(unseenDir, "m", ".json") {
				if r, ok := parseMsgFile(id, filepath.Join(unseenDir, id+".json")); ok {
					out = append(out, r)
				}
			}
			// Scan seen
			seenDir := filepath.Join(b.MsgDir, target, "seen")
			for _, id := range globSortedFiles(seenDir, "m", ".json") {
				if r, ok := parseMsgFile(id, filepath.Join(seenDir, id+".json")); ok {
					out = append(out, r)
				}
			}
		}
	}

	// Sort newest-first by numeric message id (lexicographic sort breaks when
	// the counter rolls past m99999 since "m99999" > "m100000" lexicographically).
	sort.Slice(out, func(i, j int) bool { return parseIDNum(out[i].ID) > parseIDNum(out[j].ID) })
	return out
}

// RecentMsgRecords returns up to max of the newest message records (largest
// ids) without parsing the whole store. Message ids are globbed (readdir only,
// no file parsing) across every target directory, the newest max files are
// selected, and only those get parsed. The store can hold tens of thousands
// of records, so the full allMsgRecords() scan is far too slow for a
// polling web view.
func (b *Bus) RecentMsgRecords(max int) []msgRecord {
	if max <= 0 {
		return nil
	}
	files := b.conversationFiles()
	if len(files) > max {
		files = files[:max]
	}
	var out []msgRecord
	for _, f := range files {
		if r, ok := parseMsgFile(f.id, f.path); ok {
			out = append(out, r)
		}
	}
	return out
}

// msgFile identifies one message file on disk (id + path) plus its
// modification time, used for recency ordering.
type msgFile struct {
	id   string
	path string
	mod  int64
}

// conversationFiles returns all message files (id+path) across every target
// dir plus legacy flat files, newest FIRST BY MODIFICATION TIME (== post time;
// the seen/ack path renames the file, which preserves mtime). Shared by the
// per-ship conversation scans.
//
// Deliberately NOT ordered by numeric id: the id counter lives in the
// ephemeral MsgDir/.seq, which can be lost/reset (e.g. a restore that drops
// the dotfile). After such a reset new ids are LOWER than older ones, so
// ordering by id would present stale messages as "newest" and hide fresh
// ones. mtime is robust against that.
func (b *Bus) conversationFiles() []msgFile {
	var files []msgFile
	addDir := func(dir string) {
		for _, id := range globSortedFiles(dir, "m", ".json") {
			p := filepath.Join(dir, id+".json")
			var mod int64
			if fi, err := os.Stat(p); err == nil {
				mod = fi.ModTime().UnixNano()
			}
			files = append(files, msgFile{id: id, path: p, mod: mod})
		}
	}
	addDir(b.MsgDir)
	entries, err := os.ReadDir(b.MsgDir)
	if err == nil {
		for _, e := range entries {
			if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
				continue
			}
			target := e.Name()
			addDir(filepath.Join(b.MsgDir, target, "unseen"))
			addDir(filepath.Join(b.MsgDir, target, "seen"))
		}
	}
	sort.Slice(files, func(i, j int) bool {
		if files[i].mod != files[j].mod {
			return files[i].mod > files[j].mod
		}
		// Identical mtime (e.g. a fanned-out broadcast): tie-break by id so
		// the order stays deterministic.
		return parseIDNum(files[i].id) > parseIDNum(files[j].id)
	})
	return files
}

// ConversationRecentRecords returns up to max of the newest messages that
// involve ship (From==ship or Target==ship), parsing files newest-first and
// stopping early — the store can hold tens of thousands of records, so a
// full scan is far too slow for a polling web view.
func (b *Bus) ConversationRecentRecords(ship string, max int) []msgRecord {
	if max <= 0 {
		return nil
	}
	var out []msgRecord
	for _, f := range b.conversationFiles() {
		if len(out) >= max {
			break
		}
		r, ok := parseMsgFile(f.id, f.path)
		if !ok {
			continue
		}
		if r.From != ship && r.Target != ship {
			continue
		}
		out = append(out, r)
	}
	return out
}

func (b *Bus) inboxCount(agent string) int {
	cnt := 0
	for _, m := range b.allMsgRecords() {
		if m.Target != agent {
			continue
		}
		// Count only unseen messages (not in seen/)
		if b.acked(m.ID, agent) {
			continue
		}
		cnt++
	}
	return cnt
}

// InboxCounts returns the number of unseen (not-yet-acked) messages per
// recipient ship, computed in a single directory pass. This is equivalent to
// calling inboxCount(agent) for every agent, but avoids re-scanning (and
// re-parsing) the whole message store once per ship — with many ships that
// made the board endpoint O(ships × msgs) instead of O(msgs).
func (b *Bus) InboxCounts() map[string]int {
	counts := make(map[string]int)
	entries, err := os.ReadDir(b.MsgDir)
	if err != nil {
		return counts
	}
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		agent := e.Name()
		unseenDir := filepath.Join(b.MsgDir, agent, "unseen")
		unseen, err := os.ReadDir(unseenDir)
		if err != nil {
			continue
		}
		n := 0
		for _, f := range unseen {
			if !f.IsDir() {
				n++
			}
		}
		if n > 0 {
			counts[agent] = n
		}
	}
	return counts
}

// knownShips returns the sorted set of every ship ID known to the fleet: the
// union of the per-ship message dirs under MsgDir and the agents that have a
// status record on the board. Broadcasts are fanned out to exactly this set
// at post time (no shared "all" pseudo-target anymore).
func (b *Bus) knownShips() []string {
	known := make(map[string]bool)
	entries, err := os.ReadDir(b.MsgDir)
	if err == nil {
		for _, e := range entries {
			if !e.IsDir() || strings.HasPrefix(e.Name(), ".") || e.Name() == "all" {
				continue
			}
			known[e.Name()] = true
		}
	}
	for _, r := range b.AllStatusRecords() {
		if r.Agent != "" && !strings.HasPrefix(r.Agent, ".") && r.Agent != "all" {
			known[r.Agent] = true
		}
	}
	out := make([]string, 0, len(known))
	for s := range known {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// broadcastRecipients returns the sorted recipient set for a broadcast:
// every known ship plus the sender itself, so a ship always sees its own
// broadcasts in its inbox (matching the old shared "all"-dir behavior).
func (b *Bus) broadcastRecipients() []string {
	recs := b.knownShips()
	found := false
	for _, r := range recs {
		if r == b.ShipID {
			found = true
			break
		}
	}
	if !found {
		recs = append(recs, b.ShipID)
		sort.Strings(recs)
	}
	return recs
}

// shipExists reports whether a status file exists for the given ship name.
func (b *Bus) shipExists(name string) bool {
	path := filepath.Join(b.StatusDir, name+".json")
	_, err := os.Stat(path)
	return err == nil
}
