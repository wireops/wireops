package sync

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/types"

	"github.com/wireops/wireops/internal/config"
)

func TestStackRetentionPreviewAndApply(t *testing.T) {
	app, stack := newReconcilerPhase1TestApp(t)
	dir := t.TempDir()
	renderer := NewRenderer(app)
	renderer.stackStorage = dir
	r := &Reconciler{app: app, renderer: renderer}
	revisions := core.NewBaseCollection("stack_revisions")
	revisions.Fields.Add(&core.RelationField{Name: "stack", CollectionId: stack.Collection().Id, MaxSelect: 1})
	revisions.Fields.Add(&core.NumberField{Name: "version"})
	for _, name := range []string{"commit_sha", "checksum", "compose_path"} {
		revisions.Fields.Add(&core.TextField{Name: name})
	}
	revisions.Fields.Add(&core.AutodateField{Name: "created", OnCreate: true})
	revisions.Fields.Add(&core.AutodateField{Name: "updated", OnCreate: true, OnUpdate: true})
	if err := app.Save(revisions); err != nil {
		t.Fatal(err)
	}
	operations := core.NewBaseCollection(DeployOperationsCollection)
	operations.Fields.Add(
		&core.RelationField{Name: "stack", CollectionId: stack.Collection().Id, MaxSelect: 1},
		&core.TextField{Name: "state"},
		&core.DateField{Name: "queued_at"},
		&core.DateField{Name: "finished_at"},
		&core.TextField{Name: "error"},
		&core.JSONField{Name: "health"},
		&core.JSONField{Name: "image_digests"},
	)
	if err := app.Save(operations); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	policy := config.StackRetention{
		LogMode: config.RetentionApply, SuccessDays: 30, FailureDays: 90, QueueDays: 7, KeepCompletedLogs: 1,
		RevisionMode: config.RetentionApply, RevisionDays: 30, KeepRevisions: 2,
	}

	ageRecord := func(table, id string, days int) {
		t.Helper()
		at := types.NowDateTime().AddDate(0, 0, -days)
		if _, err := app.DB().Update(table, dbx.Params{"created": at, "updated": at}, dbx.HashExp{"id": id}).Execute(); err != nil {
			t.Fatal(err)
		}
	}
	makeLog := func(trigger, status string, days int) string {
		t.Helper()
		entry, err := r.createSyncLog(stack.Id, trigger, "123", "retention test")
		if err != nil {
			t.Fatal(err)
		}
		if err := r.updateSyncLog(entry.Id, status, "output", 0); err != nil {
			t.Fatal(err)
		}
		ageRecord("sync_logs", entry.Id, days)
		return entry.Id
	}
	olderSuccess := makeLog("manual", "success", 40)
	lastSuccess := makeLog("cron", "noop", 35)
	olderError := makeLog("manual", "error", 120)
	lastError := makeLog("manual", "degraded", 100)
	waiting := makeLog("manual", "waiting_jobs", 120)
	legacyQueue := makeLog("queue", "queued", 8)
	resumedQueue := makeLog("queue", "queue_resumed", 8)
	const extraLogs = 205
	for range extraLogs {
		makeLog("cron", "noop", 60)
	}
	if err := r.queuePendingReconcile(stack.Id, "manual", "123"); err != nil {
		t.Fatal(err)
	}
	pending, err := pendingReconciles(app, stack.Id)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending=%d err=%v", len(pending), err)
	}
	activeQueue := pending[0].GetString("sync_log")
	if activeQueue == "" {
		t.Fatal("pending record is missing its queue log link")
	}
	ageRecord("sync_logs", activeQueue, 8)
	phase := newPhaseTracker(app, olderSuccess)
	if err := phase.start("git_fetch"); err != nil {
		t.Fatal(err)
	}

	if err := os.Mkdir(filepath.Join(dir, stack.Id), 0o700); err != nil {
		t.Fatal(err)
	}
	for version := 1; version <= 6; version++ {
		filename := renderer.GetRevisionFilePath(stack.Id, version)
		if err := os.WriteFile(filename, []byte("compose"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := renderer.createRevisionRecord(stack.Id, version, "123", "checksum", filename); err != nil {
			t.Fatal(err)
		}
		revision, err := app.FindFirstRecordByFilter("stack_revisions", "stack = {:stack} && version = {:version}", dbx.Params{"stack": stack.Id, "version": version})
		if err != nil {
			t.Fatal(err)
		}
		if version != 3 {
			ageRecord("stack_revisions", revision.Id, 40)
		}
	}
	stack.Set("current_version", 2)
	stack.Set("deployed_version", 1)
	if err := app.Save(stack); err != nil {
		t.Fatal(err)
	}

	makeOperation := func(state string, days int) string {
		t.Helper()
		record := core.NewRecord(operations)
		record.Set("stack", stack.Id)
		record.Set("state", state)
		record.Set("queued_at", now.AddDate(0, 0, -days))
		if state != "running" {
			record.Set("finished_at", now.AddDate(0, 0, -days))
		}
		if err := app.Save(record); err != nil {
			t.Fatal(err)
		}
		return record.Id
	}
	oldOp := makeOperation("success", 60)
	newOp := makeOperation("noop", 1)
	runningOp := makeOperation("running", 120)

	preview := r.retainStack(t.Context(), stack, now, policy, true)
	if preview.Failed || preview.Logs.Candidates != 4+extraLogs || preview.Logs.Removed != 0 ||
		preview.Revisions.Candidates != 1 || preview.Revisions.Removed != 0 ||
		preview.Operations.Candidates != 1 || preview.Operations.Removed != 0 {
		t.Fatalf("unexpected preview: %+v", preview)
	}
	release, ok := r.TryLockStack(stack.Id)
	if !ok {
		t.Fatal("expected to acquire the idle stack lock")
	}
	busy := r.retainStack(t.Context(), stack, now, policy, false)
	release()
	if !busy.Busy || busy.Logs.Removed != 0 || busy.Revisions.Removed != 0 {
		t.Fatalf("cleanup did not skip an in-flight stack: %+v", busy)
	}
	res := r.retainStack(t.Context(), stack, now, policy, false)
	if res.Failed || res.Logs.Removed != 4+extraLogs || res.Revisions.Removed != 1 {
		t.Fatalf("unexpected cleanup: %+v", res)
	}
	if _, err := app.FindRecordById(DeployOperationsCollection, oldOp); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expired operation still exists: %v", err)
	}
	for _, id := range []string{newOp, runningOp} {
		if _, err := app.FindRecordById(DeployOperationsCollection, id); err != nil {
			t.Fatalf("recent or active operation was removed: %v", err)
		}
	}
	for _, id := range []string{olderSuccess, olderError, legacyQueue, resumedQueue} {
		if _, err := app.FindRecordById("sync_logs", id); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("log %s was not removed: %v", id, err)
		}
	}
	for _, id := range []string{lastSuccess, lastError, waiting, activeQueue} {
		if _, err := app.FindRecordById("sync_logs", id); err != nil {
			t.Fatalf("protected log %s was removed: %v", id, err)
		}
	}
	if _, err := app.FindFirstRecordByData("sync_log_phases", "sync_log", olderSuccess); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("phases did not cascade: %v", err)
	}
	if _, err := os.Stat(renderer.GetRevisionFilePath(stack.Id, 4)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old revision YAML was not removed: %v", err)
	}
	if _, err := app.FindFirstRecordByData("stack_revisions", "version", 4); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("old revision record was not removed: %v", err)
	}
	for _, v := range []int{1, 2, 3, 5, 6} {
		if _, err := os.Stat(renderer.GetRevisionFilePath(stack.Id, v)); err != nil {
			t.Fatalf("protected revision %d was removed: %v", v, err)
		}
	}
}

func TestRevisionRetentionRecoversInterruptedDeletion(t *testing.T) {
	app, stack := newReconcilerPhase1TestApp(t)
	renderer := NewRenderer(app)
	renderer.stackStorage = t.TempDir()
	scheduler := &Scheduler{reconciler: &Reconciler{app: app, renderer: renderer}}
	revisions := core.NewBaseCollection("stack_revisions")
	revisions.Fields.Add(&core.RelationField{Name: "stack", CollectionId: stack.Collection().Id, MaxSelect: 1})
	revisions.Fields.Add(&core.NumberField{Name: "version"})
	if err := app.Save(revisions); err != nil {
		t.Fatal(err)
	}
	revision := core.NewRecord(revisions)
	revision.Set("stack", stack.Id)
	revision.Set("version", 1)
	if err := app.Save(revision); err != nil {
		t.Fatal(err)
	}
	stack.Set("current_version", 3)
	if err := app.Save(stack); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(renderer.stackStorage, stack.Id)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, version := range []int{1, 2, 3} {
		name := fmt.Sprintf("v%d.yml%s", version, revisionPruneSuffix)
		if err := os.WriteFile(filepath.Join(dir, name), []byte("compose"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("STACK_REVISION_RETENTION_MODE", "off")
	if err := scheduler.RecoverStagedRevisions(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"v1.yml", "v3.yml"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "v2.yml"+revisionPruneSuffix)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("committed revision file was not cleared: %v", err)
	}
}
