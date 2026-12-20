package database_test

import (
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/hermes-scheduler/hermes/internal/database"
	"github.com/hermes-scheduler/hermes/internal/models"
	"github.com/hermes-scheduler/hermes/internal/testutil"
)

// seedBackupRunPlan creates a destination and a plan named name for
// it, returning the plan id backup_runs rows point at. Destination and
// plan names are unique, so every seed needs its own.
func seedBackupRunPlan(t *testing.T, db *database.DB, name string) int64 {
	t.Helper()
	d := &models.BackupDestination{
		Name:     "dest-" + name,
		Type:     "local",
		Location: t.TempDir(),
	}
	if err := db.CreateBackupDestination(d); err != nil {
		t.Fatalf("seed destination: %v", err)
	}
	p := validBackupPlanRow()
	p.Name = name
	p.DestinationID = d.ID
	if err := db.CreateBackupPlan(p); err != nil {
		t.Fatalf("seed plan: %v", err)
	}
	return p.ID
}

func newRunningBackupRun(t *testing.T, db *database.DB, planID int64) *models.BackupRun {
	t.Helper()
	return newRunningBackupRunAt(t, db, planID, time.Now().UTC())
}

func newRunningBackupRunAt(t *testing.T, db *database.DB, planID int64, started time.Time) *models.BackupRun {
	t.Helper()
	r := &models.BackupRun{
		PlanID:    planID,
		StartedAt: started,
		Status:    models.BackupRunStatusRunning,
		LogPath:   "/data/logs/backup-1-1.log",
	}
	if err := db.CreateBackupRun(r); err != nil {
		t.Fatalf("CreateBackupRun: %v", err)
	}
	if r.ID == 0 {
		t.Fatal("expected CreateBackupRun to set the ID")
	}
	return r
}

func TestMarkStaleRunningFailed(t *testing.T) {
	db := testutil.TestDB(t)
	planID := seedBackupRunPlan(t, db, "nightly")

	// Two runs whose process died before finishing them, one of them an
	// hour ago, plus one run that finished normally.
	stale := newRunningBackupRunAt(t, db, planID, time.Now().UTC().Add(-time.Hour))
	newRunningBackupRun(t, db, planID)
	finished := newRunningBackupRun(t, db, planID)
	finished.Status = models.BackupRunStatusOK
	finished.FinishedAt = sql.NullTime{Time: time.Now().UTC(), Valid: true}
	if err := db.UpdateBackupRun(finished); err != nil {
		t.Fatalf("UpdateBackupRun: %v", err)
	}

	marked, err := db.MarkStaleRunningFailed()
	if err != nil {
		t.Fatalf("MarkStaleRunningFailed: %v", err)
	}
	if marked != 2 {
		t.Errorf("marked = %d, want 2", marked)
	}

	got, err := db.GetBackupRun(stale.ID)
	if err != nil {
		t.Fatalf("GetBackupRun: %v", err)
	}
	if got.Status != models.BackupRunStatusFailed {
		t.Errorf("status = %q, want failed", got.Status)
	}
	if !got.FinishedAt.Valid {
		t.Error("finished_at not set for the stale run")
	}
	if got.Error == "" {
		t.Error("error not recorded for the stale run")
	}
	if got.DurationS < 3500 || got.DurationS > 3700 {
		t.Errorf("duration_s = %v, want about 3600 (the time since the run started)", got.DurationS)
	}

	unchanged, err := db.GetBackupRun(finished.ID)
	if err != nil {
		t.Fatalf("GetBackupRun: %v", err)
	}
	if unchanged.Status != models.BackupRunStatusOK {
		t.Errorf("finished run status = %q, want ok", unchanged.Status)
	}

	again, err := db.MarkStaleRunningFailed()
	if err != nil {
		t.Fatalf("MarkStaleRunningFailed: %v", err)
	}
	if again != 0 {
		t.Errorf("second call marked %d, want 0", again)
	}
	if n, err := db.CountRunningBackupRuns(planID); err != nil {
		t.Fatalf("CountRunningBackupRuns: %v", err)
	} else if n != 0 {
		t.Errorf("running rows = %d, want 0", n)
	}
}

func TestBackupRunCreateAndGet(t *testing.T) {
	db := testutil.TestDB(t)
	planID := seedBackupRunPlan(t, db, "nightly")
	r := newRunningBackupRun(t, db, planID)

	got, err := db.GetBackupRun(r.ID)
	if err != nil {
		t.Fatalf("GetBackupRun: %v", err)
	}
	if got == nil {
		t.Fatal("GetBackupRun returned nil for an existing run")
	}
	if got.PlanID != planID {
		t.Errorf("plan_id = %d, want %d", got.PlanID, planID)
	}
	if got.Status != models.BackupRunStatusRunning {
		t.Errorf("status = %q, want running", got.Status)
	}
	if got.LogPath != r.LogPath {
		t.Errorf("log_path = %q, want %q", got.LogPath, r.LogPath)
	}
	if diff := got.StartedAt.Sub(r.StartedAt); diff < -2*time.Second || diff > 2*time.Second {
		t.Errorf("started_at = %v, want about %v", got.StartedAt, r.StartedAt)
	}
	if got.FinishedAt.Valid {
		t.Errorf("finished_at = %v, want NULL while running", got.FinishedAt)
	}
	if got.SnapshotID != "" || got.FilesNew != 0 || got.FilesChanged != 0 ||
		got.BytesAdded != 0 || got.BytesTotal != 0 || got.DurationS != 0 || got.Error != "" {
		t.Errorf("finishing fields not at their defaults: %+v", got)
	}
}

func TestBackupRunGetMissing(t *testing.T) {
	db := testutil.TestDB(t)
	got, err := db.GetBackupRun(9999)
	if err != nil {
		t.Fatalf("GetBackupRun: %v", err)
	}
	if got != nil {
		t.Errorf("GetBackupRun = %+v, want nil", got)
	}
}

func TestBackupRunSetLogPath(t *testing.T) {
	db := testutil.TestDB(t)
	planID := seedBackupRunPlan(t, db, "nightly")
	// A run is created before its log exists, because the log is named
	// after the row id.
	r := &models.BackupRun{
		PlanID:    planID,
		StartedAt: time.Now().UTC(),
		Status:    models.BackupRunStatusRunning,
	}
	if err := db.CreateBackupRun(r); err != nil {
		t.Fatalf("CreateBackupRun: %v", err)
	}
	if r.LogPath != "" {
		t.Errorf("log_path = %q, want empty before the log is created", r.LogPath)
	}

	path := fmt.Sprintf("/data/logs/backup-%d-%d.log", planID, r.ID)
	if err := db.SetBackupRunLogPath(r.ID, path); err != nil {
		t.Fatalf("SetBackupRunLogPath: %v", err)
	}
	got, err := db.GetBackupRun(r.ID)
	if err != nil {
		t.Fatalf("GetBackupRun: %v", err)
	}
	if got.LogPath != path {
		t.Errorf("log_path = %q, want %q", got.LogPath, path)
	}
	if got.Status != models.BackupRunStatusRunning || got.FinishedAt.Valid {
		t.Errorf("run = %+v, want it still running and unfinished", got)
	}
}

func TestBackupRunUpdate(t *testing.T) {
	db := testutil.TestDB(t)
	planID := seedBackupRunPlan(t, db, "nightly")
	r := newRunningBackupRun(t, db, planID)

	finished := time.Now().UTC()
	r.FinishedAt = sql.NullTime{Time: finished, Valid: true}
	r.Status = models.BackupRunStatusOK
	r.SnapshotID = "ab12cd34"
	r.FilesNew = 3
	r.FilesChanged = 1
	r.BytesAdded = 1024
	r.BytesTotal = 204800
	r.DurationS = 12.5
	r.LogPath = "/data/logs/backup-1-2.log"
	if err := db.UpdateBackupRun(r); err != nil {
		t.Fatalf("UpdateBackupRun: %v", err)
	}

	got, err := db.GetBackupRun(r.ID)
	if err != nil {
		t.Fatalf("GetBackupRun: %v", err)
	}
	if got.Status != models.BackupRunStatusOK {
		t.Errorf("status = %q, want ok", got.Status)
	}
	if !got.FinishedAt.Valid {
		t.Error("finished_at not set")
	} else if diff := got.FinishedAt.Time.Sub(finished); diff < -2*time.Second || diff > 2*time.Second {
		t.Errorf("finished_at = %v, want about %v", got.FinishedAt.Time, finished)
	}
	if got.SnapshotID != "ab12cd34" || got.FilesNew != 3 || got.FilesChanged != 1 ||
		got.BytesAdded != 1024 || got.BytesTotal != 204800 {
		t.Errorf("stats = %+v, want the stored ones", got)
	}
	if got.DurationS != 12.5 {
		t.Errorf("duration_s = %v, want 12.5", got.DurationS)
	}
	if got.LogPath != r.LogPath {
		t.Errorf("log_path = %q, want %q", got.LogPath, r.LogPath)
	}
	if got.Error != "" {
		t.Errorf("error = %q, want empty", got.Error)
	}
}

func TestBackupRunUpdateFailed(t *testing.T) {
	db := testutil.TestDB(t)
	planID := seedBackupRunPlan(t, db, "nightly")
	r := newRunningBackupRun(t, db, planID)

	r.FinishedAt = sql.NullTime{Time: time.Now().UTC(), Valid: true}
	r.Status = models.BackupRunStatusFailed
	r.Error = "restic backup: exit status 1"
	if err := db.UpdateBackupRun(r); err != nil {
		t.Fatalf("UpdateBackupRun: %v", err)
	}
	got, err := db.GetBackupRun(r.ID)
	if err != nil {
		t.Fatalf("GetBackupRun: %v", err)
	}
	if got.Status != models.BackupRunStatusFailed {
		t.Errorf("status = %q, want failed", got.Status)
	}
	if got.Error != r.Error {
		t.Errorf("error = %q, want %q", got.Error, r.Error)
	}
	if got.SnapshotID != "" || got.FilesNew != 0 {
		t.Errorf("stats = %+v, want none for a failed run", got)
	}
}

func TestBackupRunList(t *testing.T) {
	db := testutil.TestDB(t)
	planID := seedBackupRunPlan(t, db, "nightly")
	other := seedBackupRunPlan(t, db, "weekly")

	var ids []int64
	for i := 0; i < 3; i++ {
		ids = append(ids, newRunningBackupRun(t, db, planID).ID)
	}
	newRunningBackupRun(t, db, other)

	runs, err := db.ListBackupRuns(planID, 0)
	if err != nil {
		t.Fatalf("ListBackupRuns: %v", err)
	}
	if len(runs) != 3 {
		t.Fatalf("runs = %d, want 3 (only this plan's)", len(runs))
	}
	for i, want := range []int64{ids[2], ids[1], ids[0]} {
		if runs[i].ID != want {
			t.Errorf("runs[%d].ID = %d, want %d (newest first)", i, runs[i].ID, want)
		}
	}

	limited, err := db.ListBackupRuns(planID, 2)
	if err != nil {
		t.Fatalf("ListBackupRuns: %v", err)
	}
	if len(limited) != 2 || limited[0].ID != ids[2] {
		t.Errorf("limited = %d runs starting at %d, want 2 starting at %d",
			len(limited), firstID(limited), ids[2])
	}

	none, err := db.ListBackupRuns(9999, 0)
	if err != nil {
		t.Fatalf("ListBackupRuns: %v", err)
	}
	if len(none) != 0 {
		t.Errorf("runs of an unknown plan = %d, want 0", len(none))
	}
}

func firstID(runs []models.BackupRun) int64 {
	if len(runs) == 0 {
		return 0
	}
	return runs[0].ID
}

func TestBackupRunCountRunning(t *testing.T) {
	db := testutil.TestDB(t)
	planID := seedBackupRunPlan(t, db, "nightly")

	n, err := db.CountRunningBackupRuns(planID)
	if err != nil {
		t.Fatalf("CountRunningBackupRuns: %v", err)
	}
	if n != 0 {
		t.Errorf("count = %d, want 0", n)
	}

	first := newRunningBackupRun(t, db, planID)
	second := newRunningBackupRun(t, db, planID)
	newRunningBackupRun(t, db, seedBackupRunPlan(t, db, "weekly"))

	n, err = db.CountRunningBackupRuns(planID)
	if err != nil {
		t.Fatalf("CountRunningBackupRuns: %v", err)
	}
	if n != 2 {
		t.Errorf("count = %d, want 2 (the other plan's run does not count)", n)
	}

	first.Status = models.BackupRunStatusOK
	first.FinishedAt = sql.NullTime{Time: time.Now().UTC(), Valid: true}
	if err := db.UpdateBackupRun(first); err != nil {
		t.Fatalf("UpdateBackupRun: %v", err)
	}
	n, err = db.CountRunningBackupRuns(planID)
	if err != nil {
		t.Fatalf("CountRunningBackupRuns: %v", err)
	}
	if n != 1 {
		t.Errorf("count = %d, want 1", n)
	}
	if second.Status != models.BackupRunStatusRunning {
		t.Errorf("the untouched run changed status to %q", second.Status)
	}
}

func TestBackupRunSurvivesACrash(t *testing.T) {
	db := testutil.TestDB(t)
	planID := seedBackupRunPlan(t, db, "nightly")
	r := newRunningBackupRun(t, db, planID)

	got, err := db.GetBackupRun(r.ID)
	if err != nil {
		t.Fatalf("GetBackupRun: %v", err)
	}
	if got.Status != models.BackupRunStatusRunning {
		t.Errorf("status = %q, want the crashed run to stay running", got.Status)
	}
	if got.FinishedAt.Valid {
		t.Error("a crashed run must not have a finish time")
	}
}

func TestBackupRunWarning(t *testing.T) {
	db := testutil.TestDB(t)
	planID := seedBackupRunPlan(t, db, "nightly")
	r := newRunningBackupRun(t, db, planID)

	r.FinishedAt = sql.NullTime{Time: time.Now().UTC(), Valid: true}
	r.Status = models.BackupRunStatusOK
	r.Warning = "restic forget: exit status 1"
	if err := db.UpdateBackupRun(r); err != nil {
		t.Fatalf("UpdateBackupRun: %v", err)
	}

	got, err := db.GetBackupRun(r.ID)
	if err != nil {
		t.Fatalf("GetBackupRun: %v", err)
	}
	if got.Status != models.BackupRunStatusOK {
		t.Errorf("status = %q, want ok", got.Status)
	}
	if got.Warning != r.Warning {
		t.Errorf("warning = %q, want %q", got.Warning, r.Warning)
	}
	if got.Error != "" {
		t.Errorf("error = %q, want empty on a run that only warned", got.Error)
	}

	list, err := db.ListBackupRuns(planID, 10)
	if err != nil {
		t.Fatalf("ListBackupRuns: %v", err)
	}
	if len(list) != 1 || list[0].Warning != r.Warning {
		t.Errorf("ListBackupRuns did not read the warning back: %+v", list)
	}

	// A run that warns about nothing keeps an empty warning.
	other := newRunningBackupRun(t, db, planID)
	other.FinishedAt = sql.NullTime{Time: time.Now().UTC(), Valid: true}
	other.Status = models.BackupRunStatusOK
	if err := db.UpdateBackupRun(other); err != nil {
		t.Fatalf("UpdateBackupRun: %v", err)
	}
	got, err = db.GetBackupRun(other.ID)
	if err != nil {
		t.Fatalf("GetBackupRun: %v", err)
	}
	if got.Warning != "" {
		t.Errorf("warning = %q, want empty", got.Warning)
	}
}

// newBackupRunAt creates a run with the given start time and status.
// Finished runs get a finish time a minute after they started.
func newBackupRunAt(t *testing.T, db *database.DB, planID int64, started time.Time, status models.BackupRunStatus) *models.BackupRun {
	t.Helper()
	r := &models.BackupRun{
		PlanID:    planID,
		StartedAt: started,
		Status:    status,
	}
	if err := db.CreateBackupRun(r); err != nil {
		t.Fatalf("CreateBackupRun: %v", err)
	}
	if status != models.BackupRunStatusRunning {
		r.FinishedAt = sql.NullTime{Time: started.Add(time.Minute), Valid: true}
		if err := db.UpdateBackupRun(r); err != nil {
			t.Fatalf("UpdateBackupRun: %v", err)
		}
	}
	return r
}

func TestBackupRunListOld(t *testing.T) {
	db := testutil.TestDB(t)
	planID := seedBackupRunPlan(t, db, "nightly")
	cutoff := time.Now().UTC().Add(-90 * 24 * time.Hour)

	// An old running run, two old finished runs and a recent finished
	// one. The sweep may only touch the finished old ones.
	oldRunning := newBackupRunAt(t, db, planID, cutoff.Add(-3*time.Hour), models.BackupRunStatusRunning)
	oldOK := newBackupRunAt(t, db, planID, cutoff.Add(-2*time.Hour), models.BackupRunStatusOK)
	oldFailed := newBackupRunAt(t, db, planID, cutoff.Add(-time.Hour), models.BackupRunStatusFailed)
	recent := newBackupRunAt(t, db, planID, time.Now().UTC(), models.BackupRunStatusOK)

	runs, err := db.ListOldBackupRuns(cutoff)
	if err != nil {
		t.Fatalf("ListOldBackupRuns: %v", err)
	}
	if len(runs) != 2 {
		t.Fatalf("runs = %d, want 2 (the old finished ones)", len(runs))
	}
	if runs[0].ID != oldOK.ID || runs[1].ID != oldFailed.ID {
		t.Errorf("runs = [%d %d], want [%d %d] (oldest first)",
			runs[0].ID, runs[1].ID, oldOK.ID, oldFailed.ID)
	}

	// None of the protected runs is in the result.
	for _, protected := range []*models.BackupRun{oldRunning, recent} {
		for _, r := range runs {
			if r.ID == protected.ID {
				t.Errorf("run %d (%s, started %v) must not be listed as old",
					protected.ID, protected.Status, protected.StartedAt)
			}
		}
	}
}

func TestBackupRunListOldNone(t *testing.T) {
	db := testutil.TestDB(t)
	planID := seedBackupRunPlan(t, db, "nightly")
	newBackupRunAt(t, db, planID, time.Now().UTC(), models.BackupRunStatusOK)

	runs, err := db.ListOldBackupRuns(time.Now().UTC().Add(-90 * 24 * time.Hour))
	if err != nil {
		t.Fatalf("ListOldBackupRuns: %v", err)
	}
	if len(runs) != 0 {
		t.Errorf("runs = %d, want 0", len(runs))
	}
}

func TestBackupRunDelete(t *testing.T) {
	db := testutil.TestDB(t)
	planID := seedBackupRunPlan(t, db, "nightly")
	other := seedBackupRunPlan(t, db, "weekly")
	r := newBackupRunAt(t, db, planID, time.Now().UTC(), models.BackupRunStatusOK)
	keep := newBackupRunAt(t, db, other, time.Now().UTC(), models.BackupRunStatusOK)

	if err := db.DeleteBackupRun(r.ID); err != nil {
		t.Fatalf("DeleteBackupRun: %v", err)
	}
	gone, err := db.GetBackupRun(r.ID)
	if err != nil {
		t.Fatalf("GetBackupRun: %v", err)
	}
	if gone != nil {
		t.Errorf("run = %+v, want nil after delete", gone)
	}
	kept, err := db.GetBackupRun(keep.ID)
	if err != nil {
		t.Fatalf("GetBackupRun: %v", err)
	}
	if kept == nil {
		t.Error("the other plan's run was deleted too")
	}

	// Deleting a missing id is not an error: the sweep is idempotent.
	if err := db.DeleteBackupRun(9999); err != nil {
		t.Fatalf("DeleteBackupRun of a missing id: %v", err)
	}
}
