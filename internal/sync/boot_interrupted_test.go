package sync

import (
	"context"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tests"
)

// addLastErrorFields adds the denormalized last_error_* fields of the stacks
// collection (migrations 61, 77, 78 and 80) to a test collection.
func addLastErrorFields(stacks *core.Collection) {
	stacks.Fields.Add(&core.SelectField{Name: "last_error_category", MaxSelect: 1, Values: []string{"sync", "deploy"}})
	stacks.Fields.Add(&core.SelectField{Name: "last_error_reason", MaxSelect: 1, Values: []string{reasonTimeout, reasonDispatch, reasonCompose, reasonInterrupted}})
	stacks.Fields.Add(&core.TextField{Name: "last_error_message"})
	stacks.Fields.Add(&core.DateField{Name: "last_error_at"})
	stacks.Fields.Add(&core.TextField{Name: "last_error_commit"})
}

// newInterruptedTestApp is newConcurrencyTestApp with the stack fields the
// unchanged-compose skip and the boot recovery read and write.
func newInterruptedTestApp(t *testing.T) (*tests.TestApp, *Reconciler, string) {
	t.Helper()
	app, r, stackIDs, _ := newConcurrencyTestApp(t)
	stacks, err := app.FindCollectionByNameOrId("stacks")
	if err != nil {
		t.Fatal(err)
	}
	stacks.Fields.Add(&core.TextField{Name: "checksum"})
	stacks.Fields.Add(&core.TextField{Name: "desired_commit"})
	addLastErrorFields(stacks)
	if err := app.Save(stacks); err != nil {
		t.Fatalf("failed to extend stacks collection: %v", err)
	}

	dispatcher := newBlockingDispatcher(1)
	close(dispatcher.release) // deploys go straight through
	r.dispatcher = dispatcher
	postCheckInterval = time.Millisecond
	t.Cleanup(func() { postCheckInterval = 3 * time.Second })
	return app, r, stackIDs[0]
}

// deployOnce runs the stack's first reconcile, which deploys its revision.
func deployOnce(t *testing.T, app *tests.TestApp, r *Reconciler, stackID string) *core.Record {
	t.Helper()
	if err := r.ReconcileStack(context.Background(), stackID, "cron", 0); err != nil {
		t.Fatalf("first reconcile failed: %v", err)
	}
	stack, err := app.FindRecordById("stacks", stackID)
	if err != nil {
		t.Fatal(err)
	}
	if stack.GetString("deployed_checksum") == "" || stack.GetString("deployed_checksum") != stack.GetString("checksum") {
		t.Fatalf("first reconcile did not deploy: checksum=%q deployed_checksum=%q", stack.GetString("checksum"), stack.GetString("deployed_checksum"))
	}
	return stack
}

func reconcileUnchanged(t *testing.T, app *tests.TestApp, r *Reconciler, stackID string) *core.Record {
	t.Helper()
	if err := r.ReconcileStack(context.Background(), stackID, "cron", 0); err != nil {
		t.Fatalf("unchanged reconcile failed: %v", err)
	}
	stack, err := app.FindRecordById("stacks", stackID)
	if err != nil {
		t.Fatal(err)
	}
	return stack
}

// TestUnchangedComposeReconcileClearsBootInterruptedError reproduces the
// production state: a stack left "syncing" when the server restarted, turned
// into "error" by the boot recovery, then reconciled with nothing to deploy.
// It must end "active" with the interruption cleared, not "error" forever.
func TestUnchangedComposeReconcileClearsBootInterruptedError(t *testing.T) {
	requireCompose(t)
	app, r, stackID := newInterruptedTestApp(t)
	stack := deployOnce(t, app, r, stackID)

	stack.Set("status", "syncing")
	if err := app.Save(stack); err != nil {
		t.Fatal(err)
	}
	if err := RecoverOrphanState(app); err != nil {
		t.Fatalf("RecoverOrphanState: %v", err)
	}
	stack, err := app.FindRecordById("stacks", stackID)
	if err != nil {
		t.Fatal(err)
	}
	if got := stack.GetString("status"); got != "error" {
		t.Fatalf("status after boot recovery = %q, want error", got)
	}
	if got := stack.GetString("last_error_reason"); got != reasonInterrupted {
		t.Fatalf("last_error_reason after boot recovery = %q, want %q", got, reasonInterrupted)
	}

	stack = reconcileUnchanged(t, app, r, stackID)
	if got := stack.GetString("status"); got != "active" {
		t.Fatalf("status after unchanged reconcile = %q, want active", got)
	}
	for _, field := range []string{"last_error_reason", "last_error_category", "last_error_message", "last_error_at"} {
		if got := stack.GetString(field); got != "" {
			t.Errorf("%s = %q after unchanged reconcile, want it cleared", field, got)
		}
	}
}

// TestUnchangedComposeReconcileKeepsGenuineError: a real failure is not
// something a no-op reconcile can vouch for, so it is restored as it was.
func TestUnchangedComposeReconcileKeepsGenuineError(t *testing.T) {
	requireCompose(t)
	app, r, stackID := newInterruptedTestApp(t)
	stack := deployOnce(t, app, r, stackID)

	if err := r.markDeployFailure(stack, reasonCompose, "error", "docker compose up failed: exit status 1", "abc"); err != nil {
		t.Fatal(err)
	}

	stack = reconcileUnchanged(t, app, r, stackID)
	if got := stack.GetString("status"); got != "error" {
		t.Fatalf("status after unchanged reconcile = %q, want error", got)
	}
	if got := stack.GetString("last_error_reason"); got != reasonCompose {
		t.Errorf("last_error_reason = %q, want %q kept", got, reasonCompose)
	}
	if got := stack.GetString("last_error_message"); got == "" {
		t.Error("last_error_message was cleared for a genuine error")
	}
}

// TestUnchangedComposeReconcileKeepsInterruptedUndeployedRevision covers a
// restart during the deploy itself: the renderer had already stored the new
// revision's checksum, so the next render looks "unchanged" although that
// revision never reached the worker. That stack must stay in "error".
func TestUnchangedComposeReconcileKeepsInterruptedUndeployedRevision(t *testing.T) {
	requireCompose(t)
	app, r, stackID := newInterruptedTestApp(t)
	stack := deployOnce(t, app, r, stackID)

	stack.Set("deployed_checksum", "checksum-of-the-previous-revision")
	markStackInterrupted(stack)
	if err := app.Save(stack); err != nil {
		t.Fatal(err)
	}

	stack = reconcileUnchanged(t, app, r, stackID)
	if got := stack.GetString("status"); got != "error" {
		t.Fatalf("status after unchanged reconcile = %q, want error", got)
	}
	if got := stack.GetString("last_error_reason"); got != reasonInterrupted {
		t.Errorf("last_error_reason = %q, want %q kept", got, reasonInterrupted)
	}
}

func TestInterruptedWithRevisionDeployed(t *testing.T) {
	stacks := core.NewBaseCollection("stacks")
	stacks.Fields.Add(&core.TextField{Name: "checksum"})
	stacks.Fields.Add(&core.TextField{Name: "deployed_checksum"})
	stacks.Fields.Add(&core.TextField{Name: "last_error_reason"})

	cases := []struct {
		name               string
		reason             string
		checksum, deployed string
		want               bool
	}{
		{"interrupted and deployed", reasonInterrupted, "c1", "c1", true},
		{"interrupted before its revision deployed", reasonInterrupted, "c2", "c1", false},
		{"interrupted and never deployed", reasonInterrupted, "c1", "", false},
		{"deploy timeout", reasonTimeout, "c1", "c1", false},
		{"compose failure", reasonCompose, "c1", "c1", false},
		{"sync error without reason", "", "c1", "c1", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := core.NewRecord(stacks)
			rec.Set("last_error_reason", tc.reason)
			rec.Set("checksum", tc.checksum)
			rec.Set("deployed_checksum", tc.deployed)
			if got := interruptedWithRevisionDeployed(rec); got != tc.want {
				t.Fatalf("interruptedWithRevisionDeployed = %v, want %v", got, tc.want)
			}
		})
	}
}
