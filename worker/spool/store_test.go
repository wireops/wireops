package spool

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/wireops/wireops/internal/protocol"
)

func TestStoreRefusesMessageIDsOutsidePendingDir(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(filepath.Join(dir, "spool"), "test-worker-token")
	if err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(dir, "victim.json")
	if err := os.WriteFile(victim, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}

	env := protocol.Envelope{Type: protocol.MsgResult}
	for _, id := range []string{"../../victim", "..", ".", "a/b", `a\b`, filepath.Join(dir, "victim")} {
		if err := store.Ack(id); err == nil {
			t.Errorf("Ack(%q) succeeded, want it refused", id)
		}
		if err := store.Enqueue(id, "command_result", env); err == nil {
			t.Errorf("Enqueue(%q) succeeded, want it refused", id)
		}
	}
	if _, err := os.Stat(victim); err != nil {
		t.Errorf("file outside the spool was touched: %v", err)
	}
	if err := store.Enqueue("", "command_result", env); err == nil {
		t.Error("Enqueue without an ID succeeded, want it refused")
	}
}

func TestStoreAckRemovesPendingMessage(t *testing.T) {
	store, err := Open(t.TempDir(), "test-worker-token")
	if err != nil {
		t.Fatal(err)
	}
	// Both ID formats newMessageID produces.
	for _, id := range []string{"0123456789abcdef0123456789abcdef", "msg-1767225600000000000"} {
		if err := store.Enqueue(id, "command_result", protocol.Envelope{Type: protocol.MsgResult}); err != nil {
			t.Fatalf("Enqueue(%q): %v", id, err)
		}
		if err := store.Ack(id); err != nil {
			t.Fatalf("Ack(%q): %v", id, err)
		}
	}
	if count, err := store.CountPending(); err != nil || count != 0 {
		t.Fatalf("pending = %d, %v, want 0", count, err)
	}
	if err := store.Ack(""); err != nil {
		t.Errorf("Ack without an ID: %v, want it ignored", err)
	}
}
