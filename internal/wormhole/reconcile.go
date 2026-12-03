// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package wormhole

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/metux/starfleetctl/internal/comms"
)

const (
	reconcileStuckAfter = 5 * time.Minute
	reconcileRecentWindow = 15 * time.Minute
	reconcileMaxMessagesPerState = 2000
	reconcileFrontMatterLimit = 64 * 1024
)

// ReconciliationSnapshot compares the live Comms board with read-only
// snapshots of configured Wormhole Maildir checkouts.
type ReconciliationSnapshot struct {
	GeneratedAt     time.Time              `json:"generated_at"`
	BoardSource     BoardSourceStatus      `json:"board_source"`
	WormholeSource  WormholeSourceStatus   `json:"wormhole_source"`
	Ships           []ShipReconciliation   `json:"ships"`
	OrphanMailboxes []MailboxSummary       `json:"orphan_mailboxes"`
}

type BoardSourceStatus struct {
	Available  bool      `json:"available"`
	ObservedAt time.Time `json:"observed_at"`
	ShipCount  int       `json:"ship_count"`
}

type WormholeSourceStatus struct {
	Available              bool                 `json:"available"`
	Enabled                bool                 `json:"enabled"`
	ConfiguredRepositories int                  `json:"configured_repositories"`
	Error                  string               `json:"error,omitempty"`
	Repositories           []RepositorySnapshot `json:"repositories"`
}

type RepositorySnapshot struct {
	ID              string    `json:"id"`
	Enabled         bool      `json:"enabled"`
	IncomingEnabled bool      `json:"incoming_enabled"`
	CheckoutPresent bool      `json:"checkout_present"`
	LastFetchedAt   *time.Time `json:"last_fetched_at,omitempty"`
	FetchAgeSeconds int64     `json:"fetch_age_seconds,omitempty"`
	Freshness       string    `json:"freshness"`
	Error           string    `json:"error,omitempty"`
}

type ShipReconciliation struct {
	Ship          string              `json:"ship"`
	Registered    bool                `json:"registered"`
	Board         comms.BoardEntryJSON `json:"board"`
	Mailboxes     []MailboxSummary    `json:"mailboxes"`
	Discrepancies []string            `json:"discrepancies"`
	Evidence      LifecycleEvidence   `json:"evidence"`
}

type MailboxSummary struct {
	Repository             string                `json:"repository"`
	Ship                   string                `json:"ship"`
	Present                bool                  `json:"present"`
	RepositoryEnabled      bool                  `json:"repository_enabled"`
	IncomingEnabled        bool                  `json:"incoming_enabled"`
	New                    MaildirStateSummary  `json:"new"`
	Cur                    MaildirStateSummary  `json:"cur"`
	Processed              MaildirStateSummary  `json:"processed"`
	Failed                 MaildirStateSummary  `json:"failed"`
	LatestProcessedEvidence *ImportedEvidence    `json:"latest_processed_evidence,omitempty"`
	Error                  string                `json:"error,omitempty"`
}

type MaildirStateSummary struct {
	Count     int             `json:"count"`
	Newest    *MessageSummary `json:"newest,omitempty"`
	Oldest    *MessageSummary `json:"oldest,omitempty"`
	Truncated bool            `json:"truncated,omitempty"`
	Error     string          `json:"error,omitempty"`
}

type MessageSummary struct {
	ID              string    `json:"id"`
	State           string    `json:"state"`
	CreatedAt       time.Time `json:"created_at"`
	FileModTime     time.Time `json:"file_mod_time"`
	TimestampSource string    `json:"timestamp_source"`
}

type ImportedEvidence struct {
	ExternalRecordFound bool       `json:"external_record_found"`
	CommsID             string     `json:"comms_id,omitempty"`
	ImportedAt          *time.Time `json:"imported_at,omitempty"`
	JournalState        string     `json:"journal_state,omitempty"`
	PublishedToComms    bool   `json:"published_to_comms"`
	CommsSeen           bool   `json:"comms_seen"`
	ModelAcknowledgment string `json:"model_acknowledgment"`
}

type LifecycleEvidence struct {
	Published            bool   `json:"published"`
	Claimed              bool   `json:"claimed"`
	Imported             bool   `json:"imported"`
	CommsAcknowledged    bool   `json:"comms_acknowledged"`
	ActiveSession        bool   `json:"active_session"`
	SessionID            string `json:"session_id,omitempty"`
	WorkStarted          bool   `json:"work_started"`
	Completion           string `json:"completion"`
	ModelAcknowledgment  string `json:"model_acknowledgment"`
}

// Reconcile reads only the local board snapshot, repository checkouts, Maildir
// files and Comms external-delivery journal. It never syncs Git, claims,
// imports, moves, replays or otherwise mutates messages.
func Reconcile(root string, bus *comms.Bus, board []comms.BoardEntryJSON) ReconciliationSnapshot {
	now := time.Now().UTC()
	snapshot := ReconciliationSnapshot{
		GeneratedAt: now,
		BoardSource: BoardSourceStatus{Available: bus != nil, ObservedAt: now, ShipCount: len(board)},
		Ships: make([]ShipReconciliation, 0, len(board)),
		OrphanMailboxes: make([]MailboxSummary, 0),
	}
	if bus == nil {
		snapshot.BoardSource.Available = false
	}

	cfg, err := LoadConfig(root)
	if err != nil {
		snapshot.WormholeSource = WormholeSourceStatus{Available: false, Error: err.Error(), Repositories: []RepositorySnapshot{}}
		return buildShipReconciliation(snapshot, board, nil, now)
	}
	snapshot.WormholeSource = WormholeSourceStatus{
		Available: true, Enabled: cfg.Enabled,
		ConfiguredRepositories: len(cfg.Repositories),
		Repositories: make([]RepositorySnapshot, 0, len(cfg.Repositories)),
	}

	mailboxes := make(map[string][]MailboxSummary)
	workDirErr := validateWormholeWorkDir(root)
	for _, repo := range cfg.Repositories {
		repoEnabled := repoEnabled(repo)
		incomingEnabled := incomingEnabled(repo)
		repoSnapshot := RepositorySnapshot{
			ID: repo.ID, Enabled: repoEnabled, IncomingEnabled: incomingEnabled,
			Freshness: "unknown",
		}
		if workDirErr != nil {
			repoSnapshot.Error = workDirErr.Error()
			snapshot.WormholeSource.Repositories = append(snapshot.WormholeSource.Repositories, repoSnapshot)
			continue
		}
		cloneDir := filepath.Join(WorkDir(root), repo.ID)
		if info, statErr := os.Lstat(cloneDir); statErr == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
			repoSnapshot.CheckoutPresent = true
			gitDir := filepath.Join(cloneDir, ".git")
			if gitInfo, gitErr := os.Lstat(gitDir); gitErr == nil && gitInfo.IsDir() && gitInfo.Mode()&os.ModeSymlink == 0 {
				if fetchInfo, fetchErr := os.Lstat(filepath.Join(gitDir, "FETCH_HEAD")); fetchErr == nil && fetchInfo.Mode().IsRegular() {
					lastFetched := fetchInfo.ModTime().UTC()
					repoSnapshot.LastFetchedAt = &lastFetched
					repoSnapshot.FetchAgeSeconds = int64(now.Sub(lastFetched).Seconds())
					if repoSnapshot.FetchAgeSeconds < 0 {
						repoSnapshot.FetchAgeSeconds = 0
					}
					if now.Sub(lastFetched) <= reconcileRecentWindow {
						repoSnapshot.Freshness = "fresh"
					} else {
						repoSnapshot.Freshness = "stale"
					}
				}
			}
		} else {
			repoSnapshot.Error = "local checkout is not present"
			snapshot.WormholeSource.Repositories = append(snapshot.WormholeSource.Repositories, repoSnapshot)
			continue
		}

		mailRoot := MaildirRoot(cloneDir)
		mailRootInfo, mailRootErr := os.Lstat(mailRoot)
		if mailRootErr != nil {
			if !os.IsNotExist(mailRootErr) {
				repoSnapshot.Error = mailRootErr.Error()
			}
			snapshot.WormholeSource.Repositories = append(snapshot.WormholeSource.Repositories, repoSnapshot)
			continue
		}
		if !mailRootInfo.IsDir() || mailRootInfo.Mode()&os.ModeSymlink != 0 {
			repoSnapshot.Error = "maildir root is not a regular directory"
			snapshot.WormholeSource.Repositories = append(snapshot.WormholeSource.Repositories, repoSnapshot)
			continue
		}
		mailDirs, readErr := os.ReadDir(mailRoot)
		if readErr != nil {
			repoSnapshot.Error = readErr.Error()
			snapshot.WormholeSource.Repositories = append(snapshot.WormholeSource.Repositories, repoSnapshot)
			continue
		}
		for _, entry := range mailDirs {
			if !validToken(entry.Name()) {
				continue
			}
			mailboxDir := filepath.Join(mailRoot, entry.Name())
			mailboxInfo, mailboxErr := os.Lstat(mailboxDir)
			if mailboxErr != nil {
				mailboxes[entry.Name()] = append(mailboxes[entry.Name()], MailboxSummary{
					Repository: repo.ID, Ship: entry.Name(), RepositoryEnabled: repoEnabled,
					IncomingEnabled: incomingEnabled, Error: mailboxErr.Error(),
				})
				continue
			}
			if mailboxInfo.Mode()&os.ModeSymlink != 0 {
				mailboxes[entry.Name()] = append(mailboxes[entry.Name()], MailboxSummary{
					Repository: repo.ID, Ship: entry.Name(), RepositoryEnabled: repoEnabled,
					IncomingEnabled: incomingEnabled, Error: "mailbox directory is a symlink",
				})
				continue
			}
			if !mailboxInfo.IsDir() {
				continue
			}
			mailbox := MailboxSummary{
				Repository: repo.ID, Ship: entry.Name(), Present: true,
				RepositoryEnabled: repoEnabled, IncomingEnabled: incomingEnabled,
				New: readMaildirState(mailboxDir, maildirNew),
				Cur: readMaildirState(mailboxDir, maildirCur),
				Processed: readMaildirState(mailboxDir, maildirDone),
				Failed: readMaildirState(mailboxDir, maildirFailed),
			}
			for _, state := range []MaildirStateSummary{mailbox.New, mailbox.Cur, mailbox.Processed, mailbox.Failed} {
				if state.Error != "" {
					if mailbox.Error == "" {
						mailbox.Error = state.Error
					} else {
						mailbox.Error += "; " + state.Error
					}
				}
			}
			if newest := mailbox.Processed.Newest; newest != nil && bus != nil {
				evidence, evidenceErr := bus.ExternalDeliveryEvidence(repo.ID, newest.ID, entry.Name())
				if evidenceErr != nil {
					mailbox.Error = "external delivery evidence: " + evidenceErr.Error()
				} else {
					imported := &ImportedEvidence{
						ExternalRecordFound: evidence.Found,
						CommsID: evidence.CommsID,
						JournalState: evidence.State,
						PublishedToComms: evidence.Published,
						CommsSeen: evidence.Seen,
						ModelAcknowledgment: "not_observable",
					}
					if parsed, parseErr := time.Parse(time.RFC3339Nano, evidence.ImportedAt); parseErr == nil {
						parsed = parsed.UTC()
						imported.ImportedAt = &parsed
					}
					mailbox.LatestProcessedEvidence = imported
				}
			}
			mailboxes[entry.Name()] = append(mailboxes[entry.Name()], mailbox)
		}
		snapshot.WormholeSource.Repositories = append(snapshot.WormholeSource.Repositories, repoSnapshot)
	}
	return buildShipReconciliation(snapshot, board, mailboxes, now)
}

func validateWormholeWorkDir(root string) error {
	for _, path := range []string{
		filepath.Join(root, ".starfleet-ai"),
		filepath.Join(root, ".starfleet-ai", "var"),
		WorkDir(root),
	} {
		info, err := os.Lstat(path)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return errors.New("wormhole work directory contains a symlink or non-directory component")
		}
	}
	return nil
}

func buildShipReconciliation(snapshot ReconciliationSnapshot, board []comms.BoardEntryJSON, mailboxes map[string][]MailboxSummary, now time.Time) ReconciliationSnapshot {
	mailboxSourceAvailable := false
	for _, repo := range snapshot.WormholeSource.Repositories {
		if snapshot.WormholeSource.Enabled && repo.Enabled && repo.IncomingEnabled && repo.CheckoutPresent && repo.Error == "" {
			mailboxSourceAvailable = true
			break
		}
	}
	registered := make(map[string]bool, len(board))
	for _, entry := range board {
		if entry.Agent == "" {
			continue
		}
		registered[entry.Agent] = true
		ship := ShipReconciliation{
			Ship: entry.Agent, Registered: true, Board: entry,
			Mailboxes: append([]MailboxSummary(nil), mailboxes[entry.Agent]...),
			Discrepancies: make([]string, 0),
			Evidence: LifecycleEvidence{
				ActiveSession: entry.RuntimeSessionID != "",
				SessionID: entry.RuntimeSessionID,
				Completion: "not_correlated",
				ModelAcknowledgment: "not_observable",
			},
		}
		// A missing mailbox is meaningful only if at least one enabled
		// incoming repository was actually available for inspection.
		if len(ship.Mailboxes) == 0 && mailboxSourceAvailable {
			ship.Discrepancies = append(ship.Discrepancies, "missing_mailbox")
		}
		if entry.Stale {
			ship.Discrepancies = append(ship.Discrepancies, "board_stale")
		}
		if entry.State == "offline" && len(ship.Mailboxes) > 0 {
			ship.Discrepancies = appendUnique(ship.Discrepancies, "offline_mailbox")
		}
		var latestProcessed, latestMailboxActivity *MessageSummary
		var latestProcessedEvidence *ImportedEvidence
		for _, mailbox := range ship.Mailboxes {
			if mailbox.New.Count > 0 {
				ship.Discrepancies = appendUnique(ship.Discrepancies, "pending_new")
			}
			if mailbox.Cur.Count > 0 {
				ship.Evidence.Claimed = true
				if mailbox.Cur.Oldest != nil && now.Sub(mailbox.Cur.Oldest.CreatedAt) >= reconcileStuckAfter {
					ship.Discrepancies = appendUnique(ship.Discrepancies, "stuck_cur")
				}
			}
			if mailbox.Failed.Count > 0 {
				ship.Discrepancies = appendUnique(ship.Discrepancies, "failed_messages")
			}
			for _, state := range []MaildirStateSummary{mailbox.New, mailbox.Cur, mailbox.Processed, mailbox.Failed} {
				if state.Count > 0 {
					ship.Evidence.Published = true
				}
				if state.Newest != nil {
					if latestMailboxActivity == nil || state.Newest.FileModTime.After(latestMailboxActivity.FileModTime) {
						latestMailboxActivity = state.Newest
					}
				}
			}
			if mailbox.Processed.Newest != nil && (latestProcessed == nil || mailbox.Processed.Newest.CreatedAt.After(latestProcessed.CreatedAt)) {
				latestProcessed = mailbox.Processed.Newest
				latestProcessedEvidence = mailbox.LatestProcessedEvidence
			}
		}
		if entry.Stale && latestMailboxActivity != nil && now.Sub(latestMailboxActivity.FileModTime) <= reconcileRecentWindow {
			ship.Discrepancies = appendUnique(ship.Discrepancies, "stale_board_with_recent_mail")
		}
		if latestProcessed != nil && latestProcessedEvidence != nil {
			ev := latestProcessedEvidence
			ship.Evidence.Imported = ev.ExternalRecordFound && ev.PublishedToComms
			ship.Evidence.CommsAcknowledged = ev.ExternalRecordFound && ev.CommsSeen
			if ship.Evidence.Imported {
				ship.Evidence.Claimed = true
			}
			if ev.ExternalRecordFound && ev.PublishedToComms && !ev.CommsSeen {
				ship.Discrepancies = appendUnique(ship.Discrepancies, "processed_without_comms_ack")
			}
			if ship.Evidence.Imported && ev.ImportedAt != nil {
				if boardUpdated, ok := parseBoardTimestamp(entry.Updated); ok && ev.ImportedAt.After(boardUpdated) {
					ship.Discrepancies = appendUnique(ship.Discrepancies, "processed_after_board_update")
				}
				if (entry.State == "working" || entry.State == "blocked") {
					if boardUpdated, ok := parseBoardTimestamp(entry.Updated); ok && !boardUpdated.Before(*ev.ImportedAt) {
						ship.Evidence.WorkStarted = true
					}
				}
			}
		}
		snapshot.Ships = append(snapshot.Ships, ship)
	}
	for ship, entries := range mailboxes {
		if registered[ship] {
			continue
		}
		snapshot.OrphanMailboxes = append(snapshot.OrphanMailboxes, entries...)
	}
	sort.Slice(snapshot.Ships, func(i, j int) bool { return snapshot.Ships[i].Ship < snapshot.Ships[j].Ship })
	sort.Slice(snapshot.OrphanMailboxes, func(i, j int) bool {
		if snapshot.OrphanMailboxes[i].Ship == snapshot.OrphanMailboxes[j].Ship {
			return snapshot.OrphanMailboxes[i].Repository < snapshot.OrphanMailboxes[j].Repository
		}
		return snapshot.OrphanMailboxes[i].Ship < snapshot.OrphanMailboxes[j].Ship
	})
	return snapshot
}

func readMaildirState(mailboxDir, state string) MaildirStateSummary {
	summary := MaildirStateSummary{}
	dir := filepath.Join(mailboxDir, state)
	dirInfo, statErr := os.Lstat(dir)
	if statErr != nil {
		if !os.IsNotExist(statErr) {
			summary.Error = statErr.Error()
		}
		return summary
	}
	if !dirInfo.IsDir() || dirInfo.Mode()&os.ModeSymlink != 0 {
		summary.Error = "maildir state is not a regular directory"
		return summary
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		summary.Error = err.Error()
		return summary
	}
	type candidate struct {
		name string
		mod  time.Time
		info os.FileInfo
	}
	files := make([]candidate, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
			continue
		}
		info, infoErr := entry.Info()
		if infoErr != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		summary.Count++
		files = append(files, candidate{name: entry.Name(), mod: info.ModTime().UTC(), info: info})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].mod.After(files[j].mod) })
	if len(files) > reconcileMaxMessagesPerState {
		summary.Truncated = true
		files = files[:reconcileMaxMessagesPerState]
	}
	for _, file := range files {
		id := strings.TrimSuffix(file.name, ".md")
		createdAt := file.mod
		timestampSource := "file_mtime"
		f, openErr := os.Open(filepath.Join(dir, file.name))
		if openErr == nil {
			openedInfo, statErr := f.Stat()
			if statErr == nil && openedInfo.Mode().IsRegular() && os.SameFile(openedInfo, file.info) {
				data, readErr := io.ReadAll(io.LimitReader(f, reconcileFrontMatterLimit+1))
				if readErr == nil {
					if msg, parseErr := parseMessage(data); parseErr == nil && !msg.Created.IsZero() {
						createdAt = msg.Created.UTC()
						timestampSource = "envelope_created"
					}
				}
			}
			_ = f.Close()
		}
		item := &MessageSummary{
			ID: id, State: state, CreatedAt: createdAt,
			FileModTime: file.mod, TimestampSource: timestampSource,
		}
		if summary.Newest == nil || item.CreatedAt.After(summary.Newest.CreatedAt) {
			summary.Newest = item
		}
		if summary.Oldest == nil || item.CreatedAt.Before(summary.Oldest.CreatedAt) {
			summary.Oldest = item
		}
	}
	return summary
}

func parseBoardTimestamp(value string) (time.Time, bool) {
	if value == "" {
		return time.Time{}, false
	}
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		parsed, err = time.Parse(time.RFC3339, value)
	}
	return parsed, err == nil
}

func appendUnique(values []string, value string) []string {
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}
