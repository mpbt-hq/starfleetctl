// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package comms

import (
	"os"
	"path/filepath"
	"testing"
)

func TestExternalDeliveryEvidenceSeparatesInboxPublicationFromAck(t *testing.T) {
	root := t.TempDir()
	bus, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	commsID, err := bus.PostExternal("relay", "w0-message-1", "ChatGPT", "Enterprise", "message", "", "payload")
	if err != nil {
		t.Fatal(err)
	}

	evidence, err := bus.ExternalDeliveryEvidence("relay", "w0-message-1", "Enterprise")
	if err != nil {
		t.Fatal(err)
	}
	if !evidence.Found || evidence.CommsID != commsID || evidence.ImportedAt == "" || !evidence.Published || evidence.Pending || evidence.Seen {
		t.Fatalf("before ack evidence = %+v", evidence)
	}

	bus.ShipID = "Enterprise"
	bus.ShipIDSet = true
	if err := bus.DoAck(commsID, "test acknowledgement"); err != nil {
		t.Fatal(err)
	}
	evidence, err = bus.ExternalDeliveryEvidence("relay", "w0-message-1", "Enterprise")
	if err != nil {
		t.Fatal(err)
	}
	if !evidence.Found || evidence.CommsID != commsID || !evidence.Published || !evidence.Seen {
		t.Fatalf("after ack evidence = %+v", evidence)
	}
}

func TestExternalDeliveryEvidenceRejectsSymlinkedJournal(t *testing.T) {
	root := t.TempDir()
	bus, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bus.PostExternal("relay", "w0-message-symlink", "ChatGPT", "Enterprise", "message", "", "payload"); err != nil {
		t.Fatal(err)
	}
	path, err := externalRecordPath(bus, "relay", "w0-message-symlink")
	if err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "external-record.json")
	if err := os.Rename(path, outside); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, path); err != nil {
		t.Fatal(err)
	}
	if _, err := bus.ExternalDeliveryEvidence("relay", "w0-message-symlink", "Enterprise"); err == nil {
		t.Fatal("expected symlinked external journal to be rejected")
	}
}

func TestExternalDeliveryEvidenceRejectsSymlinkedInboxAck(t *testing.T) {
	root := t.TempDir()
	bus, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	commsID, err := bus.PostExternal("relay", "w0-message-symlink-ack", "ChatGPT", "Enterprise", "message", "", "payload")
	if err != nil {
		t.Fatal(err)
	}
	seenDir := filepath.Join(bus.MsgDir, fsafe("Enterprise"), "seen")
	if err := os.MkdirAll(seenDir, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside.json")
	if err := os.WriteFile(outside, []byte(`{"id":"outside"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(seenDir, commsID+".json")); err != nil {
		t.Fatal(err)
	}
	if _, err := bus.ExternalDeliveryEvidence("relay", "w0-message-symlink-ack", "Enterprise"); err == nil {
		t.Fatal("expected symlinked inbox acknowledgement to be rejected")
	}
}

func TestExternalDeliveryEvidenceRejectsSymlinkedStateAncestor(t *testing.T) {
	root := t.TempDir()
	bus, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bus.PostExternal("relay", "w0-message-symlink-parent", "ChatGPT", "Enterprise", "message", "", "payload"); err != nil {
		t.Fatal(err)
	}
	varDir := filepath.Join(root, ".starfleet-ai", "var")
	outside := t.TempDir()
	if err := os.Rename(varDir, filepath.Join(outside, "var")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "var"), varDir); err != nil {
		t.Fatal(err)
	}
	if _, err := bus.ExternalDeliveryEvidence("relay", "w0-message-symlink-parent", "Enterprise"); err == nil {
		t.Fatal("expected symlinked Comms state ancestor to be rejected")
	}
}
