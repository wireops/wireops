package sync

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

var errReconcileDeferred = errors.New("reconcile deferred while worker is offline")

func pendingReconciles(app core.App, stackID string) ([]*core.Record, error) {
	return app.FindRecordsByFilter("stack_pending_reconciles", "stack = {:stack}", "-created,-id", 0, 0, dbx.Params{"stack": stackID})
}

// Call under the stack lock. The queue record and its log must agree even
// when a write fails or the server restarts.
func (r *Reconciler) queuePendingReconcile(stackID, trigger, commitSHA string) error {
	return r.app.RunInTransaction(func(tx core.App) error {
		existing, err := pendingReconciles(tx, stackID)
		if err != nil {
			return err
		}
		if len(existing) == 1 && existing[0].GetString("trigger") == trigger && existing[0].GetString("commit_sha") == commitSHA {
			return nil
		}
		for _, record := range existing {
			if err := closePendingReconcile(tx, record, "queue_superseded", "Superseded by a newer pending reconcile."); err != nil {
				return err
			}
		}

		logs, err := tx.FindCollectionByNameOrId("sync_logs")
		if err != nil {
			return err
		}
		entry := core.NewRecord(logs)
		entry.Set("stack", stackID)
		entry.Set("trigger", "queue")
		entry.Set("status", "queued")
		entry.Set("commit_sha", commitSHA)
		entry.Set("commit_message", "Added to offline queue (original trigger: "+trigger+")")
		entry.Set("output", "Worker is offline. Sync will proceed when worker reconnects.")
		if err := tx.Save(entry); err != nil {
			return err
		}

		col, err := tx.FindCollectionByNameOrId("stack_pending_reconciles")
		if err != nil {
			return err
		}
		record := core.NewRecord(col)
		record.Set("stack", stackID)
		record.Set("trigger", trigger)
		record.Set("commit_sha", commitSHA)
		record.Set("sync_log", entry.Id)
		return tx.Save(record)
	})
}

func (r *Reconciler) replayPendingReconcile(ctx context.Context, stackID, workerID string, queueTotal int) error {
	release, acquired := r.TryLockStack(stackID)
	if !acquired {
		return nil
	}
	defer release()

	stack, err := r.app.FindRecordById("stacks", stackID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if stack.GetString("worker") != workerID || stack.GetString("status") == "paused" ||
		r.dispatcher == nil || !r.dispatcher.IsConnected(workerID) {
		return nil
	}
	pending, err := pendingReconciles(r.app, stackID)
	if err != nil || len(pending) == 0 {
		return err
	}
	trigger := pending[0].GetString("trigger")
	if trigger == "cron" && stack.GetBool("secret_error") {
		return nil
	}

	reconcileErr := r.reconcileStackLocked(ctx, stackID, trigger, queueTotal, nil)
	if errors.Is(reconcileErr, errReconcileDeferred) || ctx.Err() != nil || !r.dispatcher.IsConnected(workerID) {
		// Keep the intent on shutdown or another disconnect. A later
		// reconcile can retry safely using the regular checksum gate.
		if errors.Is(reconcileErr, errReconcileDeferred) {
			return nil
		}
		return reconcileErr
	}
	closeErr := r.app.RunInTransaction(func(tx core.App) error {
		if err := closePendingReconcile(tx, pending[0], "queue_resumed", "Pending reconcile resumed. See the execution log for its outcome."); err != nil {
			return err
		}
		for _, record := range pending[1:] {
			if err := closePendingReconcile(tx, record, "queue_superseded", "Superseded by a newer pending reconcile."); err != nil {
				return err
			}
		}
		return nil
	})
	return errors.Join(reconcileErr, closeErr)
}

func closePendingReconcile(app core.App, record *core.Record, status, message string) error {
	if id := record.GetString("sync_log"); id != "" {
		entry, err := app.FindRecordById("sync_logs", id)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read queue log: %w", err)
		}
		if entry != nil && entry.GetString("stack") == record.GetString("stack") &&
			entry.GetString("commit_sha") == record.GetString("commit_sha") &&
			entry.GetString("trigger") == "queue" && entry.GetString("status") == "queued" {
			entry.Set("status", status)
			entry.Set("output", entry.GetString("output")+"\n"+message)
			if err := app.Save(entry); err != nil {
				return fmt.Errorf("close queue log: %w", err)
			}
		}
	}
	return app.Delete(record)
}
