package backup_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hermes-scheduler/hermes/internal/models"
)

// writeRetentionRestic writes a fake restic that appends one line per
// invocation to dir/calls — the subcommand and its arguments joined with
// spaces — and prints dir/stdout.txt on stdout and dir/stderr.txt on
// stderr. It exits 0, except for a forget call when dir/forget-fail
// exists, which fails the way a repository that could not be locked
// does, and except for every call when dir/fail-all exists.
func writeRetentionRestic(t *testing.T, dir string) string {
	t.Helper()
	for _, name := range []string{"stdout.txt", "stderr.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	script := "#!/bin/sh\n" +
		"[ \"$1\" = cat ] && exit 0\n" +
		"printf '%s\\n' \"$*\" >> \"" + dir + "/calls\"\n" +
		"cat \"" + dir + "/stdout.txt\"\n" +
		"cat \"" + dir + "/stderr.txt\" >&2\n" +
		"if [ -f \"" + dir + "/fail-all\" ]; then\n" +
		"  echo \"Fatal: unable to open repo (was: " + testPassword + ")\" >&2\n" +
		"  exit 1\n" +
		"fi\n" +
		"if [ \"$1\" = \"forget\" ] && [ -f \"" + dir + "/forget-fail\" ]; then\n" +
		"  echo \"Fatal: unable to lock repository (was: " + testPassword + ")\" >&2\n" +
		"  exit 1\n" +
		"fi\n" +
		"exit 0\n"
	return writeScript(t, dir, "restic", script)
}

// markFile creates the marker that makes the fake restic fail.
func markFile(t *testing.T, dir, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

// resticCalls lists the fake restic's invocations, one entry per line
// recorded in dir/calls.
func resticCalls(t *testing.T, dir string) []string {
	t.Helper()
	path := filepath.Join(dir, "calls")
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil
	}
	text := strings.TrimSpace(readFileOrFatal(t, path))
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

func TestRunPlanAppliesRetention(t *testing.T) {
	dir := t.TempDir()
	f := newRunFixture(t, dir, writeRetentionRestic(t, dir))
	setResticOutput(t, dir, runSummaryLine+"\nkeep 7 snapshots; remove 2 snapshots\n", "")
	plan := seedRunPlan(t, f, func(p *models.BackupPlan) {
		p.Retention = models.BackupRetention{KeepLast: 7, KeepDaily: 14, KeepWeekly: 8}
	})

	run, err := f.svc.RunPlan(context.Background(), plan.ID)
	if err != nil {
		t.Fatalf("RunPlan: %v", err)
	}
	if run.Status != models.BackupRunStatusOK {
		t.Errorf("status = %q, want ok", run.Status)
	}
	if run.Warning != "" {
		t.Errorf("warning = %q, want empty", run.Warning)
	}

	calls := resticCalls(t, dir)
	if len(calls) != 2 {
		t.Fatalf("restic was called %d times, want a backup and a forget:\n%s",
			len(calls), strings.Join(calls, "\n"))
	}
	if !strings.HasPrefix(calls[0], "backup --host hermes --tag "+planTagOf(t, f, plan.ID)+" ") {
		t.Errorf("first call = %q, want the backup", calls[0])
	}
	if want := "forget --keep-last 7 --keep-daily 14 --keep-weekly 8 --prune" + tagScope(t, f, plan.ID); calls[1] != want {
		t.Errorf("forget call = %q, want %q", calls[1], want)
	}

	logText := readFileOrFatal(t, run.LogPath)
	for _, want := range []string{
		"restic forget --keep-last 7",
		"retention: forget finished",
		"keep 7 snapshots; remove 2 snapshots",
		"run ok",
	} {
		if !strings.Contains(logText, want) {
			t.Errorf("log is missing %q:\n%s", want, logText)
		}
	}
	assertNoSecrets(t, "run log", logText)

	stored, err := f.db.GetBackupRun(run.ID)
	if err != nil {
		t.Fatalf("GetBackupRun: %v", err)
	}
	if stored == nil || stored.Warning != "" || stored.Status != models.BackupRunStatusOK {
		t.Errorf("stored run = %+v, want ok without a warning", stored)
	}
}

func TestRunPlanAppendOnlyDestinationDoesNotPrune(t *testing.T) {
	dir := t.TempDir()
	f := newRunFixture(t, dir, writeRetentionRestic(t, dir))
	setResticOutput(t, dir, runSummaryLine+"\n", "")
	plan := seedRunPlan(t, f, func(p *models.BackupPlan) {
		p.Retention = models.BackupRetention{KeepLast: 7, KeepDaily: 14}
	})
	if err := f.db.SetBackupDestinationPrune(plan.DestinationID, false); err != nil {
		t.Fatalf("SetBackupDestinationPrune: %v", err)
	}

	run, err := f.svc.RunPlan(context.Background(), plan.ID)
	if err != nil {
		t.Fatalf("RunPlan: %v", err)
	}
	if run.Status != models.BackupRunStatusOK || run.Warning != "" {
		t.Fatalf("run = %+v, want ok without a warning", run)
	}

	calls := resticCalls(t, dir)
	if len(calls) != 2 {
		t.Fatalf("restic was called %d times, want a backup and a forget:\n%s",
			len(calls), strings.Join(calls, "\n"))
	}
	if want := "forget --keep-last 7 --keep-daily 14" + tagScope(t, f, plan.ID); calls[1] != want {
		t.Errorf("forget call = %q, want %q: an append-only repository must not be pruned", calls[1], want)
	}
}

func TestRunPlanSkipsForgetWithoutAPolicy(t *testing.T) {
	dir := t.TempDir()
	f := newRunFixture(t, dir, writeRetentionRestic(t, dir))
	setResticOutput(t, dir, runSummaryLine+"\n", "")
	plan := seedRunPlan(t, f, nil)

	run, err := f.svc.RunPlan(context.Background(), plan.ID)
	if err != nil {
		t.Fatalf("RunPlan: %v", err)
	}
	if run.Status != models.BackupRunStatusOK || run.Warning != "" {
		t.Fatalf("run = %+v, want ok without a warning", run)
	}

	calls := resticCalls(t, dir)
	if len(calls) != 1 {
		t.Fatalf("restic was called %d times, want only the backup:\n%s",
			len(calls), strings.Join(calls, "\n"))
	}
	if !strings.HasPrefix(calls[0], "backup --host hermes --tag "+planTagOf(t, f, plan.ID)+" ") {
		t.Errorf("the only call = %q, want the backup", calls[0])
	}

	logText := readFileOrFatal(t, run.LogPath)
	if !strings.Contains(logText, "skipping restic forget") {
		t.Errorf("log does not say the forget was skipped:\n%s", logText)
	}
}

func TestRunPlanForgetFailureWarns(t *testing.T) {
	dir := t.TempDir()
	f := newRunFixture(t, dir, writeRetentionRestic(t, dir))
	setResticOutput(t, dir, runSummaryLine+"\n", "")
	markFile(t, dir, "forget-fail")
	plan := seedRunPlan(t, f, func(p *models.BackupPlan) {
		p.Retention = models.BackupRetention{KeepLast: 7}
	})

	run, err := f.svc.RunPlan(context.Background(), plan.ID)
	if err != nil {
		t.Fatalf("RunPlan: %v", err)
	}
	if run.Status != models.BackupRunStatusOK {
		t.Errorf("status = %q, want ok: a failed forget must not fail the backup", run.Status)
	}
	if run.Error != "" {
		t.Errorf("error = %q, want empty", run.Error)
	}
	if !strings.Contains(run.Warning, "restic forget:") {
		t.Errorf("warning = %q, want it to name the command that failed", run.Warning)
	}
	if !strings.Contains(run.Warning, "[redacted]") || strings.Contains(run.Warning, testPassword) {
		t.Errorf("warning = %q, want the repository password scrubbed", run.Warning)
	}
	if run.SnapshotID != "ab12cd34" || run.FilesNew != 3 {
		t.Errorf("stats = snapshot %q, %d new files, want the backup's statistics kept",
			run.SnapshotID, run.FilesNew)
	}

	logText := readFileOrFatal(t, run.LogPath)
	for _, want := range []string{"warning: retention failed", "run ok with warning"} {
		if !strings.Contains(logText, want) {
			t.Errorf("log is missing %q:\n%s", want, logText)
		}
	}
	assertNoSecrets(t, "run log", logText)

	stored, err := f.db.GetBackupRun(run.ID)
	if err != nil {
		t.Fatalf("GetBackupRun: %v", err)
	}
	if stored == nil || stored.Warning != run.Warning {
		t.Errorf("stored warning = %+v, want %q", stored, run.Warning)
	}
}

func TestRunPlanFailedBackupDoesNotForget(t *testing.T) {
	dir := t.TempDir()
	f := newRunFixture(t, dir, writeRetentionRestic(t, dir))
	setResticOutput(t, dir, "", "Fatal: unable to open repo\n")
	markFile(t, dir, "fail-all")
	plan := seedRunPlan(t, f, func(p *models.BackupPlan) {
		p.Retention = models.BackupRetention{KeepLast: 7}
	})

	run, err := f.svc.RunPlan(context.Background(), plan.ID)
	if err == nil {
		t.Fatal("expected the failed backup to be reported")
	}
	if run.Status != models.BackupRunStatusFailed {
		t.Errorf("status = %q, want failed", run.Status)
	}
	if run.Warning != "" {
		t.Errorf("warning = %q, want empty: retention never ran", run.Warning)
	}

	calls := resticCalls(t, dir)
	if len(calls) != 1 {
		t.Fatalf("restic was called %d times, want only the backup:\n%s",
			len(calls), strings.Join(calls, "\n"))
	}
	if !strings.HasPrefix(calls[0], "backup --host hermes --tag "+planTagOf(t, f, plan.ID)+" ") {
		t.Errorf("the only call = %q, want the backup", calls[0])
	}
}

func planTagOf(t *testing.T, f *runFixture, planID int64) string {
	t.Helper()
	plan, err := f.db.GetBackupPlan(planID)
	if err != nil || plan == nil || plan.CreatedAt.IsZero() {
		t.Fatalf("GetBackupPlan = %+v, %v", plan, err)
	}
	return fmt.Sprintf("hermes-plan-%d-%d", plan.ID, plan.CreatedAt.Unix())
}

func tagScope(t *testing.T, f *runFixture, planID int64) string {
	t.Helper()
	return " --tag " + planTagOf(t, f, planID) + " --group-by tags"
}
