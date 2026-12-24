package models

import (
	"database/sql"
	"time"
)

// BackupRunStatus is the lifecycle state of a backup plan run.
type BackupRunStatus string

const (
	// BackupRunStatusRunning marks a run that has started and has not
	// finished yet. It is also the state a crashed run is left in.
	BackupRunStatusRunning BackupRunStatus = "running"
	// BackupRunStatusOK marks a run whose restic backup completed.
	BackupRunStatusOK BackupRunStatus = "ok"
	// BackupRunStatusFailed marks a run that errored (pre-step, restic
	// or repository failure).
	BackupRunStatusFailed BackupRunStatus = "failed"
	// BackupRunStatusSkipped marks a run that was not executed because
	// the plan's daily time window did not allow it. A run refused
	// because the same plan is already running writes no row at all
	// (the service returns ErrRunAlreadyRunning), so it never lands
	// here.
	BackupRunStatusSkipped BackupRunStatus = "skipped"
)

// BackupRun is the record of one execution of a backup plan: when it
// ran, how it ended, the restic snapshot statistics it produced and
// where its log file lives. The statistics are only meaningful for a
// run that reached the restic backup step.
type BackupRun struct {
	ID           int64           `json:"id"`
	PlanID       int64           `json:"plan_id"`
	StartedAt    time.Time       `json:"started_at"`
	FinishedAt   sql.NullTime    `json:"finished_at"`
	Status       BackupRunStatus `json:"status"`
	SnapshotID   string          `json:"snapshot_id"`
	FilesNew     int64           `json:"files_new"`
	FilesChanged int64           `json:"files_changed"`
	BytesAdded   int64           `json:"bytes_added"`
	BytesTotal   int64           `json:"bytes_total"`
	DurationS    float64         `json:"duration_s"`
	Error        string          `json:"error"`
	// Warning records a problem that did not fail the run: a retention
	// (restic forget) step that failed after a successful backup, or a
	// snapshot saved without some unreadable source files. The run stays
	// "ok" and the message is scrubbed of repository secrets like Error.
	Warning string `json:"warning"`
	LogPath string `json:"log_path"`
}
