package sync

import (
	"errors"
	"strings"
	"testing"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

type failedSyncLogReader struct{ core.App }

func (app failedSyncLogReader) FindRecordById(collection any, id string, filters ...func(*dbx.SelectQuery) error) (*core.Record, error) {
	if collection == "sync_logs" {
		return nil, errors.New("injected sync log read failure")
	}
	return app.App.FindRecordById(collection, id, filters...)
}

func TestFinishTrackedReconcileWithUnavailableSyncLog(t *testing.T) {
	app, stack := newReconcilerPhase1TestApp(t)
	logs, err := app.FindCollectionByNameOrId("sync_logs")
	if err != nil {
		t.Fatal(err)
	}
	collection := core.NewBaseCollection(DeployOperationsCollection)
	collection.Fields.Add(
		&core.RelationField{Name: "stack", CollectionId: stack.Collection().Id, MaxSelect: 1},
		&core.RelationField{Name: "sync_log", CollectionId: logs.Id, MaxSelect: 1},
		&core.TextField{Name: "state"},
		&core.TextField{Name: "error"},
		&core.DateField{Name: "finished_at"},
	)
	if err := app.Save(collection); err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		name   string
		remove bool
	}{
		{name: "read_failed"},
		{name: "relation_removed", remove: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := &Reconciler{app: app}
			entry, err := r.createSyncLog(stack.Id, "manual", "commit", "deploy")
			if err != nil {
				t.Fatal(err)
			}
			if err := r.updateSyncLog(entry.Id, "success", "", 0); err != nil {
				t.Fatal(err)
			}
			op := core.NewRecord(collection)
			op.Set("stack", stack.Id)
			op.Set("sync_log", entry.Id)
			op.Set("state", "running")
			if err := app.Save(op); err != nil {
				t.Fatal(err)
			}
			wantLog := entry.Id
			if test.remove {
				if err := app.Delete(entry); err != nil {
					t.Fatal(err)
				}
				wantLog = ""
			} else {
				r.app = failedSyncLogReader{app}
			}

			if err := r.finishTrackedReconcile(op, nil); err != nil {
				t.Fatal(err)
			}
			saved, err := app.FindRecordById(DeployOperationsCollection, op.Id)
			if err != nil {
				t.Fatal(err)
			}
			if saved.GetString("state") != "error" || !strings.Contains(saved.GetString("error"), "sync log") ||
				saved.GetString("sync_log") != wantLog || saved.GetDateTime("finished_at").IsZero() {
				t.Fatalf("unavailable sync log was not reported as a terminal error: %v", saved.PublicExport())
			}
		})
	}
}
