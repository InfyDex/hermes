package executor_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hermes-scheduler/hermes/internal/config"
	"github.com/hermes-scheduler/hermes/internal/database"
	"github.com/hermes-scheduler/hermes/internal/executor"
	"github.com/hermes-scheduler/hermes/internal/models"
	"github.com/hermes-scheduler/hermes/internal/notifier"
	"github.com/hermes-scheduler/hermes/internal/testutil"
)

func newRetentionExecutor(t *testing.T) (*executor.Executor, *database.DB, string) {
	t.Helper()
	db := testutil.TestDB(t)
	logsDir := filepath.Join(t.TempDir(), "logs")
	notif := notifier.New(db, &config.NotifyConfig{}, "http://localhost", "test")
	return executor.New(db, testutil.TestRegistry(t), logsDir, notif), db, logsDir
}

func writeRetentionLog(t *testing.T, dir, name string, age time.Duration) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("log content"), 0640); err != nil {
		t.Fatal(err)
	}
	when := time.Now().Add(-age)
	if err := os.Chtimes(path, when, when); err != nil {
		t.Fatal(err)
	}
	return path
}

func retentionLogExists(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Stat(path)
	return err == nil
}

func TestRunLogRetentionRemovesOldKeepsNew(t *testing.T) {
	exec, _, logsDir := newRetentionExecutor(t)
	old := writeRetentionLog(t, logsDir, "job_1_20260101_000000.log", 10*24*time.Hour)
	fresh := writeRetentionLog(t, logsDir, "job_2_20260102_000000.log", time.Hour)

	exec.RunLogRetention(7)

	if retentionLogExists(t, old) {
		t.Fatal("old log must be removed")
	}
	if !retentionLogExists(t, fresh) {
		t.Fatal("new log must be kept")
	}
}

func TestRunLogRetentionKeepsForeignFiles(t *testing.T) {
	exec, _, logsDir := newRetentionExecutor(t)
	other := writeRetentionLog(t, logsDir, "other.log", 30*24*time.Hour)
	badName := writeRetentionLog(t, logsDir, "job_1_notatimestamp.log", 30*24*time.Hour)
	badID := writeRetentionLog(t, logsDir, "job_abc_20260101_000000.log", 30*24*time.Hour)
	wrongExt := writeRetentionLog(t, logsDir, "job_1_20260101_000000.txt", 30*24*time.Hour)
	sub := filepath.Join(logsDir, "sub")
	if err := os.MkdirAll(sub, 0750); err != nil {
		t.Fatal(err)
	}
	inSub := writeRetentionLog(t, sub, "job_3_20260101_000000.log", 30*24*time.Hour)

	exec.RunLogRetention(7)

	for _, p := range []string{other, badName, badID, wrongExt, inSub} {
		if !retentionLogExists(t, p) {
			t.Fatalf("foreign file must be kept: %s", p)
		}
	}
}

func TestRunLogRetentionSkipsRunningExecutions(t *testing.T) {
	exec, db, logsDir := newRetentionExecutor(t)
	job := &models.Job{
		Name:       "retention-job",
		CronExpr:   "0 0 0 * * *",
		RunnerType: models.RunnerTypeShell,
		Command:    "echo",
		EnvVars:    "{}",
		Status:     models.JobStatusEnabled,
	}
	if err := db.CreateJob(job); err != nil {
		t.Fatalf("CreateJob: %v", err)
	}

	runningPath := writeRetentionLog(t, logsDir, "job_1_20260101_000000.log", 10*24*time.Hour)
	finishedPath := writeRetentionLog(t, logsDir, "job_2_20260101_000000.log", 10*24*time.Hour)

	run := &models.Execution{
		JobID:     job.ID,
		StartTime: time.Now().UTC().Add(-10 * 24 * time.Hour),
		Status:    models.ExecStatusRunning,
		LogPath:   runningPath,
		Trigger:   "manual",
	}
	if err := db.CreateExecution(run); err != nil {
		t.Fatalf("CreateExecution: %v", err)
	}

	exec.RunLogRetention(7)

	if !retentionLogExists(t, runningPath) {
		t.Fatal("log of a running execution must be kept")
	}
	if retentionLogExists(t, finishedPath) {
		t.Fatal("old log without a running execution must be removed")
	}
	got, err := db.GetExecution(run.ID)
	if err != nil || got == nil {
		t.Fatalf("execution row must stay: got=%+v err=%v", got, err)
	}
}

func TestRunLogRetentionZeroIsNoOp(t *testing.T) {
	exec, _, logsDir := newRetentionExecutor(t)
	old := writeRetentionLog(t, logsDir, "job_1_20260101_000000.log", 365*24*time.Hour)

	exec.RunLogRetention(0)
	exec.RunLogRetention(-5)

	if !retentionLogExists(t, old) {
		t.Fatal("disabled retention must keep everything")
	}
}

func TestRunLogRetentionMissingLogsDir(t *testing.T) {
	exec, _, logsDir := newRetentionExecutor(t)
	if err := os.RemoveAll(logsDir); err != nil {
		t.Fatal(err)
	}
	exec.RunLogRetention(7)
}
