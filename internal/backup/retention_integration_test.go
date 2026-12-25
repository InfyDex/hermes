package backup_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/models"
	"github.com/hermes-scheduler/hermes/internal/testutil"
)

// Real restic: keep_last 1 with pre-steps,
// two plans with the same sources in one repository, a snapshot from
// another host name and per-run staging path, and an untagged one from before plan tags.
func TestIntegrationResticRetentionByPlan(t *testing.T) {
	bin := realResticBin(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	writeFile(t, filepath.Join(src, "a.txt"), "alpha")
	db := testutil.TestDB(t)
	staging := filepath.Join(dir, "staging")
	cache := filepath.Join(dir, "cache")
	svc := backup.NewServiceWithRuns(db, newTestSealer(t, testKey),
		backup.Restic{Bin: bin, CacheDir: cache}, staging, filepath.Join(dir, "logs"),
		backup.PreStepExecutor{StagingBase: staging, Runner: &fakePreStepRunner{}})
	in := validLocalInput()
	in.Location = filepath.Join(dir, "repo")
	dest, err := svc.Create(in)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Init(ctx, dest.ID); err != nil {
		t.Fatal(err)
	}
	restic := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(ctx, bin, args...)
		cmd.Env = append(os.Environ(), "RESTIC_REPOSITORY="+in.Location,
			"RESTIC_PASSWORD="+in.Password, "RESTIC_CACHE_DIR="+cache)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("restic %v: %v\n%s", args, err, out)
		}
	}
	snapshots := func() []backup.Snapshot {
		t.Helper()
		s, err := svc.ListSnapshots(ctx, dest.ID, backup.SnapshotFilter{})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	ids := func() []string {
		var out []string
		for _, s := range snapshots() {
			out = append(out, s.ID)
		}
		slices.Sort(out)
		return out
	}
	newPlan := func(name string) *models.BackupPlan {
		t.Helper()
		plan := &models.BackupPlan{
			Name: name, DestinationID: dest.ID, Sources: []string{src}, CronExpr: "0 30 2 * * *",
			PreSteps:  []models.BackupPreStep{{Type: "custom", Container: "db", Command: "dump", OutputFile: "db.sql"}},
			Retention: models.BackupRetention{KeepLast: 1},
		}
		if err := db.CreateBackupPlan(plan); err != nil {
			t.Fatal(err)
		}
		return plan
	}
	run := func(plan *models.BackupPlan) string {
		t.Helper()
		r, err := svc.RunPlan(ctx, plan.ID)
		if err != nil || r.Warning != "" {
			t.Fatalf("run %s = %+v, %v", plan.Name, r, err)
		}
		return r.SnapshotID
	}

	restic("backup", src) // legacy: no tag
	legacy := ids()[0]
	one, two := newPlan("one"), newPlan("two")
	first := run(one)
	var tag string
	for _, s := range snapshots() {
		if s.ID == first && len(s.Tags) == 1 {
			tag = s.Tags[0]
		}
	}
	if tag == "" {
		t.Fatalf("no plan tag: %+v", snapshots())
	}
	oldStaging := filepath.Join(staging, "plan-1-1700000000000000000")
	writeFile(t, filepath.Join(oldStaging, "db.sql"), "old")
	restic("backup", "--host", "old-container", "--tag", tag, src, oldStaging)
	other := run(two)

	for range 2 {
		latest := run(one)
		want := []string{legacy, other, latest}
		slices.Sort(want)
		if got := ids(); !slices.Equal(got, want) {
			t.Fatalf("snapshots = %v, want %v (legacy, plan two, latest of plan one)", got, want)
		}
	}
}
