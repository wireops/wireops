package sync

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"slices"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/types"

	"github.com/wireops/wireops/internal/config"
)

type RetentionCounts struct {
	Candidates   int   `json:"candidates"`
	Protected    int   `json:"protected"`
	PayloadBytes int64 `json:"candidate_payload_bytes"`
	Removed      int   `json:"removed"`
}

type StackRetentionResult struct {
	ID         string          `json:"stack_id"`
	Name       string          `json:"stack_name"`
	Busy       bool            `json:"busy"`
	Failed     bool            `json:"failed"`
	Logs       RetentionCounts `json:"logs"`
	Revisions  RetentionCounts `json:"revisions"`
	Operations RetentionCounts `json:"deploy_operations"`
}

type RetentionReport struct {
	Policy config.StackRetention  `json:"policy"`
	Stacks []StackRetentionResult `json:"stacks"`
}

func (s *Scheduler) PreviewRetention(ctx context.Context) (RetentionReport, error) {
	return s.reconciler.stackRetention(ctx, config.GetStackRetention(), true)
}

func (s *Scheduler) RunStackRetention() {
	s.safeRun(s.rootCtx, "stack retention", func() error {
		policy := config.GetStackRetention()
		if policy.LogMode == config.RetentionOff && policy.RevisionMode == config.RetentionOff {
			return nil
		}
		report, err := s.reconciler.stackRetention(s.rootCtx, policy, false)
		if err != nil {
			return err
		}
		var logs, revisions, operations, removedLogs, removedRevisions, removedOperations, busy, failures int
		for _, stack := range report.Stacks {
			logs += stack.Logs.Candidates
			revisions += stack.Revisions.Candidates
			operations += stack.Operations.Candidates
			removedLogs += stack.Logs.Removed
			removedRevisions += stack.Revisions.Removed
			removedOperations += stack.Operations.Removed
			if stack.Busy {
				busy++
			}
			if stack.Failed {
				failures++
			}
		}
		log.Printf("[retention] logs mode=%s eligible=%d removed=%d revisions mode=%s eligible=%d removed=%d operations eligible=%d removed=%d busy_stacks=%d failed_stacks=%d",
			policy.LogMode, logs, removedLogs, policy.RevisionMode, revisions, removedRevisions, operations, removedOperations, busy, failures)
		return nil
	})
}

func (r *Reconciler) stackRetention(ctx context.Context, policy config.StackRetention, previewOnly bool) (RetentionReport, error) {
	report := RetentionReport{Policy: policy, Stacks: make([]StackRetentionResult, 0)}
	stacks, err := r.app.FindRecordsByFilter("stacks", "", "+name,+id", 0, 0)
	if err != nil {
		return report, err
	}
	now := time.Now().UTC()
	for _, stack := range stacks {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		result := r.retainStack(ctx, stack, now, policy, previewOnly)
		report.Stacks = append(report.Stacks, result)
	}
	return report, nil
}

func (r *Reconciler) retainStack(ctx context.Context, initial *core.Record, now time.Time, policy config.StackRetention, previewOnly bool) StackRetentionResult {
	result := StackRetentionResult{ID: initial.Id, Name: initial.GetString("name")}
	release, acquired := r.TryLockStack(initial.Id)
	if !acquired {
		result.Busy = true
		return result
	}
	defer release()
	stack, err := r.app.FindRecordById("stacks", initial.Id)
	if err != nil {
		result.Failed = !errors.Is(err, sql.ErrNoRows)
		return result
	}
	if stack.GetString("status") == "syncing" {
		result.Busy = true
		return result
	}

	var logErr, revisionErr, operationErr error
	if previewOnly || policy.LogMode != config.RetentionOff {
		apply := !previewOnly && policy.LogMode == config.RetentionApply
		result.Logs, logErr = retainSyncLogs(ctx, r.app, stack.Id, now, policy, apply)
		result.Operations, operationErr = retainDeployOperations(ctx, r.app, stack.Id, now, policy, apply)
	}
	if previewOnly || policy.RevisionMode != config.RetentionOff {
		result.Revisions, revisionErr = r.retainRevisions(ctx, stack, now, policy, !previewOnly && policy.RevisionMode == config.RetentionApply)
	}
	if err := errors.Join(logErr, revisionErr, operationErr); err != nil {
		log.Printf("[retention] stack=%s: %v", stack.Id, err)
		result.Failed = true
	}
	return result
}

type syncLogRetentionRow struct {
	ID      string         `db:"id"`
	Trigger string         `db:"trigger"`
	Status  string         `db:"status"`
	Updated types.DateTime `db:"updated"`
	Bytes   int64          `db:"payload_bytes"`
	Pending bool           `db:"has_pending"`
}

func retainSyncLogs(ctx context.Context, app core.App, stackID string, now time.Time, policy config.StackRetention, apply bool) (RetentionCounts, error) {
	var counts RetentionCounts
	var rows []syncLogRetentionRow
	if err := app.DB().NewQuery(`
		SELECT l.id, l.trigger, l.status, l.updated,
			COALESCE(length(CAST(l.output AS BLOB)), 0) + COALESCE((
				SELECT sum(length(CAST(p.detail AS BLOB))) FROM sync_log_phases p WHERE p.sync_log = l.id
			), 0) AS payload_bytes,
			EXISTS (
				SELECT 1 FROM stack_pending_reconciles q
				WHERE q.stack = l.stack AND (q.sync_log = l.id OR q.sync_log = '')
			) AS has_pending
		FROM sync_logs l
		WHERE l.stack = {:stack}
		ORDER BY l.created DESC, l.id DESC
	`).Bind(dbx.Params{"stack": stackID}).WithContext(ctx).All(&rows); err != nil {
		return counts, err
	}
	var candidates []syncLogRetentionRow
	var completed int
	var hasLatestFailure bool
	for _, row := range rows {
		var cutoff time.Time
		var protected bool
		switch {
		case row.Trigger == "queue" && (row.Status == "queued" || row.Status == "queue_resumed" || row.Status == "queue_superseded"):
			cutoff = now.AddDate(0, 0, -policy.QueueDays)
			protected = row.Pending
		case row.Status == "success" || row.Status == "noop" || row.Status == "error" || row.Status == "degraded":
			completed++
			protected = completed <= policy.KeepCompletedLogs
			cutoff = now.AddDate(0, 0, -policy.SuccessDays)
			if row.Status == "error" || row.Status == "degraded" {
				protected = protected || !hasLatestFailure
				hasLatestFailure = true
				cutoff = now.AddDate(0, 0, -policy.FailureDays)
			}
		default:
			protected = true
		}
		if protected || row.Updated.IsZero() || row.Updated.Time().After(cutoff) {
			counts.Protected++
			continue
		}
		counts.Candidates++
		counts.PayloadBytes += row.Bytes
		candidates = append(candidates, row)
	}
	if !apply || len(candidates) == 0 {
		return counts, nil
	}

	const batchSize = 200
	slices.Reverse(candidates)
	for batch := range slices.Chunk(candidates, batchSize) {
		var removed int
		err := app.RunInTransaction(func(tx core.App) error {
			for _, candidate := range batch {
				if err := ctx.Err(); err != nil {
					return err
				}
				row, err := tx.FindRecordById("sync_logs", candidate.ID)
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				if err != nil {
					return err
				}
				if row.GetString("status") != candidate.Status ||
					!row.GetDateTime("updated").Time().Equal(candidate.Updated.Time()) {
					continue
				}
				// PocketBase cascades the removal to sync_log_phases.
				if err := tx.Delete(row); err != nil {
					return fmt.Errorf("delete sync log %s: %w", row.Id, err)
				}
				removed++
			}
			return nil
		})
		if err != nil {
			return counts, err
		}
		counts.Removed += removed
	}
	return counts, nil
}
