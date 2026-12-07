package transport

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/wireops/wireops/internal/config"
	"github.com/wireops/wireops/worker/metrics"
	"github.com/wireops/wireops/worker/spool"
)

// InitSpool opens one store for the worker's lifetime, including reconnects.
func InitSpool(ctx context.Context, stackDir, token string) error {
	dir, err := filepath.Abs(config.GetWorkerSpoolDir(stackDir))
	if err != nil {
		return err
	}
	legacy, err := filepath.Abs(filepath.Join(stackDir, "spool"))
	if err != nil {
		return err
	}
	if dir != legacy {
		entries, err := os.ReadDir(filepath.Join(legacy, "pending"))
		if err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("check previous worker spool: %w", err)
		}
		for _, entry := range entries {
			if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".json") {
				return fmt.Errorf("previous worker spool %s still contains pending messages; drain it before switching WORKER_SPOOL_DIR", legacy)
			}
		}
	}
	store, err := spool.Open(dir, token)
	if err != nil {
		return err
	}
	setOutboxStore(store)
	go maintainSpool(ctx, store)
	return nil
}

func maintainSpool(ctx context.Context, store *spool.Store) {
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Printf("[worker] spool maintenance failed: %v", recovered)
		}
	}()
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	days := config.GetWorkerSpoolQuarantineDays()
	alertHours := config.GetWorkerSpoolPendingAlertHours()
	for ctx.Err() == nil {
		now := time.Now()
		stats, err := store.SweepRetention(now, days)
		if err != nil {
			log.Printf("[worker] spool retention cleanup failed: %v", err)
		}
		age := time.Duration(0)
		if !stats.OldestPending.IsZero() {
			age = max(0, now.Sub(stats.OldestPending))
		}
		atomic.StoreInt64(&metrics.SpoolOldestPendingSeconds, int64(age.Seconds()))
		atomic.StoreInt64(&metrics.SpoolQuarantined, int64(stats.Quarantined))
		atomic.AddUint64(&metrics.SpoolQuarantineRemoved, uint64(stats.QuarantineRemoved))
		if age.Hours() >= float64(alertHours) {
			log.Printf("[worker] spool has %d pending messages; oldest has waited %s for acknowledgement", stats.Pending, age.Round(time.Minute))
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
