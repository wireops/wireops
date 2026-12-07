package sync

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"sync/atomic"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"

	"github.com/wireops/wireops/internal/contextutil"
)

const DeployOperationsCollection = "deploy_operations"

var errExpectedCommitMismatch = errors.New("expected commit differs from the Git checkout")

// activeReconcile tracks the exact log produced under the stack lock. Busy
// requests can read its IDs without mistaking an older log for the active one.
type activeReconcile struct {
	operation   *core.Record
	operationID string
	syncLogID   atomic.Pointer[string]
}

func (s *Scheduler) EnqueueDeployOperation(stackID, actorID, expectedCommit string) (string, error) {
	collection, err := s.app.FindCollectionByNameOrId(DeployOperationsCollection)
	if err != nil {
		return "", err
	}
	operation := core.NewRecord(collection)
	operation.Set("stack", stackID)
	operation.Set("trigger", "manual")
	operation.Set("requested_by", actorID)
	operation.Set("expected_commit", expectedCommit)
	operation.Set("state", "queued")
	operation.Set("queued_at", time.Now().UTC())
	if err := s.app.Save(operation); err != nil {
		return "", err
	}

	id := operation.Id
	ctx := contextutil.WithUserID(s.rootCtx, actorID)
	go func() {
		// Covers cancellation before safeRun enters the reconcile and panics
		// before execution can write a terminal result.
		defer func() {
			if operation.GetString("state") == "queued" || operation.GetString("state") == "running" {
				_ = finishDeployOperation(s.app, operation, "error", "Synchronization interrupted before its result could be recorded.")
			}
		}()
		s.safeRun(ctx, fmt.Sprintf("deploy operation %s", id), func() error {
			select {
			case s.syncSemaphore <- struct{}{}:
				defer func() { <-s.syncSemaphore }()
			case <-ctx.Done():
				return ctx.Err()
			}
			return s.reconciler.reconcile(ctx, stackID, "manual", 0, operation)
		})
	}()
	return id, nil
}

func finishDeployOperation(app core.App, op *core.Record, state, message string) error {
	op.Set("state", state)
	op.Set("error", stringLimit(message, 2048))
	op.Set("finished_at", time.Now().UTC())
	// Retry the same terminal result after a transient write failure, even
	// when the caller already changed the state on this in-memory record.
	var err error
	for _, delay := range []time.Duration{0, 50 * time.Millisecond, 100 * time.Millisecond} {
		if delay > 0 {
			time.Sleep(delay)
		}
		if err = app.Save(op); err == nil {
			return nil
		}
	}
	log.Printf("[deploy operations] persist terminal state for %s: %v", op.Id, err)
	return err
}

func stringLimit(value string, max int) string {
	n := 0
	for i := range value {
		if n == max {
			return value[:i]
		}
		n++
	}
	return value
}

func (r *Reconciler) finishTrackedReconcile(op *core.Record, runErr error) error {
	var state, message string
	if stack, err := r.app.FindRecordById("stacks", op.GetString("stack")); err == nil {
		op.Set("deployed_version", stack.GetInt("deployed_version"))
		op.Set("deployed_commit", stack.GetString("deployed_commit"))
		op.Set("stack_status", stack.GetString("status"))
	}
	switch {
	case errors.Is(runErr, errExpectedCommitMismatch):
		state, message = "commit_mismatch", runErr.Error()
	case runErr != nil:
		state, message = "error", runErr.Error()
	}

	if id := op.GetString("sync_log"); id != "" {
		record, err := r.app.FindRecordById("sync_logs", id)
		if err != nil {
			log.Printf("[deploy operations] read sync log %s for %s: %v", id, op.Id, err)
			if errors.Is(err, sql.ErrNoRows) {
				// The operation must still be saved if the relation was removed.
				op.Set("sync_log", "")
			}
		} else {
			switch status := record.GetString("status"); status {
			case "running", "waiting_jobs":
				if state == "" {
					state, message = "error", "Synchronization ended before its result could be recorded."
				}
				if err := r.updateSyncLog(id, "error", truncateOutput(record.GetString("output")+"\n\n"+message), int64(record.GetInt("duration_ms"))); err != nil {
					log.Printf("[deploy operations] finalize sync log %s: %v", id, err)
				}
			case "success", "degraded", "noop", "error":
				if state == "" {
					state = status
					if state == "error" || state == "degraded" {
						message = "The post-deploy check reported unhealthy services. See the linked sync log."
					}
				}
			}
		}
		if state == "" {
			state, message = "error", "Could not verify the deployment result from the linked sync log."
		}
	}
	if state == "" {
		state = "noop"
	}
	return finishDeployOperation(r.app, op, state, message)
}

func observeDeployCommit(op *core.Record, sha string) error {
	if op == nil {
		return nil
	}
	op.Set("observed_commit", sha)
	if expected := op.GetString("expected_commit"); expected != "" && expected != sha {
		return errExpectedCommitMismatch
	}
	return nil
}

func recordDeployHealth(op *core.Record, check postCheckResult) {
	if op == nil {
		return
	}
	if check.ImageDigests != nil {
		op.Set("image_digests", check.ImageDigests)
	}
	health := map[string]any{"state": "unknown", "reason": check.Detail, "observed_at": nil}
	if check.HealthState != "" && !check.ObservedAt.IsZero() {
		health["state"] = check.HealthState
		health["observed_at"] = check.ObservedAt
		delete(health, "reason")
	}
	op.Set("health", health)
}

func recoverDeployOperations(app core.App) error {
	operations, err := app.FindAllRecords(DeployOperationsCollection, dbx.In("state", "queued", "running"))
	if err != nil {
		return err
	}
	var recoveryErr error
	for _, op := range operations {
		if err := finishDeployOperation(app, op, "error", interruptedSyncMessage+" The deployment result is unknown."); err != nil {
			recoveryErr = errors.Join(recoveryErr, err)
		}
	}
	return recoveryErr
}
