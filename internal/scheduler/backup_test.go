package scheduler_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/database"
	"github.com/hermes-scheduler/hermes/internal/models"
	"github.com/hermes-scheduler/hermes/internal/scheduler"
	"github.com/hermes-scheduler/hermes/internal/testutil"
)

// The server installs the backup service as the runner. This pins that
// it still satisfies the interface the scheduler calls, so a change to
// backup.Service.RunPlanScheduled cannot silently break the wiring.
var _ scheduler.BackupRunner = (*backup.Service)(nil)

// fakeBackupRunner records the plans the scheduler fires and answers
// with whatever fn returns, or with a successful run when fn is nil.
type fakeBackupRunner struct {
	mu    sync.Mutex
	fired []int64
	fn    func(planID int64) (*models.BackupRun, error)

	tested  []int64 // restore tests fired
	testErr error
}

func (f *fakeBackupRunner) RunPlanScheduled(_ context.Context, planID int64) (*models.BackupRun, error) {
	f.mu.Lock()
	f.fired = append(f.fired, planID)
	fn := f.fn
	f.mu.Unlock()
	if fn != nil {
		return fn(planID)
	}
	return &models.BackupRun{PlanID: planID, Status: models.BackupRunStatusOK, SnapshotID: "ab12cd34"}, nil
}

// calls returns how many times the runner was called.
func (f *fakeBackupRunner) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.fired)
}

// seedPlan creates a destination and a backup plan for it.
func seedPlan(t *testing.T, db *database.DB, name, cronExpr string, enabled bool) *models.BackupPlan {
	t.Helper()
	d := &models.BackupDestination{
		Name:     "dest-" + name,
		Type:     "local",
		Location: t.TempDir(),
	}
	if err := db.CreateBackupDestination(d); err != nil {
		t.Fatalf("create destination: %v", err)
	}
	p := &models.BackupPlan{
		Name:          name,
		DestinationID: d.ID,
		Sources:       []string{"/srv/data"},
		CronExpr:      cronExpr,
		Enabled:       enabled,
	}
	if err := db.CreateBackupPlan(p); err != nil {
		t.Fatalf("create plan: %v", err)
	}
	return p
}

func TestAddBackupPlanSchedulesAndRemoves(t *testing.T) {
	db, _, sched, _ := testutil.TestStack(t)
	t.Cleanup(func() { sched.Stop() })
	sched.SetBackupRunner(&fakeBackupRunner{})
	if err := sched.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	plan := seedPlan(t, db, "nightly", "0 30 2 * * *", true)

	if err := sched.AddBackupPlan(plan); err != nil {
		t.Fatalf("AddBackupPlan: %v", err)
	}
	if next := sched.NextBackupRun(plan.ID); next == nil {
		t.Fatal("expected a next run for an enabled plan")
	}

	sched.RemoveBackupPlan(plan.ID)
	if next := sched.NextBackupRun(plan.ID); next != nil {
		t.Fatalf("expected no next run after RemoveBackupPlan, got %v", next)
	}
	sched.RemoveBackupPlan(plan.ID)
}

func TestAddBackupPlanDisabledUnscheduLes(t *testing.T) {
	db, _, sched, _ := testutil.TestStack(t)
	t.Cleanup(func() { sched.Stop() })
	sched.SetBackupRunner(&fakeBackupRunner{})
	if err := sched.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	plan := seedPlan(t, db, "toggle", "0 30 2 * * *", true)

	if err := sched.AddBackupPlan(plan); err != nil {
		t.Fatalf("AddBackupPlan: %v", err)
	}
	plan.Enabled = false
	if err := sched.AddBackupPlan(plan); err != nil {
		t.Fatalf("AddBackupPlan (disabled): %v", err)
	}
	if next := sched.NextBackupRun(plan.ID); next != nil {
		t.Fatalf("a disabled plan must not stay scheduled, next run %v", next)
	}

	plan.Enabled = true
	if err := sched.AddBackupPlan(plan); err != nil {
		t.Fatalf("AddBackupPlan (re-enabled): %v", err)
	}
	if next := sched.NextBackupRun(plan.ID); next == nil {
		t.Fatal("expected the re-enabled plan to be scheduled again")
	}
}

func TestAddBackupPlanRejectsBadCron(t *testing.T) {
	db, _, sched, _ := testutil.TestStack(t)
	t.Cleanup(func() { sched.Stop() })
	sched.SetBackupRunner(&fakeBackupRunner{})
	if err := sched.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	plan := seedPlan(t, db, "bad-cron", "0 30 2 * * *", true)

	// The store rejects these, so the scheduler has to reject them
	// too: a plan can reach it with a bad expression by other means
	// (a hand-edited database, an older schema).
	for _, expr := range []string{"not a cron", "0 30 2 * *", "TZ=UTC", "CRON_TZ=Europe/Berlin"} {
		plan.CronExpr = expr
		if err := sched.AddBackupPlan(plan); err == nil {
			t.Errorf("AddBackupPlan(%q) = nil, want an error", expr)
		}
		if next := sched.NextBackupRun(plan.ID); next != nil {
			t.Errorf("AddBackupPlan(%q) scheduled %v, want nothing", expr, next)
		}
	}
}

func TestAddBackupPlanWithoutRunner(t *testing.T) {
	db, _, sched, _ := testutil.TestStack(t)
	t.Cleanup(func() { sched.Stop() })
	if err := sched.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	plan := seedPlan(t, db, "no-runner", "0 30 2 * * *", true)

	if err := sched.AddBackupPlan(plan); !errors.Is(err, scheduler.ErrNoBackupRunner) {
		t.Errorf("AddBackupPlan = %v, want ErrNoBackupRunner", err)
	}
	if next := sched.NextBackupRun(plan.ID); next != nil {
		t.Errorf("next run = %v, want nil without a runner", next)
	}
}

func TestAddBackupPlanReplacesItsEntry(t *testing.T) {
	db, _, sched, _ := testutil.TestStack(t)
	t.Cleanup(func() { sched.Stop() })
	sched.SetBackupRunner(&fakeBackupRunner{})
	if err := sched.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	// Once a year, so the first next run is far away and the second
	// registration is unambiguously sooner.
	plan := seedPlan(t, db, "reschedule", "0 0 0 1 1 *", true)

	if err := sched.AddBackupPlan(plan); err != nil {
		t.Fatalf("AddBackupPlan: %v", err)
	}
	first := sched.NextBackupRun(plan.ID)
	if first == nil {
		t.Fatal("expected a next run")
	}
	plan.CronExpr = "*/1 * * * * *"
	if err := sched.AddBackupPlan(plan); err != nil {
		t.Fatalf("AddBackupPlan (rescheduled): %v", err)
	}
	second := sched.NextBackupRun(plan.ID)
	if second == nil {
		t.Fatal("expected a next run after rescheduling")
	}
	if !second.Before(*first) {
		t.Errorf("next run %v is not sooner than the old %v", second, first)
	}
	if until := time.Until(*second); until > 2*time.Second {
		t.Errorf("next run is %v away, want within 2s for a per-second schedule", until)
	}
}

func TestScheduleBackupPlansRegistersEnabledOnly(t *testing.T) {
	db, _, sched, _ := testutil.TestStack(t)
	t.Cleanup(func() { sched.Stop() })
	sched.SetBackupRunner(&fakeBackupRunner{})
	if err := sched.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	enabled := seedPlan(t, db, "on", "0 30 2 * * *", true)
	disabled := seedPlan(t, db, "off", "0 30 2 * * *", false)

	if err := sched.ScheduleBackupPlans(); err != nil {
		t.Fatalf("ScheduleBackupPlans: %v", err)
	}
	if next := sched.NextBackupRun(enabled.ID); next == nil {
		t.Error("an enabled plan was not scheduled at startup")
	}
	if next := sched.NextBackupRun(disabled.ID); next != nil {
		t.Errorf("a disabled plan was scheduled at startup (%v)", next)
	}
}

func TestScheduleBackupPlansWithoutRunner(t *testing.T) {
	db, _, sched, _ := testutil.TestStack(t)
	t.Cleanup(func() { sched.Stop() })
	seedPlan(t, db, "orphan", "0 30 2 * * *", true)

	// No runner: the plans are reported as unschedulable but the rest
	// of the startup continues, like a job that fails to schedule.
	if err := sched.ScheduleBackupPlans(); err != nil {
		t.Fatalf("ScheduleBackupPlans: %v", err)
	}
}

func TestFireBackupPlanRunsThePlan(t *testing.T) {
	db, _, sched, _ := testutil.TestStack(t)
	t.Cleanup(func() { sched.Stop() })
	fired := make(chan int64, 8)
	sched.SetBackupRunner(&fakeBackupRunner{fn: func(planID int64) (*models.BackupRun, error) {
		fired <- planID
		return &models.BackupRun{PlanID: planID, Status: models.BackupRunStatusOK, SnapshotID: "ab12cd34"}, nil
	}})
	plan := seedPlan(t, db, "fires", "*/1 * * * * *", true)

	if err := sched.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := sched.AddBackupPlan(plan); err != nil {
		t.Fatalf("AddBackupPlan: %v", err)
	}
	select {
	case id := <-fired:
		if id != plan.ID {
			t.Errorf("fired plan %d, want %d", id, plan.ID)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the plan did not fire")
	}
}

func TestFireBackupPlanStopsWhenDisabled(t *testing.T) {
	db, _, sched, _ := testutil.TestStack(t)
	t.Cleanup(func() { sched.Stop() })
	runner := &fakeBackupRunner{}
	sched.SetBackupRunner(runner)
	plan := seedPlan(t, db, "disable-me", "*/1 * * * * *", true)

	if err := sched.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := sched.AddBackupPlan(plan); err != nil {
		t.Fatalf("AddBackupPlan: %v", err)
	}
	// Wait for the plan to prove the entry is live, then turn it off
	// in the database without re-registering: the fire must stop even
	// though the cron entry is still there.
	waitForFire(t, runner, 1)
	plan.Enabled = false
	if err := db.UpdateBackupPlan(plan); err != nil {
		t.Fatalf("UpdateBackupPlan: %v", err)
	}
	time.Sleep(2500 * time.Millisecond)
	if calls := runner.calls(); calls != 1 {
		t.Errorf("runner calls = %d, want 1: a disabled plan kept firing", calls)
	}
}

func TestFireBackupPlanDropsADeletedPlan(t *testing.T) {
	db, _, sched, _ := testutil.TestStack(t)
	t.Cleanup(func() { sched.Stop() })
	runner := &fakeBackupRunner{}
	sched.SetBackupRunner(runner)
	plan := seedPlan(t, db, "gone", "*/1 * * * * *", true)

	if err := sched.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := sched.AddBackupPlan(plan); err != nil {
		t.Fatalf("AddBackupPlan: %v", err)
	}
	waitForFire(t, runner, 1)
	if err := db.DeleteBackupPlan(plan.ID); err != nil {
		t.Fatalf("DeleteBackupPlan: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for sched.NextBackupRun(plan.ID) != nil && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if next := sched.NextBackupRun(plan.ID); next != nil {
		t.Fatalf("the entry of a deleted plan is still scheduled (%v)", next)
	}
	if calls := runner.calls(); calls != 1 {
		t.Errorf("runner calls = %d, want 1: the runner ran for a deleted plan", calls)
	}
}

// waitForFire waits until the runner has been called want times.
func waitForFire(t *testing.T, runner *fakeBackupRunner, want int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for runner.calls() < want && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if runner.calls() < want {
		t.Fatalf("runner was called %d times, want %d", runner.calls(), want)
	}
}
