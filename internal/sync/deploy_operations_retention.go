package sync

import (
	"context"
	"slices"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/types"

	"github.com/wireops/wireops/internal/config"
)

func retainDeployOperations(ctx context.Context, app core.App, stackID string, now time.Time, policy config.StackRetention, apply bool) (RetentionCounts, error) {
	var counts RetentionCounts
	var rows []struct {
		ID       string         `db:"id"`
		State    string         `db:"state"`
		Finished types.DateTime `db:"finished_at"`
		Bytes    int64          `db:"payload_bytes"`
	}
	if err := app.DB().NewQuery(`
		SELECT id, state, finished_at,
		       COALESCE(length(CAST(error AS BLOB)), 0) + COALESCE(length(CAST(health AS BLOB)), 0) +
		       COALESCE(length(CAST(image_digests AS BLOB)), 0) AS payload_bytes
		FROM deploy_operations
		WHERE stack = {:stack}
		ORDER BY queued_at DESC, id DESC
	`).Bind(dbx.Params{"stack": stackID}).WithContext(ctx).All(&rows); err != nil {
		return counts, err
	}
	completed := 0
	hasLatestFailure := false
	var candidates []string
	for _, row := range rows {
		if row.Finished.IsZero() || row.State == "queued" || row.State == "running" {
			counts.Protected++
			continue
		}
		completed++
		protected := completed <= policy.KeepCompletedLogs
		days := policy.SuccessDays
		switch row.State {
		case "error", "degraded", "commit_mismatch":
			days = policy.FailureDays
			protected = protected || !hasLatestFailure
			hasLatestFailure = true
		case "busy":
			days = policy.QueueDays
		}
		if protected || row.Finished.Time().After(now.AddDate(0, 0, -days)) {
			counts.Protected++
			continue
		}
		counts.Candidates++
		counts.PayloadBytes += row.Bytes
		candidates = append(candidates, row.ID)
	}
	if !apply {
		return counts, nil
	}
	for batch := range slices.Chunk(candidates, 200) {
		if err := ctx.Err(); err != nil {
			return counts, err
		}
		var removed int
		if err := app.RunInTransaction(func(tx core.App) error {
			for _, id := range batch {
				record, err := tx.FindRecordById(DeployOperationsCollection, id)
				if err != nil {
					return err
				}
				if state := record.GetString("state"); state == "queued" || state == "running" {
					continue
				}
				if err := tx.Delete(record); err != nil {
					return err
				}
				removed++
			}
			return nil
		}); err != nil {
			return counts, err
		}
		counts.Removed += removed
	}
	return counts, nil
}
