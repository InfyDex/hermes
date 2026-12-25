package backup_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/models"
)

// retryLine is what restic prints on a failed backend request; it
// carries the password and URL credentials to prove they are redacted.
const retryLine = `Load(<config/0000000000>, 0, 0) returned error, retrying after 1s: ` +
	`Get http://user:urlsecret@nas:8000/: ` + testPassword

// probeFixture builds a run fixture whose fake restic runs cat for the
// destination check and backupBody for anything else.
func probeFixture(t *testing.T, cat, backupBody string) (*runFixture, *models.BackupPlan) {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/sh\nif [ \"$1\" = cat ]; then\n" + cat + "\nfi\n" + backupBody + "\n"
	f := newRunFixture(t, dir, writeScript(t, dir, "restic", script))
	plan := seedRunPlan(t, f, func(p *models.BackupPlan) {
		p.PreSteps = []models.BackupPreStep{{Type: models.PreStepTypePGDumpAll, Container: "db", OutputFile: "db.sql"}}
	})
	return f, plan
}

func runLog(t *testing.T, run *models.BackupRun) string {
	t.Helper()
	log := readFileOrFatal(t, run.LogPath)
	for _, secret := range []string{testPassword, "urlsecret"} {
		if strings.Contains(log, secret) || strings.Contains(run.Error, secret) {
			t.Fatalf("secret %q leaked:\n%s\n%s", secret, log, run.Error)
		}
	}
	return log
}

func TestRunPlanDeadDestinationFailsFast(t *testing.T) {
	f, plan := probeFixture(t,
		"echo '"+retryLine+"' >&2\necho '"+retryLine+"' >&2\nexec sleep 30",
		"exit 0")
	f.svc.SetProbeTimeout(500 * time.Millisecond)

	started := time.Now()
	run, err := f.svc.RunPlan(context.Background(), plan.ID)
	if err == nil || run == nil || run.Status != models.BackupRunStatusFailed {
		t.Fatalf("run = %+v, %v", run, err)
	}
	if took := time.Since(started); took > 10*time.Second {
		t.Fatalf("took %s", took)
	}
	if len(f.runner.calls) != 0 {
		t.Fatalf("pre-steps ran against a dead destination: %v", f.runner.calls)
	}
	log := runLog(t, run)
	for _, want := range []string{
		"restic: Load(<config/0000000000>",
		"restic (1 messages not shown, last one)",
		"destination unreachable: no response within 500ms",
		"[redacted]",
	} {
		if !strings.Contains(log, want) {
			t.Errorf("log lacks %q:\n%s", want, log)
		}
	}
	if !strings.Contains(run.Error, "destination unreachable") {
		t.Errorf("run error = %q", run.Error)
	}
}

func TestRunPlanLongBackupIsNotCutOff(t *testing.T) {
	f, plan := probeFixture(t, "exit 0",
		"echo '"+retryLine+"' >&2\nsleep 1\necho '"+runSummaryLine+"'")
	f.svc.SetProbeTimeout(300 * time.Millisecond)

	run, err := f.svc.RunPlan(context.Background(), plan.ID)
	if err != nil || run.Status != models.BackupRunStatusOK {
		t.Fatalf("run = %+v, %v", run, err)
	}
	log := runLog(t, run)
	if n := strings.Count(log, "returned error, retrying after"); n != 1 {
		t.Fatalf("retry lines = %d, want 1:\n%s", n, log)
	}
}

// A repository that answers, even with an error such as being locked,
// is not reported as dead: the backup decides.
func TestRunPlanAnsweringDestinationIsNotDead(t *testing.T) {
	f, plan := probeFixture(t, "echo 'repository is already locked' >&2\nexit 11",
		"echo '"+runSummaryLine+"'")

	run, err := f.svc.RunPlan(context.Background(), plan.ID)
	if err != nil || run.Status != models.BackupRunStatusOK {
		t.Fatalf("run = %+v, %v", run, err)
	}
}

func TestRunPlanCancelledDuringProbe(t *testing.T) {
	f, plan := probeFixture(t, "exec sleep 30", "exit 0")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	run, err := f.svc.RunPlan(ctx, plan.ID)
	if !errors.Is(err, context.DeadlineExceeded) || run.Status != models.BackupRunStatusFailed {
		t.Fatalf("run = %+v, %v", run, err)
	}
	if strings.Contains(run.Error, "unreachable") {
		t.Fatalf("cancellation reported as dead: %q", run.Error)
	}
}

// A real restic against a port nobody listens on: its retry messages
// must be recognised and reach the log.
func TestIntegrationResticDeadDestination(t *testing.T) {
	bin := realResticBin(t)
	dir := t.TempDir()
	f := newRunFixture(t, dir, bin)
	repo := dir + "/s3"
	d, err := f.svc.Create(backup.DestinationInput{
		Name: "dead", Type: "s3", Location: "s3:http://127.0.0.1:1" + repo,
		Password: testPassword, AccessKey: "AKIATEST", SecretKey: "sekrit-value",
	})
	if err != nil {
		t.Fatal(err)
	}
	plan := &models.BackupPlan{Name: "p", DestinationID: d.ID, Sources: []string{dir}, CronExpr: "0 0 2 * * *"}
	if err := f.db.CreateBackupPlan(plan); err != nil {
		t.Fatal(err)
	}
	f.svc.SetProbeTimeout(8 * time.Second)

	run, err := f.svc.RunPlan(context.Background(), plan.ID)
	if err == nil || run.Status != models.BackupRunStatusFailed {
		t.Fatalf("run = %+v, %v", run, err)
	}
	logData, err := os.ReadFile(run.LogPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"restic: ", "retrying after", "destination unreachable"} {
		if !strings.Contains(string(logData), want) {
			t.Errorf("log lacks %q:\n%s", want, logData)
		}
	}
	if strings.Contains(string(logData), "sekrit-value") {
		t.Error("secret key in the log")
	}
}
