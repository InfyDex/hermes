package backup_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/models"
)

// windowTime builds a time on a fixed date so a table only has to
// carry the clock time.
func windowTime(t *testing.T, hhmm string) time.Time {
	t.Helper()
	now, err := time.Parse("2006-01-02 15:04", "2026-03-04 "+hhmm)
	if err != nil {
		t.Fatalf("parse %q: %v", hhmm, err)
	}
	return now
}

func TestInWindow(t *testing.T) {
	tests := []struct {
		name       string
		now        string
		start, end string
		want       bool
	}{
		// No window at all: the plan runs whenever it fires.
		{"no window", "03:00", "", "", true},
		// A half set window is a configuration error that Validate
		// rejects; it must not silently stop the backups.
		{"only start set", "03:00", "02:00", "", true},
		{"only end set", "03:00", "", "06:00", true},
		// Equal bounds cover the whole day.
		{"equal bounds", "03:00", "03:00", "03:00", true},
		{"equal bounds at midnight", "23:59", "00:00", "00:00", true},
		// A window inside one day, bounds inclusive.
		{"inside", "03:00", "02:00", "06:00", true},
		{"at the start", "02:00", "02:00", "06:00", true},
		{"at the end", "06:00", "02:00", "06:00", true},
		{"a minute before", "01:59", "02:00", "06:00", false},
		{"a minute after", "06:01", "02:00", "06:00", false},
		{"late night window", "00:30", "00:00", "01:00", true},
		{"late night window outside", "02:30", "00:00", "01:00", false},
		// A window that crosses midnight.
		{"wrap in the evening", "23:00", "22:00", "06:00", true},
		{"wrap in the morning", "05:00", "22:00", "06:00", true},
		{"wrap at the start", "22:00", "22:00", "06:00", true},
		{"wrap at the end", "06:00", "22:00", "06:00", true},
		{"wrap just before the start", "21:59", "22:00", "06:00", false},
		{"wrap just after the end", "06:01", "22:00", "06:00", false},
		{"wrap in the middle of the day", "12:00", "22:00", "06:00", false},
		// Bounds that cannot be parsed are treated as no window.
		{"unparseable start", "03:00", "25:00", "06:00", true},
		{"unparseable end", "03:00", "02:00", "99:99", true},
		{"unparseable both", "03:00", "nope", "also nope", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			now := windowTime(t, tt.now)
			if got := backup.InWindow(now, tt.start, tt.end); got != tt.want {
				t.Errorf("InWindow(%s, %q, %q) = %v, want %v", tt.now, tt.start, tt.end, got, tt.want)
			}
		})
	}
}

// TestInWindowUsesNowLocation pins that the window is read in the
// location of the time handed in, not converted to UTC: the cron
// entries fire on the server's local clock, and so does the window.
func TestInWindowUsesNowLocation(t *testing.T) {
	loc := time.FixedZone("UTC+9", 9*3600)
	now := time.Date(2026, 3, 4, 23, 30, 0, 0, loc)
	if !backup.InWindow(now, "22:00", "06:00") {
		t.Error("23:30 in UTC+9 is inside the 22:00-06:00 window")
	}
	if backup.InWindow(now, "00:00", "06:00") {
		t.Error("23:30 in UTC+9 is outside the 00:00-06:00 window")
	}
}

// windowCoveringNow returns a window that contains the current clock
// time, however late or early the test runs.
func windowCoveringNow() (string, string) {
	now := time.Now()
	return now.Add(-time.Hour).Format("15:04"), now.Add(time.Hour).Format("15:04")
}

// windowAfterNow returns a window an hour and a half away from the
// current clock time, so the current time cannot fall inside it — not
// even when the window crosses midnight.
func windowAfterNow() (string, string) {
	now := time.Now()
	return now.Add(90 * time.Minute).Format("15:04"), now.Add(150 * time.Minute).Format("15:04")
}

func TestRunPlanScheduledInsideWindowRuns(t *testing.T) {
	dir := t.TempDir()
	f := newRunFixture(t, dir, writeRecordingRestic(t, dir, 0))
	setResticOutput(t, dir, runSummaryLine+"\n", "")
	start, end := windowCoveringNow()
	plan := seedRunPlan(t, f, func(p *models.BackupPlan) {
		p.WindowStart, p.WindowEnd = start, end
	})

	run, err := f.svc.RunPlanScheduled(context.Background(), plan.ID)
	if err != nil {
		t.Fatalf("RunPlanScheduled: %v", err)
	}
	if run.Status != models.BackupRunStatusOK {
		t.Errorf("status = %q, want ok", run.Status)
	}
	if run.SnapshotID != "ab12cd34" {
		t.Errorf("snapshot = %q, want ab12cd34", run.SnapshotID)
	}
	if _, err := os.Stat(filepath.Join(dir, "argv")); err != nil {
		t.Errorf("restic did not run for a run inside the window: %v", err)
	}
}

func TestRunPlanScheduledWithoutWindowRuns(t *testing.T) {
	dir := t.TempDir()
	f := newRunFixture(t, dir, writeRecordingRestic(t, dir, 0))
	setResticOutput(t, dir, runSummaryLine+"\n", "")
	plan := seedRunPlan(t, f, nil)

	run, err := f.svc.RunPlanScheduled(context.Background(), plan.ID)
	if err != nil {
		t.Fatalf("RunPlanScheduled: %v", err)
	}
	if run.Status != models.BackupRunStatusOK {
		t.Errorf("status = %q, want ok", run.Status)
	}
}

func TestRunPlanScheduledOutsideWindowRecordsSkipped(t *testing.T) {
	dir := t.TempDir()
	f := newRunFixture(t, dir, writeRecordingRestic(t, dir, 0))
	start, end := windowAfterNow()
	plan := seedRunPlan(t, f, func(p *models.BackupPlan) {
		p.WindowStart, p.WindowEnd = start, end
	})

	run, err := f.svc.RunPlanScheduled(context.Background(), plan.ID)
	if err != nil {
		t.Fatalf("RunPlanScheduled: %v", err)
	}
	if run.Status != models.BackupRunStatusSkipped {
		t.Errorf("status = %q, want skipped", run.Status)
	}
	if !run.FinishedAt.Valid {
		t.Error("finished_at not set for a skipped run")
	}
	if run.DurationS != 0 {
		t.Errorf("duration = %v, want 0 for a skipped run", run.DurationS)
	}
	want := fmt.Sprintf("outside the backup window %s-%s", start, end)
	if run.Error != want {
		t.Errorf("error = %q, want %q", run.Error, want)
	}
	if run.LogPath != "" {
		t.Errorf("log_path = %q, want empty: a skipped run writes no log", run.LogPath)
	}
	if run.SnapshotID != "" || run.FilesNew != 0 || run.BytesAdded != 0 || run.BytesTotal != 0 {
		t.Errorf("stats = %+v, want none for a skipped run", run)
	}

	// Nothing was backed up and no log file was written.
	if _, err := os.Stat(filepath.Join(dir, "argv")); !os.IsNotExist(err) {
		t.Errorf("restic ran for a skipped run (stat error = %v)", err)
	}
	if entries := stagingEntries(t, f.logs); len(entries) != 0 {
		t.Errorf("skipped run wrote log files: %v", entries)
	}

	stored, err := f.db.GetBackupRun(run.ID)
	if err != nil {
		t.Fatalf("GetBackupRun: %v", err)
	}
	if stored == nil || stored.Status != models.BackupRunStatusSkipped || stored.Error != want {
		t.Errorf("stored run = %+v, want the skipped run with reason %q", stored, want)
	}
	runs, err := f.db.ListBackupRuns(plan.ID, 0)
	if err != nil {
		t.Fatalf("ListBackupRuns: %v", err)
	}
	if len(runs) != 1 {
		t.Errorf("runs = %d, want 1", len(runs))
	}
}

func TestRunPlanScheduledPlanGone(t *testing.T) {
	dir := t.TempDir()
	f := newRunFixture(t, dir, writeRecordingRestic(t, dir, 0))

	if _, err := f.svc.RunPlanScheduled(context.Background(), 9999); !errors.Is(err, backup.ErrPlanNotFound) {
		t.Errorf("error = %v, want ErrPlanNotFound", err)
	}
}

// TestRunPlanScheduledSkippedRunsAreNotRunningRuns checks that a
// skipped row is never picked up by the crash sweep, which only looks
// for runs left in the "running" state.
func TestRunPlanScheduledSkippedRunsAreNotRunningRuns(t *testing.T) {
	dir := t.TempDir()
	f := newRunFixture(t, dir, writeRecordingRestic(t, dir, 0))
	start, end := windowAfterNow()
	plan := seedRunPlan(t, f, func(p *models.BackupPlan) {
		p.WindowStart, p.WindowEnd = start, end
	})
	skipped, err := f.svc.RunPlanScheduled(context.Background(), plan.ID)
	if err != nil {
		t.Fatalf("RunPlanScheduled: %v", err)
	}

	running, err := f.db.CountRunningBackupRuns(plan.ID)
	if err != nil {
		t.Fatalf("CountRunningBackupRuns: %v", err)
	}
	if running != 0 {
		t.Errorf("running runs = %d, want 0 after a skipped run", running)
	}
	marked, err := f.db.MarkStaleRunningFailed()
	if err != nil {
		t.Fatalf("MarkStaleRunningFailed: %v", err)
	}
	if marked != 0 {
		t.Errorf("marked %d stale runs, want 0", marked)
	}
	stored, err := f.db.GetBackupRun(skipped.ID)
	if err != nil {
		t.Fatalf("GetBackupRun: %v", err)
	}
	if stored == nil || stored.Status != models.BackupRunStatusSkipped {
		t.Errorf("run = %+v, want it left skipped", stored)
	}
	if !strings.Contains(stored.Error, "outside the backup window") {
		t.Errorf("error = %q, want the window reason", stored.Error)
	}
}
