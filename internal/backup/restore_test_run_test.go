package backup_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/models"
)

const testSnapshot = "aabbccdd11223344"

// sampleRestic lists /srv/a.txt (5 bytes, dumped as dump prints) and a
// file too large to sample; "backup" prints a summary.
func sampleRestic(t *testing.T, dir, dump string) string {
	t.Helper()
	return writeScript(t, dir, "restic", "#!/bin/sh\n"+
		"case \"$1\" in\n"+
		"ls) echo '{}'\n"+
		"  case \"$5\" in\n"+
		"  /) echo '{\"type\":\"dir\",\"path\":\"/srv\"}';;\n"+
		"  /srv) echo '{\"type\":\"file\",\"path\":\"/srv/huge\",\"size\":99999999}'\n"+
		"        echo '{\"type\":\"file\",\"path\":\"/srv/a.txt\",\"size\":5}';;\n"+
		"  esac;;\n"+
		"dump) "+dump+";;\n"+
		"backup) echo '"+runSummaryLine+"';;\n"+
		"esac\n")
}

func seedSnapshotRun(t *testing.T, f *runFixture, planID int64) {
	t.Helper()
	run := &models.BackupRun{PlanID: planID, StartedAt: time.Now(), Status: models.BackupRunStatusRunning}
	if err := f.db.CreateBackupRun(run); err != nil {
		t.Fatal(err)
	}
	run.Status, run.SnapshotID = models.BackupRunStatusOK, testSnapshot
	if err := f.db.UpdateBackupRun(run); err != nil {
		t.Fatal(err)
	}
}

func TestRestoreTestOutcomes(t *testing.T) {
	password := validLocalInput().Password
	cases := map[string]struct {
		dump       string
		noSnapshot bool
		status     string
		files      int64
		message    string
	}{
		"ok":             {dump: "printf hello", status: models.RestoreTestOK, files: 1},
		"no snapshot":    {dump: "exit 1", noSnapshot: true, status: models.RestoreTestSkipped, message: "no snapshot"},
		"mismatch":       {dump: "printf hi", status: models.RestoreTestFailed, message: "size mismatch"},
		"restic failure": {dump: "echo \"boom $RESTIC_PASSWORD\" >&2; exit 1", status: models.RestoreTestFailed, message: "boom"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			f := newRunFixture(t, dir, sampleRestic(t, dir, c.dump))
			plan := seedRunPlan(t, f, nil)
			if !c.noSnapshot {
				seedSnapshotRun(t, f, plan.ID)
			}
			got, err := f.svc.RunRestoreTest(context.Background(), plan.ID)
			if (c.status == models.RestoreTestFailed) != errors.Is(err, backup.ErrRestoreTestFailed) {
				t.Fatalf("err = %v", err)
			}
			if got.Status != c.status || got.Files != c.files || got.Bytes != c.files*5 || !strings.Contains(got.Error, c.message) {
				t.Errorf("result = %+v", got)
			}
			if err != nil && strings.Contains(err.Error()+got.Error, password) {
				t.Errorf("secret leaked: %v", err)
			}
			stored, err := f.db.LatestBackupRestoreTest(plan.ID)
			if err != nil || stored == nil || stored.Status != c.status || stored.Error != got.Error {
				t.Errorf("stored = %+v, %v", stored, err)
			}
		})
	}
}

func TestRestoreTestNothingToSample(t *testing.T) {
	dir := t.TempDir()
	f := newRunFixture(t, dir, writeScript(t, dir, "restic", "#!/bin/sh\necho '{}'\n"))
	plan := seedRunPlan(t, f, nil)
	seedSnapshotRun(t, f, plan.ID)
	got, err := f.svc.RunRestoreTest(context.Background(), plan.ID)
	if err != nil || got.Status != models.RestoreTestSkipped {
		t.Fatalf("result = %+v, %v", got, err)
	}
	if _, err := f.svc.RunRestoreTest(context.Background(), 999); !errors.Is(err, backup.ErrPlanNotFound) {
		t.Errorf("unknown plan: %v", err)
	}
	if last, err := f.db.LatestBackupRestoreTest(999); err != nil || last != nil {
		t.Errorf("never tested = %+v, %v", last, err)
	}
}

func TestRestoreTestDuringBackupRun(t *testing.T) {
	dir := t.TempDir()
	f := newRunFixture(t, dir, writeBlockingRestic(t, dir))
	plan := seedRunPlan(t, f, nil)
	done := make(chan error, 1)
	go func() {
		_, err := f.svc.RunPlan(context.Background(), plan.ID)
		done <- err
	}()
	if !waitForFile(t, filepath.Join(dir, "entered"), 10*time.Second) {
		t.Fatal("run never reached restic")
	}
	// Backing up and reading do not exclude each other: the test is not
	// lost because a run is in progress.
	got, err := f.svc.RunRestoreTest(context.Background(), plan.ID)
	if err != nil || got == nil || got.Status != models.RestoreTestSkipped {
		t.Errorf("test during run = %+v, %v", got, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "release"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestBackupRunWaitsForRestoreTest(t *testing.T) {
	dir := t.TempDir()
	dump := ": > \"" + dir + "/entered\"; while [ ! -f \"" + dir + "/release\" ]; do sleep 0.05; done; printf hello"
	f := newRunFixture(t, dir, sampleRestic(t, dir, dump))
	plan := seedRunPlan(t, f, func(p *models.BackupPlan) {
		p.Sources = []string{dir}
		p.Retention.KeepLast = 1
	})
	seedSnapshotRun(t, f, plan.ID)
	// A second plan on the same destination: its retention must wait too.
	other := *plan
	other.ID, other.Name = 0, "other"
	if err := f.db.CreateBackupPlan(&other); err != nil {
		t.Fatal(err)
	}
	tested := make(chan error, 1)
	go func() {
		_, err := f.svc.RunRestoreTest(context.Background(), plan.ID)
		tested <- err
	}()
	if !waitForFile(t, filepath.Join(dir, "entered"), 10*time.Second) {
		t.Fatal("test never reached dump")
	}
	if _, err := f.svc.RunRestoreTest(context.Background(), plan.ID); !errors.Is(err, backup.ErrRunAlreadyRunning) {
		t.Errorf("second test: %v", err)
	}
	ran := make(chan error, 2)
	for _, id := range []int64{plan.ID, other.ID} {
		go func(id int64) {
			_, err := f.svc.RunPlan(context.Background(), id)
			ran <- err
		}(id)
	}
	select {
	case err := <-ran:
		t.Fatalf("run did not wait for the test: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
	if err := os.WriteFile(filepath.Join(dir, "release"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := <-tested; err != nil {
		t.Errorf("test: %v", err)
	}
	for i := 0; i < 2; i++ {
		if err := <-ran; err != nil {
			t.Errorf("run: %v", err)
		}
	}
}

func TestRestoreTestCancelledIsNotRecorded(t *testing.T) {
	dir := t.TempDir()
	dump := ": > \"" + dir + "/entered\"; exec sleep 30"
	f := newRunFixture(t, dir, sampleRestic(t, dir, dump))
	plan := seedRunPlan(t, f, nil)
	seedSnapshotRun(t, f, plan.ID)
	hooked := 0
	f.svc.OnRestoreTestFinished(func(*models.BackupPlan, *models.BackupRestoreTest, error) { hooked++ })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := f.svc.RunRestoreTest(ctx, plan.ID)
		done <- err
	}()
	if !waitForFile(t, filepath.Join(dir, "entered"), 10*time.Second) {
		t.Fatal("test never reached dump")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
	if last, err := f.db.LatestBackupRestoreTest(plan.ID); err != nil || last != nil {
		t.Errorf("recorded = %+v, %v", last, err)
	}
	if hooked != 0 {
		t.Errorf("hook called %d times", hooked)
	}
}

func TestRestoreTestHook(t *testing.T) {
	dir := t.TempDir()
	f := newRunFixture(t, dir, sampleRestic(t, dir, "printf hi"))
	plan := seedRunPlan(t, f, nil)
	seedSnapshotRun(t, f, plan.ID)
	var got *models.BackupRestoreTest
	f.svc.OnRestoreTestFinished(func(_ *models.BackupPlan, res *models.BackupRestoreTest, _ error) { got = res })
	if _, err := f.svc.RunRestoreTest(context.Background(), plan.ID); !errors.Is(err, backup.ErrRestoreTestFailed) {
		t.Fatalf("err = %v", err)
	}
	if got == nil || got.Status != models.RestoreTestFailed {
		t.Errorf("hook result = %+v", got)
	}
}
