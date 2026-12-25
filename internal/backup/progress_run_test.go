package backup_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/models"
)

type progressPreStepRunner struct {
	svc  *backup.Service
	seen []backup.Progress
}

func (r *progressPreStepRunner) Run(_ context.Context, _ []string, outFile string) error {
	r.seen = append(r.seen, r.svc.Progress().List()...)
	return os.WriteFile(outFile, []byte("dump"), 0o600)
}

// The run reports each phase while it happens, and status lines stay
// out of the run log.
func TestRunPlanReportsProgress(t *testing.T) {
	dir := t.TempDir()
	// backup and forget each wait for their release file.
	script := `#!/bin/sh
d="` + dir + `"
wait_for() { i=0; while [ ! -f "$d/$1" ] && [ $i -lt 200 ]; do sleep 0.05; i=$((i+1)); done; }
[ "$1" = cat ] && exit 0
for a in "$@"; do
  if [ "$a" = forget ]; then : > "$d/forgetting"; wait_for release-forget; exit 0; fi
done
echo "$RESTIC_PROGRESS_FPS" > "$d/fps"
echo '{"message_type":"status","seconds_remaining":4,"percent_done":0.25,"total_files":4,"files_done":1,"total_bytes":400,"bytes_done":100,"current_files":["/src/a"]}'
wait_for release-backup
echo '{"message_type":"error","error":{"message":"open /src/x: permission denied"},"during":"archival","item":"/src/x"}' >&2
echo '{"message_type":"summary","files_new":4,"snapshot_id":"abc123"}'
`
	f := newRunFixture(t, dir, writeScript(t, dir, "restic", script))
	runner := &progressPreStepRunner{}
	svc := backup.NewServiceWithRuns(f.db, newTestSealer(t, testKey), backup.Restic{Bin: f.bin},
		f.staging, f.logs, backup.PreStepExecutor{StagingBase: f.staging, Runner: runner})
	f.svc, runner.svc = svc, svc
	plan := seedRunPlan(t, f, func(p *models.BackupPlan) {
		p.PreSteps = []models.BackupPreStep{{Type: models.PreStepTypePGDumpAll, Container: "db", OutputFile: "db.sql"}}
		p.Retention = models.BackupRetention{KeepLast: 1}
	})

	type outcome struct {
		run *models.BackupRun
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		run, err := svc.RunPlan(context.Background(), plan.ID)
		done <- outcome{run, err}
	}()
	release := func(name string) {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatalf("release: %v", err)
		}
	}
	defer release("release-forget")
	defer release("release-backup")

	var during backup.Progress
	for deadline := time.Now().Add(5 * time.Second); during.BytesDone == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no progress during the backup")
		}
		if list := svc.Progress().List(); len(list) == 1 {
			during = list[0]
		}
	}
	if during.Phase != backup.PhaseBackup || during.Percent != 25 || during.PlanID != plan.ID ||
		during.ETASeconds == nil || *during.ETASeconds != 4 {
		t.Errorf("progress during backup = %+v", during)
	}
	release("release-backup")
	if !waitForFile(t, filepath.Join(dir, "forgetting"), 5*time.Second) {
		t.Fatal("retention did not start")
	}
	if p, ok := svc.Progress().Get(during.RunID); !ok || p.Phase != backup.PhaseRetention {
		t.Errorf("progress during retention = %+v, %v", p, ok)
	}
	release("release-forget")

	result := <-done
	if result.err != nil || result.run.SnapshotID != "abc123" || result.run.FilesNew != 4 {
		t.Fatalf("run = %+v, %v", result.run, result.err)
	}
	if len(runner.seen) != 1 || runner.seen[0].Phase != backup.PhasePreSteps || runner.seen[0].Step != "dumping postgres" {
		t.Errorf("progress during pre-step = %+v", runner.seen)
	}
	if list := svc.Progress().List(); len(list) != 0 {
		t.Errorf("finished run still tracked: %+v", list)
	}
	fps, err := os.ReadFile(filepath.Join(dir, "fps"))
	if err != nil || strings.TrimSpace(string(fps)) != "1" {
		t.Errorf("RESTIC_PROGRESS_FPS = %q, %v", fps, err)
	}
	logData, err := os.ReadFile(result.run.LogPath)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	if log := string(logData); strings.Contains(log, "message_type") ||
		!strings.Contains(log, "error: open /src/x: permission denied") {
		t.Errorf("run log:\n%s", log)
	}
}
