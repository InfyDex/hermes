package scheduler

import (
	"context"
	"errors"
	"log"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/hermes-scheduler/hermes/internal/models"
)

// BackupRunner runs a backup plan when one of the plan's cron entries
// fires. The backup service applies the plan's daily window and
// records a skipped run when the window does not allow it, so the
// scheduler only decides when a run is due.
type BackupRunner interface {
	RunPlanScheduled(ctx context.Context, planID int64) (*models.BackupRun, error)
	RunRestoreTest(ctx context.Context, planID int64) (*models.BackupRestoreTest, error)
}

// RestoreTestCron is when the restore tests of the plans that opted in
// fire: 04:00 server time on the first day of every month.
const RestoreTestCron = "0 0 4 1 * *"

// ErrNoBackupRunner is returned when a backup plan is scheduled before
// a runner was installed with SetBackupRunner.
var ErrNoBackupRunner = errors.New("scheduler: no backup runner configured")

// SetBackupRunner installs the runner backup plans fire through. Call
// it once at startup, after the backup service exists and before
// ScheduleBackupPlans; plans registered later go through AddBackupPlan.
func (s *Scheduler) SetBackupRunner(r BackupRunner) {
	s.mu.Lock()
	s.backup = r
	s.mu.Unlock()
}

// ScheduleBackupPlans registers every enabled backup plan in the
// database, so the plans that exist when the server starts are
// scheduled without anyone touching them. A plan that cannot be
// scheduled is logged and the others continue, like jobs in Start.
func (s *Scheduler) ScheduleBackupPlans() error {
	plans, err := s.db.ListBackupPlans()
	if err != nil {
		return err
	}
	scheduled := 0
	for i := range plans {
		if !plans[i].Enabled {
			continue
		}
		if err := s.AddBackupPlan(&plans[i]); err != nil {
			log.Printf("Failed to schedule backup plan %d (%s): %v", plans[i].ID, plans[i].Name, err)
			continue
		}
		scheduled++
	}
	log.Printf("Scheduled %d backup plans", scheduled)
	return nil
}

// AddBackupPlan schedules a backup plan and, when the plan asks for it,
// its monthly restore test, replacing the entries it may already have:
// call it after a plan is created or updated, and with a disabled plan
// to unschedule it. A plan whose cron expression is invalid is not
// scheduled and its error is returned.
func (s *Scheduler) AddBackupPlan(plan *models.BackupPlan) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.removeBackupPlanLocked(plan.ID)
	if !plan.Enabled {
		return nil
	}
	return s.addBackupPlanLocked(plan)
}

// RemoveBackupPlan unschedules a backup plan and its restore test: call
// it when a plan is deleted or disabled.
func (s *Scheduler) RemoveBackupPlan(planID int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.removeBackupPlanLocked(planID)
}

func (s *Scheduler) removeBackupPlanLocked(planID int64) {
	for _, entries := range []map[int64]cron.EntryID{s.planEntries, s.testEntries} {
		if entryID, ok := entries[planID]; ok {
			s.cron.Remove(entryID)
			delete(entries, planID)
		}
	}
}

// NextBackupRun returns the next time a backup plan is due, or nil
// when the plan has no schedule. Unlike jobs, backup plans keep no
// next-run column: the cron entry is the only record, so the plans
// list reads it from here. Like NextRun it is nil until the scheduler
// has been started, because the cron library only computes the next
// time of an entry once it is running.
func (s *Scheduler) NextBackupRun(planID int64) *time.Time {
	s.mu.Lock()
	entryID, ok := s.planEntries[planID]
	s.mu.Unlock()
	if !ok {
		return nil
	}
	entry := s.cron.Entry(entryID)
	if entry.Next.IsZero() {
		return nil
	}
	t := entry.Next.UTC()
	return &t
}

// addBackupPlanLocked registers the plan's cron entry. The entry only
// carries the plan ID: the plan is re-read when it fires, so a change
// to the plan takes effect on the next fire even if the caller forgot
// to re-register it.
func (s *Scheduler) addBackupPlanLocked(plan *models.BackupPlan) error {
	if s.backup == nil {
		return ErrNoBackupRunner
	}
	planCopy := *plan
	if err := ValidateCron(planCopy.CronExpr); err != nil {
		return err
	}
	entryID, err := s.cron.AddFunc(planCopy.CronExpr, func() {
		s.fireBackupPlan(planCopy.ID)
	})
	if err != nil {
		return err
	}
	s.planEntries[plan.ID] = entryID
	log.Printf("Scheduled backup plan %d (%s): %s", plan.ID, plan.Name, plan.CronExpr)
	if !planCopy.RestoreTest {
		return nil
	}
	testID, err := s.cron.AddFunc(RestoreTestCron, func() {
		s.fireRestoreTest(planCopy.ID)
	})
	if err != nil {
		return err
	}
	s.testEntries[planCopy.ID] = testID
	return nil
}

// fireRestoreTest is the cron callback of one plan's restore test. Like
// fireBackupPlan it re-reads the plan first.
func (s *Scheduler) fireRestoreTest(planID int64) {
	plan, err := s.db.GetBackupPlan(planID)
	if err != nil {
		log.Printf("Restore test of backup plan %d: load failed: %v", planID, err)
		return
	}
	if plan == nil {
		s.RemoveBackupPlan(planID)
		return
	}
	if !plan.Enabled || !plan.RestoreTest {
		return
	}
	s.mu.Lock()
	runner := s.backup
	s.mu.Unlock()
	if runner == nil {
		log.Printf("Restore test of backup plan %d (%s): %v", plan.ID, plan.Name, ErrNoBackupRunner)
		return
	}
	res, err := runner.RunRestoreTest(context.Background(), plan.ID)
	switch {
	case err != nil:
		log.Printf("Restore test of backup plan %d (%s): %v", plan.ID, plan.Name, err)
	case res != nil:
		log.Printf("Restore test of backup plan %d (%s): %s, %d files", plan.ID, plan.Name, res.Status, res.Files)
	}
}

// fireBackupPlan is the cron callback of one backup plan. The plan is
// re-read so one that was deleted or disabled after the entry was
// queued is not run, and the entry of a plan that is gone is dropped.
// The run is not cancelled by Stop and has no timeout of its own: a
// backup plan carries no timeout field, and a backup in progress is
// left to finish, like a job execution.
func (s *Scheduler) fireBackupPlan(planID int64) {
	plan, err := s.db.GetBackupPlan(planID)
	if err != nil {
		log.Printf("Backup plan %d: load failed: %v", planID, err)
		return
	}
	if plan == nil {
		log.Printf("Backup plan %d is gone, dropping its schedule", planID)
		s.RemoveBackupPlan(planID)
		return
	}
	if !plan.Enabled {
		return
	}
	s.mu.Lock()
	runner := s.backup
	s.mu.Unlock()
	if runner == nil {
		log.Printf("Backup plan %d (%s): %v", plan.ID, plan.Name, ErrNoBackupRunner)
		return
	}
	run, err := runner.RunPlanScheduled(context.Background(), plan.ID)
	if err != nil {
		log.Printf("Backup plan %d (%s): run failed: %v", plan.ID, plan.Name, err)
		return
	}
	if run == nil {
		return
	}
	switch run.Status {
	case models.BackupRunStatusSkipped:
		log.Printf("Backup plan %d (%s): skipped: %s", plan.ID, plan.Name, run.Error)
	case models.BackupRunStatusOK:
		log.Printf("Backup plan %d (%s): run ok, snapshot %s, %.1fs",
			plan.ID, plan.Name, run.SnapshotID, run.DurationS)
	default:
		log.Printf("Backup plan %d (%s): run failed: %s", plan.ID, plan.Name, run.Error)
	}
}
