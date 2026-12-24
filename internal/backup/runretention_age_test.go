package backup_test

import (
	"context"
	"testing"
	"time"

	"github.com/hermes-scheduler/hermes/internal/models"
	"github.com/hermes-scheduler/hermes/internal/monitor"
)

func TestPruneRunsKeepsLastSuccessPerPlan(t *testing.T) {
	dir := t.TempDir()
	f := newRunFixture(t, dir, writeRecordingRestic(t, dir, 0))
	first := seedRunPlan(t, f, nil)
	first.Enabled = true
	if err := f.db.UpdateBackupPlan(first); err != nil {
		t.Fatalf("UpdateBackupPlan: %v", err)
	}
	second := *first
	second.ID, second.Name = 0, "second"
	if err := f.db.CreateBackupPlan(&second); err != nil {
		t.Fatalf("CreateBackupPlan: %v", err)
	}

	old := time.Now().UTC().Add(-100 * 24 * time.Hour)
	var kept, pruned []*models.BackupRun
	for _, id := range []int64{first.ID, second.ID} {
		pruned = append(pruned, seedRun(t, f, id, old.Add(-time.Hour), models.BackupRunStatusOK, false))
		kept = append(kept, seedRun(t, f, id, old, models.BackupRunStatusOK, false))
		pruned = append(pruned, seedRun(t, f, id, old.Add(time.Hour), models.BackupRunStatusFailed, false))
	}
	// Runs of a plan that no longer exists protect nothing.
	pruned = append(pruned, seedRun(t, f, second.ID+100, old, models.BackupRunStatusOK, false))

	removed, err := f.svc.PruneRuns(90)
	if err != nil {
		t.Fatalf("PruneRuns: %v", err)
	}
	if removed != len(pruned) {
		t.Errorf("removed = %d, want %d", removed, len(pruned))
	}
	for _, run := range kept {
		row, err := f.db.GetBackupRun(run.ID)
		if err != nil || row == nil {
			t.Errorf("last success %d: row = %v, err = %v, want it kept", run.ID, row, err)
		}
		if !fileExists(t, run.LogPath) {
			t.Errorf("log %s of the kept run is gone", run.LogPath)
		}
	}

	results, err := monitor.BackupAge{Store: f.db, MaxAge: 200 * 24 * time.Hour}.Run(context.Background())
	if err != nil {
		t.Fatalf("BackupAge: %v", err)
	}
	// Both plans are new, so only a max age measured from the last
	// success can tell them apart from never-succeeded ones.
	stale, err := monitor.BackupAge{Store: f.db, MaxAge: 99 * 24 * time.Hour}.Run(context.Background())
	if err != nil {
		t.Fatalf("BackupAge: %v", err)
	}
	if len(results) != 2 || len(stale) != 2 {
		t.Fatalf("results = %+v, stale = %+v, want 2 each", results, stale)
	}
	for i := range results {
		if results[i].Level != monitor.OK {
			t.Errorf("result = %+v, want OK", results[i])
		}
		if stale[i].Level != monitor.Crit {
			t.Errorf("result = %+v, want Crit from the kept run's age", stale[i])
		}
	}
}
