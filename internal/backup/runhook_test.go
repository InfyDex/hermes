package backup_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/models"
)

func TestRunPlanCallsHook(t *testing.T) {
	dir := t.TempDir()
	bin := writeRecordingRestic(t, dir, 0)
	f := newRunFixture(t, dir, bin)
	setResticOutput(t, dir, runSummaryLine+"\n", "")
	plan := seedRunPlan(t, f, nil)

	var calls int
	var gotRun *models.BackupRun
	var gotErr error
	hook := func(p *models.BackupPlan, run *models.BackupRun, err error) {
		calls++
		gotRun, gotErr = run, err
		if p.ID != plan.ID {
			t.Errorf("plan = %d, want %d", p.ID, plan.ID)
		}
	}

	f.svc.OnRunFinished(hook)
	if _, err := f.svc.RunPlan(context.Background(), plan.ID); err != nil {
		t.Fatalf("RunPlan: %v", err)
	}
	if calls != 1 || gotRun == nil || gotErr != nil {
		t.Fatalf("calls = %d, run = %v, err = %v", calls, gotRun, gotErr)
	}

	// The repository secrets cannot be opened with another key, so the
	// run fails before it has a row.
	other := backup.NewServiceWithRuns(f.db, newTestSealer(t, "another-key-of-at-least-32-bytes!!"),
		backup.Restic{Bin: bin}, filepath.Join(dir, "staging"), filepath.Join(dir, "logs"), backup.PreStepExecutor{})
	other.OnRunFinished(hook)
	if _, err := other.RunPlan(context.Background(), plan.ID); err == nil {
		t.Fatal("want a pre-flight failure")
	}
	if calls != 2 || gotRun != nil || gotErr == nil {
		t.Fatalf("calls = %d, run = %v, err = %v", calls, gotRun, gotErr)
	}
}
