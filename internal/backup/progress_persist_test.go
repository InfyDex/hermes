package backup_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/database"
	"github.com/hermes-scheduler/hermes/internal/models"
)

type funcPreStepRunner func(ctx context.Context, outFile string) error

func (f funcPreStepRunner) Run(ctx context.Context, _ []string, outFile string) error {
	return f(ctx, outFile)
}

func seedPreStepPlan(t *testing.T, f *runFixture, runner backup.PreStepRunner) *models.BackupPlan {
	t.Helper()
	f.svc = backup.NewServiceWithRuns(f.db, newTestSealer(t, testKey), backup.Restic{Bin: f.bin},
		f.staging, f.logs, backup.PreStepExecutor{StagingBase: f.staging, Runner: runner})
	return seedRunPlan(t, f, func(p *models.BackupPlan) {
		p.PreSteps = []models.BackupPreStep{{Type: models.PreStepTypeMySQL, Container: "db", OutputFile: "db.sql"}}
	})
}

// Phase changes are saved at once, status lines inside the save
// interval are not, and the snapshot outlives the process.
func TestRunPlanPersistsProgress(t *testing.T) {
	dir := t.TempDir()
	script := `#!/bin/sh
echo '{"message_type":"status","percent_done":0.5,"total_bytes":400,"bytes_done":200,"current_files":["/src/a"]}'
echo '{"message_type":"summary","snapshot_id":"abc123"}'
`
	f := newRunFixture(t, dir, writeScript(t, dir, "restic", script))
	dbPath := filepath.Join(dir, "jobs.db")
	fileDB, err := database.New(dbPath)
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	defer fileDB.Close()
	f.db = fileDB
	var duringPreStep backup.Progress
	plan := seedPreStepPlan(t, f, funcPreStepRunner(func(ctx context.Context, outFile string) error {
		if deadline, ok := ctx.Deadline(); ok {
			t.Errorf("run context has a deadline: %v", deadline)
		}
		runs, err := f.db.ListBackupRuns(1, 0)
		if err != nil || len(runs) != 1 {
			t.Fatalf("runs = %v, %v", runs, err)
		}
		data, err := f.db.GetBackupRunProgress(runs[0].ID)
		if err != nil {
			t.Fatalf("GetBackupRunProgress: %v", err)
		}
		if err := json.Unmarshal([]byte(data), &duringPreStep); err != nil {
			t.Fatalf("saved progress %q: %v", data, err)
		}
		return os.WriteFile(outFile, []byte("dump"), 0o600)
	}))

	run, err := f.svc.RunPlan(context.Background(), plan.ID)
	if err != nil {
		t.Fatalf("RunPlan: %v", err)
	}
	if duringPreStep.Phase != backup.PhasePreSteps || duringPreStep.Step != "dumping mysql" {
		t.Errorf("saved during pre-step = %+v", duringPreStep)
	}

	// A new database handle and service, as after a restart.
	db, err := database.New(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer db.Close()
	svc := backup.NewService(db, nil, backup.Restic{})
	got, ok, err := svc.RunProgress(run.ID)
	if err != nil || !ok {
		t.Fatalf("RunProgress = %v, %v", ok, err)
	}
	// The status line came within 30s of the phase change.
	if got.Phase != backup.PhaseBackup || got.BytesDone != 0 || got.RunID != run.ID ||
		got.PlanID != plan.ID || len(got.CurrentFiles) != 0 {
		t.Errorf("reloaded progress = %+v", got)
	}

	if _, ok, err := svc.RunProgress(run.ID + 100); ok || err != nil {
		t.Errorf("unknown run = %v, %v", ok, err)
	}
	if err := db.SetBackupRunProgress(run.ID, "{"); err != nil {
		t.Fatalf("SetBackupRunProgress: %v", err)
	}
	if _, ok, err := svc.RunProgress(run.ID); ok || err == nil {
		t.Errorf("corrupt snapshot = %v, %v", ok, err)
	}
}

func TestRunPlanPanicStopsTracking(t *testing.T) {
	dir := t.TempDir()
	f := newRunFixture(t, dir, writeScript(t, dir, "restic", "#!/bin/sh\n"))
	plan := seedPreStepPlan(t, f, funcPreStepRunner(func(context.Context, string) error {
		if p, ok, err := f.svc.RunProgress(1); !ok || err != nil || p.Phase != backup.PhasePreSteps {
			t.Errorf("live progress = %+v, %v, %v", p, ok, err)
		}
		panic("boom")
	}))

	func() {
		defer func() {
			if recover() == nil {
				t.Error("no panic")
			}
		}()
		_, _ = f.svc.RunPlan(context.Background(), plan.ID)
	}()
	if list := f.svc.Progress().List(); len(list) != 0 {
		t.Errorf("still tracked: %+v", list)
	}
}
