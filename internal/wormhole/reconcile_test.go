// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package wormhole

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/metux/starfleetctl/internal/comms"
)

func writeReconcileConfig(t *testing.T, root string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(ConfigFile(root)), 0o755); err != nil {
		t.Fatal(err)
	}
	data := []byte(`wormholes:
  enabled: true
  sync:
    interval: 5s
    startup_sync: true
    clone_timeout: 2m
    command_timeout: 30s
    push_retries: 3
  repositories:
    - id: relay
      remote: https://example.invalid/wormhole.git
      branch: master
      enabled: true
      access: read-write
      incoming:
        enabled: true
        initial_scan: baseline
`)
	if err := os.WriteFile(ConfigFile(root), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeReconcileMessage(t *testing.T, path, id, target string, created time.Time) []byte {
	t.Helper()
	data := buildMessageBytes(&Message{
		ID: id, From: "ChatGPT", To: target, Created: created, Content: "diagnostic payload",
	})
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return data
}

func TestReconcileBoardAndMaildirEvidenceReadOnly(t *testing.T) {
	root := t.TempDir()
	writeReconcileConfig(t, root)
	cloneDir := filepath.Join(WorkDir(root), "relay")
	mailRoot := MaildirRoot(cloneDir)
	if err := os.MkdirAll(filepath.Join(cloneDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cloneDir, ".git", "FETCH_HEAD"), []byte("fetched"), 0o644); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	processedData := writeReconcileMessage(t, filepath.Join(mailRoot, "Enterprise", "processed", "processed-1.md"), "processed-1", "Enterprise", now.Add(-time.Hour))
	writeReconcileMessage(t, filepath.Join(mailRoot, "Enterprise", "new", "new-1.md"), "new-1", "Enterprise", now.Add(-time.Minute))
	writeReconcileMessage(t, filepath.Join(mailRoot, "Enterprise", "cur", "cur-1.md"), "cur-1", "Enterprise", now.Add(-10*time.Minute))
	writeReconcileMessage(t, filepath.Join(mailRoot, "Enterprise", "failed", "failed-1.md"), "failed-1", "Enterprise", now.Add(-2*time.Minute))
	writeReconcileMessage(t, filepath.Join(mailRoot, "Aragon", "new", "orphan-1.md"), "orphan-1", "Aragon", now.Add(-time.Minute))

	bus, err := comms.New(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bus.PostExternal("relay", "processed-1", "ChatGPT", "Enterprise", "message", "", string(processedData)); err != nil {
		t.Fatal(err)
	}
	board := []comms.BoardEntryJSON{
		{
			Agent: "Enterprise", State: "working", Stale: true,
			Updated: now.Add(-2 * time.Hour).Format(time.RFC3339),
			RuntimeSessionID: "ses-enterprise",
		},
		{
			Agent: "Voyager", State: "idle", Stale: false,
			Updated: now.Add(-time.Minute).Format(time.RFC3339),
		},
	}

	before, err := os.ReadFile(filepath.Join(mailRoot, "Enterprise", "processed", "processed-1.md"))
	if err != nil {
		t.Fatal(err)
	}
	snapshot := Reconcile(root, bus, board)
	after, err := os.ReadFile(filepath.Join(mailRoot, "Enterprise", "processed", "processed-1.md"))
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("reconciliation mutated a Maildir message")
	}
	if !snapshot.BoardSource.Available || !snapshot.WormholeSource.Available || !snapshot.WormholeSource.Enabled {
		t.Fatalf("source status = board %+v wormhole %+v", snapshot.BoardSource, snapshot.WormholeSource)
	}
	if len(snapshot.Ships) != 2 || len(snapshot.OrphanMailboxes) != 1 || snapshot.OrphanMailboxes[0].Ship != "Aragon" {
		t.Fatalf("roster/orphans = ships %+v orphans %+v", snapshot.Ships, snapshot.OrphanMailboxes)
	}

	var enterprise *ShipReconciliation
	var voyager *ShipReconciliation
	for i := range snapshot.Ships {
		switch snapshot.Ships[i].Ship {
		case "Enterprise":
			enterprise = &snapshot.Ships[i]
		case "Voyager":
			voyager = &snapshot.Ships[i]
		}
	}
	if enterprise == nil || voyager == nil {
		t.Fatal("registered board ships missing from reconciliation")
	}
	if !containsString(voyager.Discrepancies, "missing_mailbox") {
		t.Fatalf("available incoming repository should report Voyager's missing mailbox: %v", voyager.Discrepancies)
	}
	if len(enterprise.Mailboxes) != 1 {
		t.Fatalf("Enterprise mailboxes = %+v", enterprise.Mailboxes)
	}
	mailbox := enterprise.Mailboxes[0]
	if mailbox.New.Count != 1 || mailbox.Cur.Count != 1 || mailbox.Processed.Count != 1 || mailbox.Failed.Count != 1 {
		t.Fatalf("maildir counts = new:%d cur:%d processed:%d failed:%d", mailbox.New.Count, mailbox.Cur.Count, mailbox.Processed.Count, mailbox.Failed.Count)
	}
	if mailbox.Processed.Newest == nil || mailbox.Processed.Newest.ID != "processed-1" {
		t.Fatalf("latest processed = %+v", mailbox.Processed.Newest)
	}
	if mailbox.LatestProcessedEvidence == nil || !mailbox.LatestProcessedEvidence.ExternalRecordFound || !mailbox.LatestProcessedEvidence.PublishedToComms || mailbox.LatestProcessedEvidence.CommsSeen {
		t.Fatalf("processed delivery evidence = %+v", mailbox.LatestProcessedEvidence)
	}
	if mailbox.LatestProcessedEvidence.ModelAcknowledgment != "not_observable" {
		t.Fatalf("model acknowledgement evidence = %+v", mailbox.LatestProcessedEvidence)
	}
	for _, discrepancy := range []string{"board_stale", "stale_board_with_recent_mail", "pending_new", "stuck_cur", "failed_messages", "processed_without_comms_ack", "processed_after_board_update"} {
		if !containsString(enterprise.Discrepancies, discrepancy) {
			t.Errorf("Enterprise discrepancies %v missing %q", enterprise.Discrepancies, discrepancy)
		}
	}
	if !enterprise.Evidence.Published || !enterprise.Evidence.Claimed || !enterprise.Evidence.Imported || enterprise.Evidence.CommsAcknowledged {
		t.Fatalf("lifecycle evidence = %+v", enterprise.Evidence)
	}
	if !enterprise.Evidence.ActiveSession || enterprise.Evidence.SessionID != "ses-enterprise" || enterprise.Evidence.WorkStarted {
		t.Fatalf("session/work evidence = %+v", enterprise.Evidence)
	}
	if voyager.Evidence.Completion != "not_correlated" || voyager.Evidence.ModelAcknowledgment != "not_observable" {
		t.Fatalf("unproven lifecycle stages must stay explicit: %+v", voyager.Evidence)
	}
}

func TestReconcileUnavailableWormholeDegradesGracefully(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Dir(ConfigFile(root)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ConfigFile(root), []byte("wormholes: [invalid"), 0o644); err != nil {
		t.Fatal(err)
	}
	board := []comms.BoardEntryJSON{{Agent: "Enterprise", State: "idle"}}
	snapshot := Reconcile(root, nil, board)
	if snapshot.WormholeSource.Available || snapshot.WormholeSource.Error == "" {
		t.Fatalf("wormhole source = %+v, want unavailable with error", snapshot.WormholeSource)
	}
	if len(snapshot.Ships) != 1 || snapshot.Ships[0].Ship != "Enterprise" || containsString(snapshot.Ships[0].Discrepancies, "missing_mailbox") {
		t.Fatalf("board reconciliation was lost or inferred from an unavailable source: %+v", snapshot.Ships)
	}
}

func TestReconcileDoesNotFlagMissingMailboxWhenWormholeDisabled(t *testing.T) {
	snapshot := ReconciliationSnapshot{
		WormholeSource: WormholeSourceStatus{
			Enabled: false,
			Repositories: []RepositorySnapshot{{
				ID: "relay", Enabled: true, IncomingEnabled: true,
				CheckoutPresent: true,
			}},
		},
	}
	result := buildShipReconciliation(snapshot, []comms.BoardEntryJSON{{Agent: "Enterprise", State: "idle"}}, nil, time.Now().UTC())
	if len(result.Ships) != 1 || containsString(result.Ships[0].Discrepancies, "missing_mailbox") {
		t.Fatalf("disabled Wormhole source must not produce missing-mailbox warnings: %+v", result.Ships)
	}
}

func TestReconcileFlagsMailboxForOfflineRegisteredShip(t *testing.T) {
	now := time.Now().UTC()
	snapshot := ReconciliationSnapshot{
		WormholeSource: WormholeSourceStatus{
			Enabled: true,
			Repositories: []RepositorySnapshot{{
				ID: "relay", Enabled: true, IncomingEnabled: true,
				CheckoutPresent: true,
			}},
		},
	}
	board := []comms.BoardEntryJSON{{Agent: "Aragon", State: "offline"}}
	mailboxes := map[string][]MailboxSummary{
		"Aragon": {{Repository: "relay", Ship: "Aragon", Present: true}},
	}
	result := buildShipReconciliation(snapshot, board, mailboxes, now)
	if len(result.Ships) != 1 || !containsString(result.Ships[0].Discrepancies, "offline_mailbox") {
		t.Fatalf("offline ship mailbox was not highlighted: %+v", result.Ships)
	}
}

func TestReconcileMissingMailboxRequiresAvailableIncomingRepository(t *testing.T) {
	for _, tc := range []struct {
		name          string
		incoming      bool
		checkout      bool
		wantMissing   bool
	}{
		{name: "incoming disabled", incoming: false, checkout: true},
		{name: "checkout unavailable", incoming: true, checkout: false},
		{name: "incoming source available", incoming: true, checkout: true, wantMissing: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeReconcileConfig(t, root)
			if !tc.incoming {
				data, err := os.ReadFile(ConfigFile(root))
				if err != nil {
					t.Fatal(err)
				}
				updated := strings.Replace(string(data), `        enabled: true
        initial_scan:`, `        enabled: false
        initial_scan:`, 1)
				if updated == string(data) {
					t.Fatal("could not disable incoming in test config")
				}
				if err := os.WriteFile(ConfigFile(root), []byte(updated), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if tc.checkout {
				cloneDir := filepath.Join(WorkDir(root), "relay")
				if err := os.MkdirAll(MaildirRoot(cloneDir), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			snapshot := Reconcile(root, nil, []comms.BoardEntryJSON{{Agent: "Enterprise", State: "idle"}})
			if len(snapshot.Ships) != 1 {
				t.Fatalf("ships = %+v", snapshot.Ships)
			}
			got := containsString(snapshot.Ships[0].Discrepancies, "missing_mailbox")
			if got != tc.wantMissing {
				t.Fatalf("missing_mailbox = %v, want %v; repo source = %+v", got, tc.wantMissing, snapshot.WormholeSource.Repositories)
			}
		})
	}
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func TestReconcileDoesNotInferMailboxOrModelAcknowledgementFromProcessed(t *testing.T) {
	root := t.TempDir()
	writeReconcileConfig(t, root)
	mailRoot := MaildirRoot(filepath.Join(WorkDir(root), "relay"))
	writeReconcileMessage(t, filepath.Join(mailRoot, "Enterprise", "processed", "baseline-1.md"), "baseline-1", "Enterprise", time.Now().Add(-time.Minute))
	bus, err := comms.New(root)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := Reconcile(root, bus, []comms.BoardEntryJSON{{Agent: "Enterprise", State: "idle"}})
	if len(snapshot.Ships) != 1 || len(snapshot.Ships[0].Mailboxes) != 1 {
		t.Fatalf("snapshot = %+v", snapshot)
	}
	evidence := snapshot.Ships[0].Evidence
	if evidence.Imported || evidence.CommsAcknowledged || evidence.ModelAcknowledgment != "not_observable" {
		t.Fatalf("processed baseline was over-interpreted: %+v", evidence)
	}
	if !strings.Contains(snapshot.Ships[0].Mailboxes[0].Processed.Newest.TimestampSource, "envelope") {
		t.Fatalf("message timestamp source = %+v", snapshot.Ships[0].Mailboxes[0].Processed.Newest)
	}
}


func TestReconcileDoesNotFollowSymlinkedWormholeWorkDir(t *testing.T) {
	root := t.TempDir()
	writeReconcileConfig(t, root)
	workDir := WorkDir(root)
	if err := os.MkdirAll(filepath.Dir(workDir), 0o755); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.MkdirAll(filepath.Join(outside, "relay", "mail", "Enterprise", "new"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeReconcileMessage(t, filepath.Join(outside, "relay", "mail", "Enterprise", "new", "outside.md"), "outside", "Enterprise", time.Now())
	if err := os.Symlink(outside, workDir); err != nil {
		t.Fatal(err)
	}
	snapshot := Reconcile(root, nil, []comms.BoardEntryJSON{{Agent: "Enterprise", State: "idle"}})
	if len(snapshot.WormholeSource.Repositories) != 1 || snapshot.WormholeSource.Repositories[0].Error == "" {
		t.Fatalf("repository snapshot = %+v, want symlinked work directory error", snapshot.WormholeSource.Repositories)
	}
	if len(snapshot.Ships) != 1 || len(snapshot.Ships[0].Mailboxes) != 0 {
		t.Fatalf("symlinked work directory was followed: %+v", snapshot.Ships)
	}
	if containsString(snapshot.Ships[0].Discrepancies, "missing_mailbox") {
		t.Fatalf("unavailable symlinked source created a missing-mailbox warning: %+v", snapshot.Ships[0].Discrepancies)
	}
}

func TestReconcileReportsSymlinkedMailboxWithoutCallingItMissing(t *testing.T) {
	root := t.TempDir()
	writeReconcileConfig(t, root)
	cloneDir := filepath.Join(WorkDir(root), "relay")
	mailRoot := MaildirRoot(cloneDir)
	outside := t.TempDir()
	if err := os.MkdirAll(filepath.Join(outside, "new"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(mailRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(mailRoot, "Enterprise")); err != nil {
		t.Fatal(err)
	}
	snapshot := Reconcile(root, nil, []comms.BoardEntryJSON{{Agent: "Enterprise", State: "idle"}})
	if len(snapshot.Ships) != 1 || len(snapshot.Ships[0].Mailboxes) != 1 {
		t.Fatalf("snapshot = %+v", snapshot)
	}
	mailbox := snapshot.Ships[0].Mailboxes[0]
	if mailbox.Present || !strings.Contains(mailbox.Error, "symlink") {
		t.Fatalf("mailbox = %+v, want an unavailable symlink mailbox", mailbox)
	}
	if containsString(snapshot.Ships[0].Discrepancies, "missing_mailbox") {
		t.Fatalf("symlinked mailbox was misreported as missing: %+v", snapshot.Ships[0].Discrepancies)
	}
}

func TestReconcileDoesNotFollowMaildirSymlinks(t *testing.T) {
	root := t.TempDir()
	writeReconcileConfig(t, root)
	cloneDir := filepath.Join(WorkDir(root), "relay")
	mailRoot := MaildirRoot(cloneDir)
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.MkdirAll(filepath.Join(outside, "new"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(mailRoot, "Enterprise"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "new", "outside.md"), []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "new"), filepath.Join(mailRoot, "Enterprise", "new")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(mailRoot, "Enterprise", "cur"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "new", "outside.md"), filepath.Join(mailRoot, "Enterprise", "cur", "linked.md")); err != nil {
		t.Fatal(err)
	}

	snapshot := Reconcile(root, nil, []comms.BoardEntryJSON{{Agent: "Enterprise", State: "idle"}})
	if len(snapshot.Ships) != 1 || len(snapshot.Ships[0].Mailboxes) != 1 {
		t.Fatalf("snapshot = %+v", snapshot)
	}
	mailbox := snapshot.Ships[0].Mailboxes[0]
	if mailbox.New.Count != 0 || mailbox.Cur.Count != 0 {
		t.Fatalf("symlink targets were counted: new=%d cur=%d", mailbox.New.Count, mailbox.Cur.Count)
	}
	if mailbox.New.Error == "" {
		t.Fatal("symlinked state directory should be reported")
	}
}
