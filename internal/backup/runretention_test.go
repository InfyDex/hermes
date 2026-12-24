package backup_test

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hermes-scheduler/hermes/internal/models"
)

// seedRun creates a backup run row for planID with the given start
// time and status, records its log path and (unless skipLog is set)
// writes its log file backup-<planID>-<runID>.log into the fixture's
// log directory.
func seedRun(t *testing.T, f *runFixture, planID int64, started time.Time, status models.BackupRunStatus, skipLog bool) *models.BackupRun {
	t.Helper()
	r := &models.BackupRun{
		PlanID:    planID,
		StartedAt: started,
		Status:    status,
	}
	if err := f.db.CreateBackupRun(r); err != nil {
		t.Fatalf("CreateBackupRun: %v", err)
	}
	if status != models.BackupRunStatusRunning {
		r.FinishedAt = sql.NullTime{Time: started.Add(time.Minute), Valid: true}
		if err := f.db.UpdateBackupRun(r); err != nil {
			t.Fatalf("UpdateBackupRun: %v", err)
		}
	}
	r.LogPath = filepath.Join(f.logs, fmt.Sprintf("backup-%d-%d.log", planID, r.ID))
	if err := f.db.SetBackupRunLogPath(r.ID, r.LogPath); err != nil {
		t.Fatalf("SetBackupRunLogPath: %v", err)
	}
	if !skipLog {
		if err := os.MkdirAll(f.logs, 0o750); err != nil {
			t.Fatalf("create logs dir: %v", err)
		}
		if err := os.WriteFile(r.LogPath, []byte("run log\n"), 0o600); err != nil {
			t.Fatalf("write run log: %v", err)
		}
	}
	return r
}

// fileExists reports whether path exists.
func fileExists(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Stat(path)
	return err == nil
}

func TestPruneRunsRemovesOldKeepsRecent(t *testing.T) {
	dir := t.TempDir()
	f := newRunFixture(t, dir, writeRecordingRestic(t, dir, 0))
	plan := seedRunPlan(t, f, nil)

	old := time.Now().UTC().Add(-100 * 24 * time.Hour)
	oldOK := seedRun(t, f, plan.ID, old, models.BackupRunStatusOK, false)
	oldRunning := seedRun(t, f, plan.ID, old, models.BackupRunStatusRunning, false)
	recent := seedRun(t, f, plan.ID, time.Now().UTC(), models.BackupRunStatusOK, false)

	// Foreign files and a directory with a run-log-looking name: the
	// sweep must never touch them.
	foreign := filepath.Join(f.logs, "job_1_20240101_000000.log")
	if err := os.WriteFile(foreign, []byte("job log\n"), 0o600); err != nil {
		t.Fatalf("write foreign file: %v", err)
	}
	other := filepath.Join(f.logs, "notes.txt")
	if err := os.WriteFile(other, []byte("notes\n"), 0o600); err != nil {
		t.Fatalf("write foreign file: %v", err)
	}
	subdir := filepath.Join(f.logs, "backup-2-2.log")
	if err := os.Mkdir(subdir, 0o750); err != nil {
		t.Fatalf("create lookalike directory: %v", err)
	}

	removed, err := f.svc.PruneRuns(90)
	if err != nil {
		t.Fatalf("PruneRuns: %v", err)
	}
	if removed != 1 {
		t.Errorf("removed = %d, want 1 (only the old finished run)", removed)
	}

	gone, err := f.db.GetBackupRun(oldOK.ID)
	if err != nil {
		t.Fatalf("GetBackupRun: %v", err)
	}
	if gone != nil {
		t.Errorf("old run = %+v, want it pruned", gone)
	}
	for _, kept := range []*models.BackupRun{oldRunning, recent} {
		row, err := f.db.GetBackupRun(kept.ID)
		if err != nil {
			t.Fatalf("GetBackupRun: %v", err)
		}
		if row == nil {
			t.Errorf("run %d (%s) was pruned, want it kept", kept.ID, kept.Status)
		}
	}

	if fileExists(t, oldOK.LogPath) {
		t.Errorf("log of the pruned run %s survived", oldOK.LogPath)
	}
	for _, kept := range []string{oldRunning.LogPath, recent.LogPath, foreign, other} {
		if !fileExists(t, kept) {
			t.Errorf("file %s was removed, want it kept", kept)
		}
	}
	if !fileExists(t, subdir) {
		t.Errorf("directory %s was removed, want it kept", subdir)
	}
}

func TestPruneRunsRemovesOrphanLogs(t *testing.T) {
	dir := t.TempDir()
	f := newRunFixture(t, dir, writeRecordingRestic(t, dir, 0))
	if err := os.MkdirAll(f.logs, 0o750); err != nil {
		t.Fatalf("create logs dir: %v", err)
	}

	// Two run logs whose run rows do not exist: one old, one recent.
	old := time.Now().UTC().Add(-100 * 24 * time.Hour)
	orphanOld := filepath.Join(f.logs, "backup-77-77.log")
	if err := os.WriteFile(orphanOld, []byte("orphan\n"), 0o600); err != nil {
		t.Fatalf("write orphan log: %v", err)
	}
	if err := os.Chtimes(orphanOld, old, old); err != nil {
		t.Fatalf("age orphan log: %v", err)
	}
	orphanRecent := filepath.Join(f.logs, "backup-78-78.log")
	if err := os.WriteFile(orphanRecent, []byte("orphan\n"), 0o600); err != nil {
		t.Fatalf("write orphan log: %v", err)
	}

	removed, err := f.svc.PruneRuns(90)
	if err != nil {
		t.Fatalf("PruneRuns: %v", err)
	}
	if removed != 0 {
		t.Errorf("removed = %d, want 0 (no run rows)", removed)
	}
	if fileExists(t, orphanOld) {
		t.Errorf("old orphan log %s survived", orphanOld)
	}
	if !fileExists(t, orphanRecent) {
		t.Errorf("recent orphan log %s was removed", orphanRecent)
	}
}

func TestPruneRunsKeepsLogWithOverflowingRunID(t *testing.T) {
	dir := t.TempDir()
	f := newRunFixture(t, dir, writeRecordingRestic(t, dir, 0))
	if err := os.MkdirAll(f.logs, 0o750); err != nil {
		t.Fatalf("create logs dir: %v", err)
	}

	// A run-log name whose run id overflows an int64: it cannot name a
	// real run, so the sweep leaves it alone even when it looks old.
	name := filepath.Join(f.logs, "backup-1-99999999999999999999.log")
	if err := os.WriteFile(name, []byte("orphan\n"), 0o600); err != nil {
		t.Fatalf("write log: %v", err)
	}
	old := time.Now().UTC().Add(-100 * 24 * time.Hour)
	if err := os.Chtimes(name, old, old); err != nil {
		t.Fatalf("age log: %v", err)
	}

	removed, err := f.svc.PruneRuns(90)
	if err != nil {
		t.Fatalf("PruneRuns: %v", err)
	}
	if removed != 0 {
		t.Errorf("removed = %d, want 0", removed)
	}
	if !fileExists(t, name) {
		t.Errorf("log %s was removed, want it kept", name)
	}
}

func TestPruneRunsZeroIsNoOp(t *testing.T) {
	dir := t.TempDir()
	f := newRunFixture(t, dir, writeRecordingRestic(t, dir, 0))
	plan := seedRunPlan(t, f, nil)
	old := time.Now().UTC().Add(-100 * 24 * time.Hour)
	r := seedRun(t, f, plan.ID, old, models.BackupRunStatusOK, false)

	for _, days := range []int{0, -5} {
		removed, err := f.svc.PruneRuns(days)
		if err != nil {
			t.Fatalf("PruneRuns(%d): %v", days, err)
		}
		if removed != 0 {
			t.Errorf("PruneRuns(%d) removed %d, want 0", days, removed)
		}
	}
	row, err := f.db.GetBackupRun(r.ID)
	if err != nil {
		t.Fatalf("GetBackupRun: %v", err)
	}
	if row == nil {
		t.Error("the old run was pruned despite days <= 0")
	}
	if !fileExists(t, r.LogPath) {
		t.Errorf("log %s was removed despite days <= 0", r.LogPath)
	}
}

func TestPruneRunsMissingLogsDir(t *testing.T) {
	dir := t.TempDir()
	f := newRunFixture(t, dir, writeRecordingRestic(t, dir, 0))
	plan := seedRunPlan(t, f, nil)
	old := time.Now().UTC().Add(-100 * 24 * time.Hour)
	// No log file and no log directory: the run row is still pruned and
	// the missing directory is not an error.
	r := seedRun(t, f, plan.ID, old, models.BackupRunStatusFailed, true)

	removed, err := f.svc.PruneRuns(90)
	if err != nil {
		t.Fatalf("PruneRuns: %v", err)
	}
	if removed != 1 {
		t.Errorf("removed = %d, want 1", removed)
	}
	gone, err := f.db.GetBackupRun(r.ID)
	if err != nil {
		t.Fatalf("GetBackupRun: %v", err)
	}
	if gone != nil {
		t.Errorf("run = %+v, want it pruned", gone)
	}
}

func TestPruneRunsLogsDirNotADirectory(t *testing.T) {
	dir := t.TempDir()
	f := newRunFixture(t, dir, writeRecordingRestic(t, dir, 0))
	plan := seedRunPlan(t, f, nil)
	// The log "directory" is a regular file: reading it fails, but the
	// run rows are still pruned and the sweep does not fail.
	if err := os.WriteFile(f.logs, []byte("not a directory\n"), 0o600); err != nil {
		t.Fatalf("write logs file: %v", err)
	}
	old := time.Now().UTC().Add(-100 * 24 * time.Hour)
	r := seedRun(t, f, plan.ID, old, models.BackupRunStatusFailed, true)

	removed, err := f.svc.PruneRuns(90)
	if err != nil {
		t.Fatalf("PruneRuns: %v", err)
	}
	if removed != 1 {
		t.Errorf("removed = %d, want 1", removed)
	}
	gone, err := f.db.GetBackupRun(r.ID)
	if err != nil {
		t.Fatalf("GetBackupRun: %v", err)
	}
	if gone != nil {
		t.Errorf("run = %+v, want it pruned", gone)
	}
}

func TestPruneRunsHugeDaysKeepsRecent(t *testing.T) {
	dir := t.TempDir()
	f := newRunFixture(t, dir, writeRecordingRestic(t, dir, 0))
	plan := seedRunPlan(t, f, nil)
	r := seedRun(t, f, plan.ID, time.Now().UTC(), models.BackupRunStatusOK, false)

	// Absurd values are clamped, so the cutoff can never flip into the
	// future and delete recent runs.
	removed, err := f.svc.PruneRuns(100000)
	if err != nil {
		t.Fatalf("PruneRuns: %v", err)
	}
	if removed != 0 {
		t.Errorf("removed = %d, want 0", removed)
	}
	row, err := f.db.GetBackupRun(r.ID)
	if err != nil {
		t.Fatalf("GetBackupRun: %v", err)
	}
	if row == nil {
		t.Error("the recent run was pruned")
	}
	if !fileExists(t, r.LogPath) {
		t.Errorf("log %s was removed", r.LogPath)
	}
}

func TestPruneRunsWithoutRunDirectories(t *testing.T) {
	// A service built without run directories (NewService) has nothing
	// to sweep on disk, but still prunes the run rows.
	svc, db := newTestService(t, newTestSealer(t, testKey), "")
	dest, err := svc.Create(validLocalInput())
	if err != nil {
		t.Fatalf("create destination: %v", err)
	}
	p := &models.BackupPlan{
		Name:          "nightly",
		DestinationID: dest.ID,
		Sources:       []string{"/srv/data"},
		CronExpr:      "0 30 2 * * *",
	}
	if err := db.CreateBackupPlan(p); err != nil {
		t.Fatalf("create plan: %v", err)
	}
	old := time.Now().UTC().Add(-100 * 24 * time.Hour)
	r := &models.BackupRun{PlanID: p.ID, StartedAt: old, Status: models.BackupRunStatusFailed}
	if err := db.CreateBackupRun(r); err != nil {
		t.Fatalf("CreateBackupRun: %v", err)
	}

	removed, err := svc.PruneRuns(90)
	if err != nil {
		t.Fatalf("PruneRuns: %v", err)
	}
	if removed != 1 {
		t.Errorf("removed = %d, want 1", removed)
	}
	gone, err := db.GetBackupRun(r.ID)
	if err != nil {
		t.Fatalf("GetBackupRun: %v", err)
	}
	if gone != nil {
		t.Errorf("run = %+v, want it pruned", gone)
	}
}
