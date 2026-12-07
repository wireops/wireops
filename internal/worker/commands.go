package worker

import (
	"context"
	"fmt"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/types"

	"github.com/wireops/wireops/internal/contextutil"
)

// LogCommandDispatch saves delivery metadata. The dispatch envelope stays in
// memory for reconnect replay and may contain credentials.
func (s *Service) LogCommandDispatch(ctx context.Context, workerID, commandID, idempotencyKey, messageID, commandType string) (*core.Record, error) {
	if idempotencyKey == "" {
		idempotencyKey = commandID
	}
	collection, err := s.app.FindCollectionByNameOrId("worker_commands")
	if err != nil {
		return nil, fmt.Errorf("LogCommandDispatch: find collection failed: %w", err)
	}

	var record *core.Record
	attemptCount := 1
	records, err := s.app.FindAllRecords("worker_commands", dbx.HashExp{"command_id": commandID})
	if err == nil && len(records) > 0 {
		record = records[0]
		attemptCount = int(record.GetFloat("attempt_count")) + 1
	} else {
		record = core.NewRecord(collection)
		record.Set("command_id", commandID)
	}

	record.Set("worker", workerID)
	record.Set("command_type", commandType)
	record.Set("status", "dispatched")
	record.Set("idempotency_key", idempotencyKey)
	record.Set("message_id", messageID)
	record.Set("attempt_count", attemptCount)
	record.Set("next_attempt_at", nil)
	record.Set("expires_at", time.Now().AddDate(0, 0, 7)) // TTL: 7 days
	record.Set("duration_ms", 0)

	if ctx != nil {
		if userID := contextutil.GetUserID(ctx); userID != "" {
			record.Set("created_by", userID)
		}
	}

	record.Set("payload", nil)
	record.Set("result", nil)

	if err := s.app.Save(record); err != nil {
		return nil, fmt.Errorf("LogCommandDispatch: save failed: %w", err)
	}

	return record, nil
}

// LogCommandQueued records a dispatch waiting for the worker to reconnect.
func (s *Service) LogCommandQueued(ctx context.Context, workerID, commandID, idempotencyKey, commandType string, nextAttemptAt time.Time) (*core.Record, error) {
	collection, err := s.app.FindCollectionByNameOrId("worker_commands")
	if err != nil {
		return nil, fmt.Errorf("LogCommandQueued: find collection failed: %w", err)
	}

	if idempotencyKey == "" {
		idempotencyKey = commandID
	}

	var record *core.Record
	records, err := s.app.FindAllRecords("worker_commands", dbx.HashExp{"command_id": commandID})
	if err != nil {
		return nil, fmt.Errorf("LogCommandQueued: find record failed: %w", err)
	}
	if len(records) > 0 {
		record = records[0]
	} else {
		record = core.NewRecord(collection)
		record.Set("command_id", commandID)
		record.Set("attempt_count", 0)
	}

	record.Set("worker", workerID)
	record.Set("command_type", commandType)
	record.Set("status", "queued")
	record.Set("idempotency_key", idempotencyKey)
	record.Set("next_attempt_at", nextAttemptAt)
	record.Set("expires_at", time.Now().AddDate(0, 0, 7))

	if ctx != nil {
		if userID := contextutil.GetUserID(ctx); userID != "" {
			record.Set("created_by", userID)
		}
	}

	record.Set("payload", nil)
	record.Set("result", nil)

	if err := s.app.Save(record); err != nil {
		return nil, fmt.Errorf("LogCommandQueued: save failed: %w", err)
	}

	return record, nil
}

// LogCommandAck marks the command matching the given messageID as 'acked',
// meaning the worker has received the envelope and is about to execute it.
// It is a no-op (not an error) if the message is unknown or the command
// already reached a terminal state, since acks can race with results.
func (s *Service) LogCommandAck(messageID string) error {
	if messageID == "" {
		return nil
	}
	records, err := s.app.FindAllRecords("worker_commands", dbx.HashExp{"message_id": messageID})
	if err != nil {
		return err
	}
	if len(records) == 0 {
		return nil
	}

	record := records[0]
	switch record.GetString("status") {
	case "success", "error", "timed_out", "cancelled":
		return nil
	}
	record.Set("status", "acked")
	// acked_at is a durable timestamp, unlike the "acked" status value which
	// gets overwritten once the command reaches a terminal state — needed to
	// compute the deploy timeline's worker_ack phase duration after the
	// command has already finished.
	record.Set("acked_at", time.Now())
	return s.app.Save(record)
}

// LogCommandFinish records execution metadata. The result is delivered to the
// caller in memory and can contain private container output.
func (s *Service) LogCommandFinish(commandID string, status string, durationMs int64) error {
	records, err := s.app.FindAllRecords("worker_commands", dbx.HashExp{"command_id": commandID})
	if err != nil || len(records) == 0 {
		return fmt.Errorf("LogCommandFinish: command %s not found", commandID)
	}

	record := records[0]
	record.Set("status", status)
	record.Set("duration_ms", durationMs)
	record.Set("next_attempt_at", nil)
	record.Set("result", nil)

	return s.app.Save(record)
}

// PendingCommandsForWorker returns worker_commands rows for the given worker
// that have not yet reached a terminal state, ordered oldest first so replay
// on reconnect preserves the original dispatch order.
func (s *Service) PendingCommandsForWorker(workerID string) ([]*core.Record, error) {
	return s.app.FindRecordsByFilter(
		"worker_commands",
		"worker = {:worker} && (status = 'queued' || status = 'dispatched' || status = 'acked')",
		"+created",
		0,
		0,
		dbx.Params{"worker": workerID},
	)
}

// PurgeExpiredCommands bounds write transactions while draining the backlog.
func (s *Service) PurgeExpiredCommands(ctx context.Context) error {
	const batchSize = 2000
	const maxBatches = 10
	now := types.NowDateTime()
	for range maxBatches {
		result, err := s.app.DB().NewQuery(`
			DELETE FROM worker_commands WHERE id IN (
				SELECT id FROM worker_commands
				WHERE status IN ('success', 'error', 'timed_out', 'cancelled')
				  AND expires_at != '' AND expires_at <= {:now}
				ORDER BY expires_at LIMIT {:limit}
			)`).Bind(dbx.Params{"now": now, "limit": batchSize}).WithContext(ctx).Execute()
		if err != nil {
			return err
		}
		if count, err := result.RowsAffected(); err != nil || count < batchSize {
			return err
		}
	}
	return nil
}
