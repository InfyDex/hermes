package backup_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/models"
	"github.com/hermes-scheduler/hermes/internal/testutil"
)

// Real restic: the tmp preset is anchored to /tmp and /var/tmp, and no
// exclude drops a pre-step dump, even with staging below /tmp.
func TestIntegrationResticTmpPreset(t *testing.T) {
	bin := realResticBin(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	// makeDir returns a new directory under parent, removed afterwards.
	makeDir := func(parent string) string {
		t.Helper()
		dir, err := os.MkdirTemp(parent, "hermes-test-*")
		if err != nil {
			t.Skipf("cannot write %s: %v", parent, err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		return dir
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if strings.HasPrefix(wd, "/tmp/") || strings.HasPrefix(wd, "/var/tmp/") {
		t.Skip("needs a working directory outside /tmp and /var/tmp")
	}
	outside := makeDir(wd)
	inTmp, inVarTmp := makeDir("/tmp"), makeDir("/var/tmp")
	writeFile(t, filepath.Join(outside, "tmp", "nested.txt"), "kept")
	writeFile(t, filepath.Join(inTmp, "scratch.txt"), "excluded")
	writeFile(t, filepath.Join(inVarTmp, "scratch.txt"), "excluded")

	db := testutil.TestDB(t)
	// Glob characters in the path must not break the re-include.
	staging := filepath.Join(inTmp, "staging [1]")
	cache := filepath.Join(inTmp, "cache")
	runner := &fakePreStepRunner{fn: func(_ context.Context, _ []string, outFile string) error {
		return os.WriteFile(outFile, []byte("dump"), 0o600)
	}}
	svc := backup.NewServiceWithRuns(db, newTestSealer(t, testKey),
		backup.Restic{Bin: bin, CacheDir: cache}, staging, filepath.Join(inTmp, "logs"),
		backup.PreStepExecutor{StagingBase: staging, Runner: runner})
	in := validLocalInput()
	in.Location = filepath.Join(inTmp, "repo")
	dest, err := svc.Create(in)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Init(ctx, dest.ID); err != nil {
		t.Fatal(err)
	}

	// The second set of sources contains the staging directory.
	for i, sources := range [][]string{{outside, inTmp, inVarTmp}, {outside, inTmp}} {
		plan := &models.BackupPlan{
			Name: []string{"apart", "around"}[i], DestinationID: dest.ID, Sources: sources,
			CronExpr:       "0 30 2 * * *",
			ExcludePresets: []string{"tmp"},
			Excludes:       []string{"*.sql"},
			PreSteps:       []models.BackupPreStep{{Type: "custom", Container: "db", Command: "dump", OutputFile: "db.sql"}},
		}
		if err := db.CreateBackupPlan(plan); err != nil {
			t.Fatal(err)
		}
		run, err := svc.RunPlan(ctx, plan.ID)
		if err != nil || run.Warning != "" {
			t.Fatalf("run = %+v, %v", run, err)
		}

		cmd := exec.CommandContext(ctx, bin, "ls", run.SnapshotID)
		cmd.Env = append(os.Environ(), "RESTIC_REPOSITORY="+in.Location,
			"RESTIC_PASSWORD="+in.Password, "RESTIC_CACHE_DIR="+cache)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("restic ls: %v", err)
		}
		files := strings.Split(string(out), "\n")
		nested := filepath.Join(outside, "tmp", "nested.txt")
		dump := filepath.Join(backup.StagingDirFor(staging, plan.ID), "db.sql")
		for _, want := range []string{nested, dump} {
			if !slices.Contains(files, want) {
				t.Errorf("%s: snapshot lacks %q:\n%s", plan.Name, want, out)
			}
		}
		if strings.Contains(string(out), "scratch.txt") {
			t.Errorf("%s: snapshot holds files below /tmp or /var/tmp:\n%s", plan.Name, out)
		}
	}
}
