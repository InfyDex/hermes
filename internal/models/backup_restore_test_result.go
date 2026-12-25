package models

import "time"

// Outcomes of a restore test.
const (
	RestoreTestOK      = "ok"
	RestoreTestFailed  = "failed"
	RestoreTestSkipped = "skipped" // nothing to verify
)

// BackupRestoreTest records one verification of a sample of a plan's
// latest snapshot.
type BackupRestoreTest struct {
	ID         int64     `json:"id"`
	PlanID     int64     `json:"plan_id"`
	TestedAt   time.Time `json:"tested_at"`
	Status     string    `json:"status"`
	SnapshotID string    `json:"snapshot_id"`
	Files      int64     `json:"files"`
	Bytes      int64     `json:"bytes"`
	// Error is the reason of a failed or skipped test, scrubbed of
	// repository secrets.
	Error string `json:"error"`
}
