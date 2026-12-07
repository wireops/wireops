package spool

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const quarantineDateLayout = "20060102150405"

type RetentionStats struct {
	Pending           int
	OldestPending     time.Time
	Quarantined       int
	QuarantineRemoved int
}

// SweepRetention removes only files this worker placed in quarantine and
// reports the age of still-deliverable messages without decrypting them.
func (s *Store) SweepRetention(now time.Time, quarantineDays int) (RetentionStats, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var stats RetentionStats
	var errs []error
	pending, err := os.ReadDir(s.pendingDir)
	if err != nil && !os.IsNotExist(err) {
		errs = append(errs, err)
	}
	for _, entry := range pending {
		id, isJSON := strings.CutSuffix(entry.Name(), ".json")
		if !isJSON || !entry.Type().IsRegular() {
			continue
		}
		record, _, err := s.readRecord(id)
		if err != nil {
			// Replay owns the decision to quarantine an unreadable envelope.
			continue
		}
		stats.Pending++
		if !record.CreatedAt.IsZero() && (stats.OldestPending.IsZero() || record.CreatedAt.Before(stats.OldestPending)) {
			stats.OldestPending = record.CreatedAt
		}
	}

	quarantine, err := os.ReadDir(s.quarantineDir)
	if err != nil && !os.IsNotExist(err) {
		errs = append(errs, err)
	}
	cutoff := now.UTC().AddDate(0, 0, -quarantineDays)
	const batchSize = 200
	for _, entry := range quarantine {
		base, isJSON := strings.CutSuffix(entry.Name(), ".json")
		if !isJSON || !entry.Type().IsRegular() {
			continue
		}
		stats.Quarantined++
		at := strings.LastIndexByte(base, '-')
		if at <= 0 || quarantineDays <= 0 || stats.QuarantineRemoved >= batchSize {
			continue
		}
		quarantinedAt, err := time.Parse(quarantineDateLayout, base[at+1:])
		if err != nil || quarantinedAt.After(cutoff) {
			continue
		}
		if err := os.Remove(filepath.Join(s.quarantineDir, entry.Name())); err != nil {
			if !os.IsNotExist(err) {
				errs = append(errs, err)
			}
			continue
		}
		stats.QuarantineRemoved++
		stats.Quarantined--
	}
	return stats, errors.Join(errs...)
}
