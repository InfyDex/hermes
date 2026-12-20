package backup

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/hermes-scheduler/hermes/internal/models"
)

// InWindow reports whether the clock time of now falls inside the
// plan's daily window, start..end, both "HH:MM" read in now's location
// (the server's local time, the same clock the cron entries fire on).
// Both bounds are inclusive, and a window whose end is earlier than
// its start crosses midnight: 22:00-06:00 covers 22:00 through 06:00
// the next morning.
//
// A plan without a window (both bounds empty) is always in window. A
// window that is only half set, has equal bounds or whose bounds are
// not "HH:MM" is treated as no window as well: a plan's Validate
// rejects all of those, so they can only reach the database by hand,
// and a backup that runs when it should not is less damaging than one
// that silently never runs. Disabling a plan is done with Enabled, not
// with a window.
func InWindow(now time.Time, start, end string) bool {
	if start == "" || end == "" {
		return true
	}
	from, err := parseWindowBound(start)
	if err != nil {
		return true
	}
	to, err := parseWindowBound(end)
	if err != nil {
		return true
	}
	if from == to {
		return true
	}
	minute := now.Hour()*60 + now.Minute()
	if from < to {
		return minute >= from && minute <= to
	}
	return minute >= from || minute <= to
}

// parseWindowBound converts an "HH:MM" window bound to minutes past
// midnight. time.Parse rejects out-of-range hours and minutes, so a
// bound like "25:00" or "12:60" is an error rather than a wrapped
// value.
func parseWindowBound(value string) (int, error) {
	t, err := time.Parse("15:04", value)
	if err != nil {
		return 0, err
	}
	return t.Hour()*60 + t.Minute(), nil
}

// RunPlanScheduled runs a backup plan the way the scheduler does when
// one of the plan's cron entries fires: when the plan's daily window
// does not allow the run right now, nothing is backed up and a "skipped"
// run row is recorded with the reason instead. A run started by hand
// (the API's run-now) uses RunPlan and ignores the window.
//
// The plan is re-read here, so a plan deleted between the cron entry
// firing and this call returns ErrPlanNotFound. Whether the plan is
// enabled is the caller's check, as it is for jobs: the scheduler
// re-reads the plan and drops the entry of one that is gone or turned
// off before calling this.
func (s *Service) RunPlanScheduled(ctx context.Context, planID int64) (*models.BackupRun, error) {
	plan, err := s.db.GetBackupPlan(planID)
	if err != nil {
		return nil, fmt.Errorf("backup: get plan: %w", err)
	}
	if plan == nil {
		return nil, ErrPlanNotFound
	}
	if InWindow(time.Now(), plan.WindowStart, plan.WindowEnd) {
		return s.RunPlan(ctx, planID)
	}
	return s.recordSkippedRun(plan)
}

// recordSkippedRun writes the "skipped" row of a run the window did
// not allow. Nothing is backed up and no log file is created: the row
// is created and finished immediately, and its error column carries
// the reason so the run history shows why the plan did not run.
func (s *Service) recordSkippedRun(plan *models.BackupPlan) (*models.BackupRun, error) {
	now := time.Now().UTC()
	run := &models.BackupRun{
		PlanID:    plan.ID,
		StartedAt: now,
		Status:    models.BackupRunStatusSkipped,
		Error:     fmt.Sprintf("outside the backup window %s-%s", plan.WindowStart, plan.WindowEnd),
	}
	if err := s.db.CreateBackupRun(run); err != nil {
		return nil, fmt.Errorf("backup: record skipped run: %w", err)
	}
	run.FinishedAt = sql.NullTime{Time: now, Valid: true}
	if err := s.db.UpdateBackupRun(run); err != nil {
		return nil, fmt.Errorf("backup: record skipped run: %w", err)
	}
	return run, nil
}
