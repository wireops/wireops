package spool

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/wireops/wireops/internal/protocol"
)

func TestRetentionPreservesPendingAcrossWorkerRecreation(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(dir, "test-worker-token")
	if err != nil {
		t.Fatal(err)
	}
	env := protocol.Envelope{Type: protocol.MsgResult, Payload: protocol.CommandResult{CommandID: "command"}}
	if err := store.Enqueue("test-id", "command_result", env); err != nil {
		t.Fatal(err)
	}
	record, _, err := store.readRecord("test-id")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	record.CreatedAt = now.AddDate(0, 0, -90)
	if err := store.writeRecord(record); err != nil {
		t.Fatal(err)
	}
	old := "old-" + now.AddDate(0, 0, -15).Format(quarantineDateLayout) + ".json"
	fresh := "fresh-" + now.AddDate(0, 0, -13).Format(quarantineDateLayout) + ".json"
	for _, filename := range []string{old, fresh, "unrecognized.json"} {
		if err := os.WriteFile(filepath.Join(store.quarantineDir, filename), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	reopened, err := Open(dir, "test-worker-token")
	if err != nil {
		t.Fatal(err)
	}
	stats, err := reopened.SweepRetention(now, 14)
	if err != nil || stats.QuarantineRemoved != 1 || stats.Quarantined != 2 ||
		stats.Pending != 1 || !stats.OldestPending.Equal(record.CreatedAt) {
		t.Fatalf("unexpected retention stats: %+v err=%v", stats, err)
	}
	pending, err := reopened.Pending()
	if err != nil || len(pending) != 1 || pending[0].MessageID != "test-id" {
		t.Fatalf("pending after reopening spool: %+v err=%v", pending, err)
	}
	if err := reopened.Ack("test-id"); err != nil {
		t.Fatal(err)
	}
	if err := reopened.MarkAttempt("test-id"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("attempt after acknowledged delivery: %v", err)
	}
	if pending, err := reopened.Pending(); err != nil || len(pending) != 0 {
		t.Fatalf("acknowledged message was kept: %+v err=%v", pending, err)
	}
}

func TestPurgeSpoolKeepsOtherFilesOnVolume(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(dir, "test-worker-token")
	if err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(dir, "unrelated")
	if err := os.WriteFile(sentinel, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.Purge(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("purging the spool removed an unrelated file: %v", err)
	}
}
