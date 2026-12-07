package config

import (
	"os"
	"path/filepath"
	"strings"
)

type RetentionMode string

const (
	RetentionPreview RetentionMode = "preview"
	RetentionApply   RetentionMode = "apply"
	RetentionOff     RetentionMode = "off"
)

type StackRetention struct {
	LogMode           RetentionMode `json:"log_mode"`
	SuccessDays       int           `json:"success_days"`
	FailureDays       int           `json:"failure_days"`
	QueueDays         int           `json:"queue_days"`
	KeepCompletedLogs int           `json:"keep_completed_logs"`
	RevisionMode      RetentionMode `json:"revision_mode"`
	RevisionDays      int           `json:"revision_days"`
	KeepRevisions     int           `json:"keep_revisions"`
}

func GetStackRetention() StackRetention {
	return StackRetention{
		LogMode:           retentionMode("SYNC_LOG_RETENTION_MODE"),
		SuccessDays:       retentionDays("SYNC_LOG_RETENTION_SUCCESS_DAYS", 30),
		FailureDays:       retentionDays("SYNC_LOG_RETENTION_FAILURE_DAYS", 90),
		QueueDays:         retentionDays("SYNC_LOG_RETENTION_QUEUE_DAYS", 7),
		KeepCompletedLogs: positiveIntEnv("SYNC_LOG_RETENTION_KEEP", 10),
		RevisionMode:      retentionMode("STACK_REVISION_RETENTION_MODE"),
		RevisionDays:      retentionDays("STACK_REVISION_RETENTION_DAYS", 30),
		KeepRevisions:     positiveIntEnv("STACK_REVISION_RETENTION_KEEP", 20),
	}
}

func retentionDays(name string, fallback int) int {
	// Bound arithmetic even if an administrator enters a machine-sized value.
	return min(positiveIntEnv(name, fallback), 36500)
}

func retentionMode(name string) RetentionMode {
	mode := RetentionMode(strings.ToLower(strings.TrimSpace(os.Getenv(name))))
	switch mode {
	case RetentionApply, RetentionOff:
		return mode
	default:
		return RetentionPreview
	}
}

func GetWorkerSpoolDir(stackDir string) string {
	if dir := strings.TrimSpace(os.Getenv("WORKER_SPOOL_DIR")); dir != "" {
		return filepath.Clean(dir)
	}
	return filepath.Join(stackDir, "spool")
}

func GetWorkerSpoolQuarantineDays() int {
	return retentionDays("WORKER_SPOOL_QUARANTINE_DAYS", 14)
}

func GetWorkerSpoolPendingAlertHours() int {
	return positiveIntEnv("WORKER_SPOOL_PENDING_ALERT_HOURS", 24)
}
