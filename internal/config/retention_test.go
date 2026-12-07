package config

import (
	"path/filepath"
	"testing"
)

func TestRetentionEnvironmentDefaultsAndOverrides(t *testing.T) {
	defaults := StackRetention{
		LogMode: RetentionPreview, SuccessDays: 30, FailureDays: 90, QueueDays: 7, KeepCompletedLogs: 10,
		RevisionMode: RetentionPreview, RevisionDays: 30, KeepRevisions: 20,
	}
	for _, env := range []string{
		"SYNC_LOG_RETENTION_MODE", "SYNC_LOG_RETENTION_SUCCESS_DAYS", "SYNC_LOG_RETENTION_FAILURE_DAYS",
		"SYNC_LOG_RETENTION_QUEUE_DAYS", "SYNC_LOG_RETENTION_KEEP", "STACK_REVISION_RETENTION_MODE",
		"STACK_REVISION_RETENTION_DAYS", "STACK_REVISION_RETENTION_KEEP", "WORKER_SPOOL_DIR",
		"WORKER_SPOOL_QUARANTINE_DAYS", "WORKER_SPOOL_PENDING_ALERT_HOURS",
	} {
		t.Setenv(env, "")
	}
	dir := t.TempDir()
	if got := GetStackRetention(); got != defaults {
		t.Fatalf("defaults = %+v, want %+v", got, defaults)
	}
	if GetWorkerSpoolDir(dir) != filepath.Join(dir, "spool") || GetWorkerSpoolQuarantineDays() != 14 ||
		GetWorkerSpoolPendingAlertHours() != 24 {
		t.Fatal("unexpected worker spool defaults")
	}

	t.Setenv("SYNC_LOG_RETENTION_MODE", "apply")
	t.Setenv("SYNC_LOG_RETENTION_SUCCESS_DAYS", "45")
	t.Setenv("SYNC_LOG_RETENTION_FAILURE_DAYS", "invalid")
	t.Setenv("STACK_REVISION_RETENTION_MODE", "off")
	t.Setenv("STACK_REVISION_RETENTION_KEEP", "40")
	t.Setenv("WORKER_SPOOL_DIR", dir)
	t.Setenv("WORKER_SPOOL_QUARANTINE_DAYS", "10")
	t.Setenv("WORKER_SPOOL_PENDING_ALERT_HOURS", "6")
	defaults.LogMode = RetentionApply
	defaults.SuccessDays = 45
	defaults.RevisionMode = RetentionOff
	defaults.KeepRevisions = 40
	if got := GetStackRetention(); got != defaults {
		t.Fatalf("overrides = %+v, want %+v", got, defaults)
	}
	if GetWorkerSpoolDir(dir) != dir || GetWorkerSpoolQuarantineDays() != 10 || GetWorkerSpoolPendingAlertHours() != 6 {
		t.Fatal("worker spool overrides were ignored")
	}
}
