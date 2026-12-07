package pb_migrations

import (
	"strings"
	"testing"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tests"
	"github.com/pocketbase/pocketbase/tools/types"

	"github.com/wireops/wireops/internal/auth"
)

func TestPendingReconcileMigrationLinksOnlyTheLatestQueueLog(t *testing.T) {
	app, err := tests.NewTestApp()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)

	insert := func(name string, fields map[string]any) *core.Record {
		t.Helper()
		col, err := app.FindCollectionByNameOrId(name)
		if err != nil {
			t.Fatal(err)
		}
		record := core.NewRecord(col)
		for key, value := range fields {
			record.Set(key, value)
		}
		if err := app.Save(record); err != nil {
			t.Fatal(err)
		}
		return record
	}
	stack := insert("stacks", map[string]any{"name": "legacy-queue"})
	for _, version := range []string{"old", "current", "finished"} {
		status, trigger := "queued", "queue"
		if version == "finished" {
			status, trigger = "success", "manual"
		}
		record := insert("sync_logs", map[string]any{
			"stack": stack.Id, "status": status, "trigger": trigger, "commit_sha": version,
		})
		if version == "old" {
			if _, err := app.DB().Update("sync_logs", dbx.Params{"created": types.NowDateTime().AddDate(0, 0, -1)}, dbx.HashExp{"id": record.Id}).Execute(); err != nil {
				t.Fatal(err)
			}
		}
	}
	pending := insert("stack_pending_reconciles", map[string]any{"stack": stack.Id, "trigger": "manual"})
	for _, migration := range core.AppMigrations.Items() {
		if migration.File != "84_link_pending_reconcile_history.go" {
			continue
		}
		if err := migration.Up(app); err != nil {
			t.Fatal(err)
		}
		reloaded, err := app.FindRecordById("stack_pending_reconciles", pending.Id)
		if err != nil {
			t.Fatal(err)
		}
		entry, err := app.FindRecordById("sync_logs", reloaded.GetString("sync_log"))
		if err != nil || entry.GetString("commit_sha") != "current" {
			t.Fatalf("pending record was not linked to its latest queue log: %v", err)
		}
		return
	}
	t.Fatal("queue history migration was not registered")
}

func TestWorkerHistoryMigrationLocksLegacySecretsAndIndexesExpiry(t *testing.T) {
	app, err := tests.NewTestApp()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	col, err := app.FindCollectionByNameOrId("worker_commands")
	if err != nil {
		t.Fatal(err)
	}
	if col.ListRule != nil || col.ViewRule != nil {
		t.Fatal("command history must require a native superuser")
	}
	for _, name := range []string{"payload", "result"} {
		if !col.Fields.GetByName(name).GetHidden() {
			t.Fatalf("%s must be hidden", name)
		}
	}
	var plan []struct {
		Detail string `db:"detail"`
	}
	err = app.DB().NewQuery(`
		EXPLAIN QUERY PLAN SELECT id FROM worker_commands
		WHERE status IN ('success', 'error', 'timed_out', 'cancelled')
		  AND expires_at != '' AND expires_at <= '2000-01-01 00:00:00.000Z'
		ORDER BY expires_at LIMIT 2000
	`).All(&plan)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range plan {
		if strings.Contains(row.Detail, "idx_worker_commands_terminal_expiry") {
			return
		}
	}
	t.Fatalf("expiration query must use its index: %+v", plan)
}

func TestInviteMigrationPreservesPreviouslyIssuedLinks(t *testing.T) {
	app, err := tests.NewTestApp()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	col, err := app.FindCollectionByNameOrId("invites")
	if err != nil {
		t.Fatal(err)
	}
	const oldToken = "legacy-invite-fixture"
	rec := core.NewRecord(col)
	rec.Set("token", oldToken)
	rec.Set("email", "invited@example.com")
	rec.Set("expires_at", time.Now().Add(time.Hour))
	if err := app.Save(rec); err != nil {
		t.Fatal(err)
	}

	for _, migration := range core.AppMigrations.Items() {
		if migration.File != "82_hash_invite_tokens.go" {
			continue
		}
		for range 2 {
			if err := migration.Up(app); err != nil {
				t.Fatal(err)
			}
		}
		reloaded, err := app.FindRecordById("invites", rec.Id)
		if err != nil {
			t.Fatal(err)
		}
		if reloaded.GetString("token") != auth.HashInviteToken(oldToken) {
			t.Fatal("previously delivered invite no longer matches the stored hash")
		}
		return
	}
	t.Fatal("invite token migration was not registered")
}
