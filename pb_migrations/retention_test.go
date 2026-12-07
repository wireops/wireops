package pb_migrations

import (
	"strings"
	"testing"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tests"

	"github.com/wireops/wireops/internal/auth"
)

func TestPendingReconcileMigrationLinksOnlyMatchingQueueLogs(t *testing.T) {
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
	insertPending := func(commit string) *core.Record {
		return insert("stack_pending_reconciles", map[string]any{"stack": stack.Id, "trigger": "manual", "commit_sha": commit})
	}
	insertLog := func(commit, originalTrigger string) *core.Record {
		return insert("sync_logs", map[string]any{
			"stack": stack.Id, "status": "queued", "trigger": "queue", "commit_sha": commit,
			"commit_message": "Added to offline queue (original trigger: " + originalTrigger + ")",
		})
	}
	oldLog := insertLog("current", "manual")
	if _, err := app.DB().Update("sync_logs", dbx.Params{"created": "2020-01-01 00:00:00.000Z"}, dbx.HashExp{"id": oldLog.Id}).Execute(); err != nil {
		t.Fatal(err)
	}
	pending := insertPending("current")
	ambiguous := insertPending("ambiguous")
	unmatched := insertPending("missing")
	matchingLog := insertLog("current", "manual")
	insertLog("current", "cron")
	insertLog("other-commit", "manual")
	insertLog("ambiguous", "manual")
	insertLog("ambiguous", "manual")
	links := map[string]string{pending.Id: matchingLog.Id, ambiguous.Id: "", unmatched.Id: ""}
	for _, migration := range core.AppMigrations.Items() {
		if migration.File != "84_link_pending_reconcile_history.go" {
			continue
		}
		if err := migration.Up(app); err != nil {
			t.Fatal(err)
		}
		for id, want := range links {
			reloaded, err := app.FindRecordById("stack_pending_reconciles", id)
			if err != nil {
				t.Fatal(err)
			}
			if got := reloaded.GetString("sync_log"); got != want {
				t.Errorf("pending record %s link = %q, want %q", id, got, want)
			}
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
