package sync

import (
	"log"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

const interruptedSyncMessage = "Synchronization interrupted: server restarted during execution."

// markStackInterrupted sets a stack that was mid-reconcile when the server
// stopped to "error" with last_error_reason "interrupted". Nothing failed: the
// reconcile simply never finished, so its outcome is unknown. The reason is
// what lets restoreStatusAfterSkip return such a stack to "active" once a
// reconcile finds nothing left to deploy, where a genuine error is restored
// as it is. Category "sync" covers the whole reconcile, since boot cannot
// tell which phase was running.
func markStackInterrupted(stack *core.Record) {
	stack.Set("status", "error")
	stack.Set("last_error_category", "sync")
	stack.Set("last_error_reason", reasonInterrupted)
	stack.Set("last_error_message", interruptedSyncMessage)
	stack.Set("last_error_at", time.Now().UTC().Format(time.RFC3339))
	stack.Set("last_error_commit", "")
}

// RecoverOrphanState finds and updates any records stuck in transitional states
// (e.g. running, syncing, pending) due to an abrupt server shutdown/restart.
func RecoverOrphanState(app core.App) error {
	log.Println("[boot] starting orphan state recovery...")

	// 1. Recover stuck sync_logs (status: "running" -> "error")
	syncLogs, err := app.FindAllRecords("sync_logs", dbx.HashExp{"status": "running"})
	if err != nil {
		log.Printf("[boot] warning: failed to query running sync logs: %v", err)
	} else {
		for _, rec := range syncLogs {
			rec.Set("status", "error")
			rec.Set("output", interruptedSyncMessage)
			rec.Set("duration_ms", 0)
			if err := app.Save(rec); err != nil {
				log.Printf("[boot] failed to update sync log %s: %v", rec.Id, err)
			} else {
				log.Printf("[boot] recovered stuck sync log %s to error status", rec.Id)
			}
		}
	}

	// 2. Recover stuck stacks (status: "syncing" -> "error", marked as
	// interrupted so a later no-op reconcile can tell it from a real failure)
	stacks, err := app.FindAllRecords("stacks", dbx.HashExp{"status": "syncing"})
	if err != nil {
		log.Printf("[boot] warning: failed to query syncing stacks: %v", err)
	} else {
		for _, rec := range stacks {
			markStackInterrupted(rec)
			if err := app.Save(rec); err != nil {
				log.Printf("[boot] failed to update stack %s: %v", rec.Id, err)
			} else {
				log.Printf("[boot] recovered stuck stack %s to error status", rec.Id)
			}
		}
	}

	// 3. Recover stuck job_runs in "pending" status (status: "pending" -> "error")
	// (Note: "running" job runs are handled when workers reconnect)
	jobRuns, err := app.FindAllRecords("job_runs", dbx.HashExp{"status": "pending"})
	if err != nil {
		log.Printf("[boot] warning: failed to query pending job runs: %v", err)
	} else {
		for _, rec := range jobRuns {
			rec.Set("status", "error")
			rec.Set("output", "Execution canceled: server restarted before dispatch.")
			rec.Set("duration_ms", 0)
			if err := app.Save(rec); err != nil {
				log.Printf("[boot] failed to update pending job run %s: %v", rec.Id, err)
			} else {
				log.Printf("[boot] recovered pending job run %s to error status", rec.Id)
			}
		}
	}

	// 4. Recover stuck worker_commands (status: "dispatched" or "acked" -> "error")
	workerCommands, err := app.FindAllRecords("worker_commands", dbx.In("status", "dispatched", "acked"))
	if err != nil {
		log.Printf("[boot] warning: failed to query stuck worker commands: %v", err)
	} else {
		for _, rec := range workerCommands {
			rec.Set("status", "error")
			rec.Set("result", map[string]string{"error": "Command interrupted: server restarted during dispatch."})
			if err := app.Save(rec); err != nil {
				log.Printf("[boot] failed to update worker command %s: %v", rec.Id, err)
			} else {
				log.Printf("[boot] recovered stuck worker command %s to error status", rec.Id)
			}
		}
	}

	if err := recoverDeployOperations(app); err != nil {
		log.Printf("[boot] failed to recover deploy operations: %v", err)
	}

	log.Println("[boot] orphan state recovery complete.")
	return nil
}
