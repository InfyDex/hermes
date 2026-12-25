package backup_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/models"
	"github.com/hermes-scheduler/hermes/internal/testutil"
)

// Real restic: a second run of unchanged data of a plan with pre-steps
// uses the first snapshot as parent.
func TestIntegrationResticParentSnapshot(t *testing.T) {
	bin := realResticBin(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	writeFile(t, filepath.Join(src, "a.txt"), "alpha")
	writeFile(t, filepath.Join(src, "b.txt"), "bravo")
	db := testutil.TestDB(t)
	staging := filepath.Join(dir, "staging")
	cache := filepath.Join(dir, "cache")
	runner := &fakePreStepRunner{fn: func(_ context.Context, _ []string, outFile string) error {
		return os.WriteFile(outFile, []byte("dump"), 0o600)
	}}
	svc := backup.NewServiceWithRuns(db, newTestSealer(t, testKey),
		backup.Restic{Bin: bin, CacheDir: cache}, staging, filepath.Join(dir, "logs"),
		backup.PreStepExecutor{StagingBase: staging, Runner: runner})
	in := validLocalInput()
	in.Location = filepath.Join(dir, "repo")
	dest, err := svc.Create(in)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Init(ctx, dest.ID); err != nil {
		t.Fatal(err)
	}
	plan := &models.BackupPlan{
		Name: "p", DestinationID: dest.ID, Sources: []string{src}, CronExpr: "0 30 2 * * *",
		PreSteps: []models.BackupPreStep{{Type: "custom", Container: "db", Command: "dump", OutputFile: "db.sql"}},
	}
	if err := db.CreateBackupPlan(plan); err != nil {
		t.Fatal(err)
	}
	run := func() *models.BackupRun {
		t.Helper()
		r, err := svc.RunPlan(ctx, plan.ID)
		if err != nil || r.Warning != "" {
			t.Fatalf("run = %+v, %v", r, err)
		}
		return r
	}

	first, second := run(), run()
	// The dump is written anew each run, so restic reads it again; its
	// content is deduplicated.
	if second.FilesNew != 0 || second.FilesChanged > 1 {
		t.Errorf("second run: %d new / %d changed files, want 0 new and at most the dump changed",
			second.FilesNew, second.FilesChanged)
	}

	cmd := exec.CommandContext(ctx, bin, "cat", "snapshot", second.SnapshotID)
	cmd.Env = append(os.Environ(), "RESTIC_REPOSITORY="+in.Location,
		"RESTIC_PASSWORD="+in.Password, "RESTIC_CACHE_DIR="+cache)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("restic cat snapshot: %v", err)
	}
	var snapshot struct {
		Parent   string `json:"parent"`
		Hostname string `json:"hostname"`
	}
	if err := json.Unmarshal(out, &snapshot); err != nil {
		t.Fatalf("parse snapshot: %v\n%s", err, out)
	}
	if snapshot.Parent != first.SnapshotID || snapshot.Hostname != "hermes" {
		t.Errorf("snapshot parent %q host %q, want parent %q host hermes",
			snapshot.Parent, snapshot.Hostname, first.SnapshotID)
	}
}
