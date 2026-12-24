package scheduler_test

import (
	"context"
	"errors"
	"testing"

	"github.com/hermes-scheduler/hermes/internal/models"
	"github.com/hermes-scheduler/hermes/internal/scheduler"
	"github.com/hermes-scheduler/hermes/internal/testutil"
)

func (f *fakeBackupRunner) RunRestoreTest(_ context.Context, planID int64) (*models.BackupRestoreTest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tested = append(f.tested, planID)
	if f.testErr != nil {
		return nil, f.testErr
	}
	return &models.BackupRestoreTest{PlanID: planID, Status: models.RestoreTestOK}, nil
}

func TestRestoreTestScheduleFollowsTheToggle(t *testing.T) {
	db, _, sched, _ := testutil.TestStack(t)
	t.Cleanup(func() { sched.Stop() })
	sched.SetBackupRunner(&fakeBackupRunner{})
	if err := scheduler.ValidateCron(scheduler.RestoreTestCron); err != nil {
		t.Fatal(err)
	}
	plan := seedPlan(t, db, "nightly", "0 30 2 * * *", true)

	steps := []struct {
		name                       string
		enabled, restoreTest, want bool
	}{
		{"default off", true, false, false},
		{"on", true, true, true},
		{"replaced", true, true, true},
		{"plan disabled", false, true, false},
		{"off again", true, false, false},
	}
	for _, step := range steps {
		plan.Enabled, plan.RestoreTest = step.enabled, step.restoreTest
		if err := sched.AddBackupPlan(plan); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if got := sched.HasRestoreTest(plan.ID); got != step.want {
			t.Errorf("%s: scheduled = %v, want %v", step.name, got, step.want)
		}
	}

	plan.Enabled, plan.RestoreTest = true, true
	if err := sched.AddBackupPlan(plan); err != nil {
		t.Fatal(err)
	}
	sched.RemoveBackupPlan(plan.ID)
	if sched.HasRestoreTest(plan.ID) {
		t.Error("still scheduled after RemoveBackupPlan")
	}
}

func TestFireRestoreTest(t *testing.T) {
	db, _, sched, _ := testutil.TestStack(t)
	t.Cleanup(func() { sched.Stop() })
	plan := seedPlan(t, db, "nightly", "0 30 2 * * *", true)
	sched.FireRestoreTest(plan.ID) // not opted in

	plan.RestoreTest = true
	if err := db.UpdateBackupPlan(plan); err != nil {
		t.Fatal(err)
	}
	sched.FireRestoreTest(plan.ID) // no runner yet
	runner := &fakeBackupRunner{}
	sched.SetBackupRunner(runner)
	sched.FireRestoreTest(plan.ID)
	runner.testErr = errors.New("boom")
	sched.FireRestoreTest(plan.ID)
	if len(runner.tested) != 2 {
		t.Errorf("tested = %v, want two calls", runner.tested)
	}

	if err := sched.AddBackupPlan(plan); err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteBackupPlan(plan.ID); err != nil {
		t.Fatal(err)
	}
	sched.FireRestoreTest(plan.ID)
	if sched.HasRestoreTest(plan.ID) || len(runner.tested) != 2 {
		t.Errorf("deleted plan: tested = %v", runner.tested)
	}
}
