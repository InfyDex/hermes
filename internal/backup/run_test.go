package backup_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/database"
	"github.com/hermes-scheduler/hermes/internal/models"
	"github.com/hermes-scheduler/hermes/internal/testutil"
)

// runSummaryLine is one restic --json summary line, the only message
// type carrying the statistics RunPlan records.
const runSummaryLine = `{"message_type":"summary","snapshot_id":"ab12cd34","files_new":3,"files_changed":1,"data_added":1024,"total_bytes_processed":204800}`

// runFixture is everything a RunPlan test needs: a service wired for
// runs, its database, the staging base, the log directory and the fake
// restic's directory.
type runFixture struct {
	svc     *backup.Service
	db      *database.DB
	dir     string
	staging string
	logs    string
	bin     string
	runner  *fakePreStepRunner
}

// newRunFixture builds a run-ready service around the fake restic at
// bin. The staging base, the log directory and restic's cache all live
// under dir, and none of them is created here.
func newRunFixture(t *testing.T, dir, bin string) *runFixture {
	t.Helper()
	f := &runFixture{
		dir:     dir,
		staging: filepath.Join(dir, "staging"),
		logs:    filepath.Join(dir, "logs"),
		bin:     bin,
		runner:  &fakePreStepRunner{},
	}
	f.db = testutil.TestDB(t)
	f.svc = backup.NewServiceWithRuns(f.db, newTestSealer(t, testKey),
		backup.Restic{Bin: bin, CacheDir: filepath.Join(dir, "cache")},
		f.staging, f.logs,
		backup.PreStepExecutor{StagingBase: f.staging, Runner: f.runner})
	return f
}

// writeRecordingRestic writes a fake restic that appends its argv and
// environment to dir/argv and dir/env, prints the contents of
// dir/stdout.txt on stdout and of dir/stderr.txt on stderr, and exits
// with exitCode. The two output files are written by the test, so the
// generated script never has to quote a JSON summary line.
func writeRecordingRestic(t *testing.T, dir string, exitCode int) string {
	t.Helper()
	for _, name := range []string{"stdout.txt", "stderr.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	script := "#!/bin/sh\n" +
		// The pre-run destination check is not recorded, unless asked for.
		"[ \"$1\" = cat ] && [ ! -f \"" + dir + "/record-cat\" ] && exit 0\n" +
		"printf '%s\\n' \"$@\" >> \"" + dir + "/argv\"\n" +
		"env >> \"" + dir + "/env\"\n" +
		"cat \"" + dir + "/stdout.txt\"\n" +
		"cat \"" + dir + "/stderr.txt\" >&2\n" +
		"exit " + strconv.Itoa(exitCode) + "\n"
	return writeScript(t, dir, "restic", script)
}

// writeBlockingRestic writes a fake restic that records its argv, marks
// dir/entered, waits for dir/release to appear (at most ten seconds)
// and then prints a summary line. It lets a test hold a run open and
// observe what a second call does.
func writeBlockingRestic(t *testing.T, dir string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "stdout.txt"), []byte(runSummaryLine+"\n"), 0o600); err != nil {
		t.Fatalf("write stdout: %v", err)
	}
	script := "#!/bin/sh\n" +
		"[ \"$1\" = cat ] && exit 0\n" +
		"printf '%s\\n' \"$@\" >> \"" + dir + "/argv\"\n" +
		": > \"" + dir + "/entered\"\n" +
		"i=0\n" +
		"while [ ! -f \"" + dir + "/release\" ] && [ $i -lt 200 ]; do sleep 0.05; i=$((i+1)); done\n" +
		"cat \"" + dir + "/stdout.txt\"\n" +
		"exit 0\n"
	return writeScript(t, dir, "restic", script)
}

func writeScript(t *testing.T, dir, name, script string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake restic: %v", err)
	}
	return path
}

// setResticOutput sets what the fake restic prints on stdout and stderr.
func setResticOutput(t *testing.T, dir, stdout, stderr string) {
	t.Helper()
	for name, content := range map[string]string{"stdout.txt": stdout, "stderr.txt": stderr} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
}

// seedRunPlan creates a destination and a backup plan for it. mutate
// adjusts the plan before it is stored, so a test can give it
// pre-steps, bandwidth limits or a bad exclude preset.
func seedRunPlan(t *testing.T, f *runFixture, mutate func(*models.BackupPlan)) *models.BackupPlan {
	t.Helper()
	dest, err := f.svc.Create(validLocalInput())
	if err != nil {
		t.Fatalf("create destination: %v", err)
	}
	p := &models.BackupPlan{
		Name:           "nightly",
		DestinationID:  dest.ID,
		Sources:        []string{"/srv/data"},
		ExcludePresets: []string{"logs"},
		CronExpr:       "0 30 2 * * *",
	}
	if mutate != nil {
		mutate(p)
	}
	if err := f.db.CreateBackupPlan(p); err != nil {
		t.Fatalf("create plan: %v", err)
	}
	return p
}

// waitForFile waits until path exists, reporting whether it appeared.
func waitForFile(t *testing.T, path string, timeout time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return false
}

// stagingEntries lists what is left in the staging base.
func stagingEntries(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatalf("read staging base: %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func TestRunPlanSuccess(t *testing.T) {
	dir := t.TempDir()
	f := newRunFixture(t, dir, writeRecordingRestic(t, dir, 0))
	setResticOutput(t, dir, runSummaryLine+"\n", "opening repo at /data/backups/repo\n")
	plan := seedRunPlan(t, f, func(p *models.BackupPlan) {
		p.BandwidthUpKbps = 512
		p.BandwidthDownKbps = 2048
	})

	run, err := f.svc.RunPlan(context.Background(), plan.ID)
	if err != nil {
		t.Fatalf("RunPlan: %v", err)
	}
	if run.Status != models.BackupRunStatusOK {
		t.Errorf("status = %q, want ok", run.Status)
	}
	if run.SnapshotID != "ab12cd34" {
		t.Errorf("snapshot = %q, want ab12cd34", run.SnapshotID)
	}
	if run.FilesNew != 3 || run.FilesChanged != 1 || run.BytesAdded != 1024 || run.BytesTotal != 204800 {
		t.Errorf("stats = new %d changed %d added %d total %d, want 3/1/1024/204800",
			run.FilesNew, run.FilesChanged, run.BytesAdded, run.BytesTotal)
	}
	if !run.FinishedAt.Valid {
		t.Error("finished_at not set")
	}
	if run.DurationS < 0 {
		t.Errorf("duration = %v, want >= 0", run.DurationS)
	}
	if run.Error != "" {
		t.Errorf("error = %q, want empty", run.Error)
	}
	if run.PlanID != plan.ID {
		t.Errorf("plan_id = %d, want %d", run.PlanID, plan.ID)
	}

	stored, err := f.db.GetBackupRun(run.ID)
	if err != nil {
		t.Fatalf("GetBackupRun: %v", err)
	}
	if stored == nil || stored.Status != models.BackupRunStatusOK || stored.BytesAdded != 1024 {
		t.Errorf("stored run = %+v, want the finished run", stored)
	}
	runs, err := f.db.ListBackupRuns(plan.ID, 0)
	if err != nil {
		t.Fatalf("ListBackupRuns: %v", err)
	}
	if len(runs) != 1 {
		t.Errorf("runs = %d, want 1", len(runs))
	}

	if filepath.Dir(run.LogPath) != f.logs {
		t.Errorf("log path %q is not under %q", run.LogPath, f.logs)
	}
	wantName := fmt.Sprintf("backup-%d-%d.log", plan.ID, run.ID)
	if base := filepath.Base(run.LogPath); base != wantName {
		t.Errorf("log name = %q, want %q", base, wantName)
	}
	logText := readFileOrFatal(t, run.LogPath)
	for _, want := range []string{"run ok", "snapshot ab12cd34", "restic backup", "--json",
		"--limit-upload 512", "--limit-download 2048", "/srv/data", "*.log", "opening repo"} {
		if !strings.Contains(logText, want) {
			t.Errorf("log is missing %q:\n%s", want, logText)
		}
	}
	assertNoSecrets(t, "run log", logText)

	argv := readFileOrFatal(t, filepath.Join(dir, "argv"))
	for _, want := range []string{"backup", "--json", "--exclude", "*/logs/*", "/srv/data"} {
		if !strings.Contains(argv, want) {
			t.Errorf("restic argv is missing %q:\n%s", want, argv)
		}
	}
	env := readFileOrFatal(t, filepath.Join(dir, "env"))
	if !strings.Contains(env, "RESTIC_CACHE_DIR="+filepath.Join(dir, "cache")) {
		t.Errorf("restic cache dir not exported:\n%s", env)
	}
	if left := stagingEntries(t, f.staging); len(left) != 0 {
		t.Errorf("staging base still holds %q, want it empty", left)
	}
}

func TestRunPlanResticCacheDirWins(t *testing.T) {
	dir := t.TempDir()
	f := newRunFixture(t, dir, writeRecordingRestic(t, dir, 0))
	setResticOutput(t, dir, runSummaryLine, "")
	t.Setenv("RESTIC_CACHE_DIR", "/parent/cache")
	t.Setenv("XDG_CACHE_HOME", "/parent/xdg")
	plan := seedRunPlan(t, f, nil)

	if _, err := f.svc.RunPlan(context.Background(), plan.ID); err != nil {
		t.Fatalf("RunPlan: %v", err)
	}
	env := readFileOrFatal(t, filepath.Join(dir, "env"))
	if got := strings.Count(env, "RESTIC_CACHE_DIR="); got != 1 {
		t.Errorf("RESTIC_CACHE_DIR exported %d times, want exactly 1:\n%s", got, env)
	}
	if !strings.Contains(env, "RESTIC_CACHE_DIR="+filepath.Join(dir, "cache")+"\n") {
		t.Errorf("configured cache dir not used:\n%s", env)
	}
}

func TestRunPlanPreStepDumpsAreBackedUpAndRemoved(t *testing.T) {
	dir := t.TempDir()
	f := newRunFixture(t, dir, writeRecordingRestic(t, dir, 0))
	setResticOutput(t, dir, runSummaryLine, "")
	f.runner.fn = func(_ context.Context, _ []string, outFile string) error {
		return os.WriteFile(outFile, []byte("dump\n"), 0o600)
	}
	plan := seedRunPlan(t, f, func(p *models.BackupPlan) {
		p.PreSteps = []models.BackupPreStep{
			{Type: models.PreStepTypePGDumpAll, Container: "pg", OutputFile: "pg.sql"},
		}
	})

	run, err := f.svc.RunPlan(context.Background(), plan.ID)
	if err != nil {
		t.Fatalf("RunPlan: %v", err)
	}
	if run.Status != models.BackupRunStatusOK {
		t.Fatalf("status = %q (error %q), want ok", run.Status, run.Error)
	}
	if len(f.runner.calls) != 1 {
		t.Fatalf("pre-step calls = %d, want 1", len(f.runner.calls))
	}
	argv := readFileOrFatal(t, filepath.Join(dir, "argv"))
	staging := f.runner.outFiles[0]
	if !strings.HasPrefix(filepath.Dir(staging), f.staging) {
		t.Errorf("dump %q is not inside the staging base %q", staging, f.staging)
	}
	if !strings.Contains(argv, filepath.Dir(staging)) {
		t.Errorf("restic did not back up the staging directory %q:\n%s", filepath.Dir(staging), argv)
	}
	if !strings.Contains(argv, "--host\nhermes\n") && !strings.Contains(argv, "--host hermes") {
		t.Errorf("restic backup has no stable --host:\n%s", argv)
	}
	if left := stagingEntries(t, f.staging); len(left) != 0 {
		t.Errorf("staging base still holds %q, want it empty", left)
	}
}

func TestRunPlanPreStepFailure(t *testing.T) {
	dir := t.TempDir()
	f := newRunFixture(t, dir, writeRecordingRestic(t, dir, 0))
	f.runner.fn = func(context.Context, []string, string) error {
		return errors.New("backup: pre-step 0 (pg_dumpall): exit status 1")
	}
	plan := seedRunPlan(t, f, func(p *models.BackupPlan) {
		p.PreSteps = []models.BackupPreStep{
			{Type: models.PreStepTypePGDumpAll, Container: "pg", OutputFile: "pg.sql"},
		}
	})

	run, err := f.svc.RunPlan(context.Background(), plan.ID)
	if err == nil {
		t.Fatal("expected the pre-step failure to be reported")
	}
	if run == nil {
		t.Fatal("a failed run must still return its record")
	}
	if run.Status != models.BackupRunStatusFailed {
		t.Errorf("status = %q, want failed", run.Status)
	}
	if !strings.Contains(run.Error, "pre-step") {
		t.Errorf("error = %q, want it to mention the pre-step", run.Error)
	}
	if _, err := os.Stat(filepath.Join(dir, "argv")); !os.IsNotExist(err) {
		t.Error("restic ran even though the pre-step failed")
	}
	if left := stagingEntries(t, f.staging); len(left) != 0 {
		t.Errorf("staging base still holds %q, want it empty", left)
	}
	logText := readFileOrFatal(t, run.LogPath)
	if !strings.Contains(logText, "run failed") {
		t.Errorf("log does not record the failure:\n%s", logText)
	}
}

func TestRunPlanResticFailureScrubsSecrets(t *testing.T) {
	dir := t.TempDir()
	f := newRunFixture(t, dir, writeRecordingRestic(t, dir, 1))
	setResticOutput(t, dir, "", "fatal: unable to open config: rejected password "+testPassword+"\n")
	plan := seedRunPlan(t, f, nil)

	run, err := f.svc.RunPlan(context.Background(), plan.ID)
	if err == nil {
		t.Fatal("expected the restic failure to be reported")
	}
	if run.Status != models.BackupRunStatusFailed {
		t.Errorf("status = %q, want failed", run.Status)
	}
	if !strings.Contains(run.Error, "[redacted]") {
		t.Errorf("error = %q, want the secret redacted", run.Error)
	}
	assertNoSecrets(t, "run error", run.Error)
	logText := readFileOrFatal(t, run.LogPath)
	assertNoSecrets(t, "run log", logText)
	if !strings.Contains(logText, "[redacted]") {
		t.Errorf("log does not carry the redacted failure:\n%s", logText)
	}

	// The guard is released, so the plan can run again. Both runs land
	// in the same second; each names its log after its own row id, so
	// the two runs still get separate logs.
	second, err := f.svc.RunPlan(context.Background(), plan.ID)
	if err == nil {
		t.Fatal("expected the second run to fail too")
	}
	if second.Status != models.BackupRunStatusFailed {
		t.Errorf("second status = %q, want failed (not a blocked run)", second.Status)
	}
	if second.LogPath == run.LogPath {
		t.Errorf("two runs in the same second share the log %q", second.LogPath)
	}
	runs, err := f.db.ListBackupRuns(plan.ID, 0)
	if err != nil {
		t.Fatalf("ListBackupRuns: %v", err)
	}
	if len(runs) != 2 {
		t.Errorf("runs = %d, want 2", len(runs))
	}
}

// TestRunPlanLogNameMatchesRunRow checks that a run's log is named
// after the run row it belongs to, backup-<planID>-<runID>.log, that
// the row stores that same path, and that two runs of one plan never
// share a log — not even when both happen inside the same second.
func TestRunPlanLogNameMatchesRunRow(t *testing.T) {
	dir := t.TempDir()
	f := newRunFixture(t, dir, writeRecordingRestic(t, dir, 0))
	setResticOutput(t, dir, runSummaryLine+"\n", "")
	plan := seedRunPlan(t, f, nil)

	paths := make([]string, 0, 2)
	for i := 0; i < 2; i++ {
		run, err := f.svc.RunPlan(context.Background(), plan.ID)
		if err != nil {
			t.Fatalf("RunPlan %d: %v", i, err)
		}
		want := fmt.Sprintf("backup-%d-%d.log", plan.ID, run.ID)
		if base := filepath.Base(run.LogPath); base != want {
			t.Errorf("run %d log name = %q, want %q", run.ID, base, want)
		}
		if filepath.Dir(run.LogPath) != f.logs {
			t.Errorf("run %d log %q is not under %q", run.ID, run.LogPath, f.logs)
		}
		info, err := os.Stat(run.LogPath)
		if err != nil {
			t.Fatalf("stat run %d log: %v", run.ID, err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Errorf("run %d log perms = %o, want 600", run.ID, perm)
		}
		stored, err := f.db.GetBackupRun(run.ID)
		if err != nil {
			t.Fatalf("GetBackupRun: %v", err)
		}
		if stored == nil {
			t.Fatalf("run %d has no row", run.ID)
		}
		if stored.LogPath != run.LogPath {
			t.Errorf("run %d row log_path = %q, want %q", run.ID, stored.LogPath, run.LogPath)
		}
		paths = append(paths, run.LogPath)
	}
	if paths[0] == paths[1] {
		t.Errorf("two runs share the log %q", paths[0])
	}
}

func TestRunPlanWithoutSummary(t *testing.T) {
	dir := t.TempDir()
	f := newRunFixture(t, dir, writeRecordingRestic(t, dir, 0))
	setResticOutput(t, dir, "opening repo\n", "")
	plan := seedRunPlan(t, f, nil)

	run, err := f.svc.RunPlan(context.Background(), plan.ID)
	if err != nil {
		t.Fatalf("RunPlan: %v", err)
	}
	if run.Status != models.BackupRunStatusOK {
		t.Fatalf("status = %q (error %q), want ok", run.Status, run.Error)
	}
	if run.SnapshotID != "" || run.BytesTotal != 0 {
		t.Errorf("stats = %+v, want none", run)
	}
	logText := readFileOrFatal(t, run.LogPath)
	if !strings.Contains(logText, "no summary") {
		t.Errorf("log does not warn about the missing summary:\n%s", logText)
	}
}

func TestRunPlanUnknownExcludePreset(t *testing.T) {
	dir := t.TempDir()
	f := newRunFixture(t, dir, writeRecordingRestic(t, dir, 0))
	plan := seedRunPlan(t, f, func(p *models.BackupPlan) {
		p.ExcludePresets = []string{"no-such-preset"}
	})

	run, err := f.svc.RunPlan(context.Background(), plan.ID)
	if err == nil {
		t.Fatal("expected the unknown preset to fail the run")
	}
	if run.Status != models.BackupRunStatusFailed {
		t.Errorf("status = %q, want failed", run.Status)
	}
	if !errors.Is(err, backup.ErrUnknownPreset) {
		t.Errorf("error = %v, want it to wrap ErrUnknownPreset", err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "argv")); !os.IsNotExist(statErr) {
		t.Error("restic ran even though the excludes could not be resolved")
	}
}

func TestRunPlanCancelledContext(t *testing.T) {
	dir := t.TempDir()
	f := newRunFixture(t, dir, writeRecordingRestic(t, dir, 0))
	plan := seedRunPlan(t, f, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	run, err := f.svc.RunPlan(ctx, plan.ID)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
	if run == nil || run.Status != models.BackupRunStatusFailed {
		t.Errorf("run = %+v, want a failed record", run)
	}
}

func TestRunPlanPreflightErrors(t *testing.T) {
	dir := t.TempDir()
	bin := writeRecordingRestic(t, dir, 0)
	db := testutil.TestDB(t)
	sealer := newTestSealer(t, testKey)

	t.Run("service without run directories", func(t *testing.T) {
		svc := backup.NewService(db, sealer, backup.Restic{Bin: bin})
		run, err := svc.RunPlan(context.Background(), 1)
		if !errors.Is(err, backup.ErrRunNotConfigured) {
			t.Errorf("error = %v, want ErrRunNotConfigured", err)
		}
		if run != nil {
			t.Error("a refused run must not return a record")
		}
	})

	t.Run("missing log directory", func(t *testing.T) {
		svc := backup.NewServiceWithRuns(db, sealer, backup.Restic{Bin: bin},
			filepath.Join(dir, "staging"), "", backup.PreStepExecutor{})
		if _, err := svc.RunPlan(context.Background(), 1); !errors.Is(err, backup.ErrRunNotConfigured) {
			t.Errorf("error = %v, want ErrRunNotConfigured", err)
		}
	})

	t.Run("backups disabled", func(t *testing.T) {
		svc := backup.NewServiceWithRuns(db, nil, backup.Restic{Bin: bin},
			filepath.Join(dir, "staging"), filepath.Join(dir, "logs"), backup.PreStepExecutor{})
		if _, err := svc.RunPlan(context.Background(), 1); !errors.Is(err, backup.ErrBackupsDisabled) {
			t.Errorf("error = %v, want ErrBackupsDisabled", err)
		}
	})

	t.Run("unknown plan", func(t *testing.T) {
		f := newRunFixture(t, dir, bin)
		if _, err := f.svc.RunPlan(context.Background(), 9999); !errors.Is(err, backup.ErrPlanNotFound) {
			t.Errorf("error = %v, want ErrPlanNotFound", err)
		}
	})
}

func TestRunPlanConcurrencyGuard(t *testing.T) {
	dir := t.TempDir()
	f := newRunFixture(t, dir, writeBlockingRestic(t, dir))
	plan := seedRunPlan(t, f, nil)

	type outcome struct {
		run *models.BackupRun
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		run, err := f.svc.RunPlan(context.Background(), plan.ID)
		done <- outcome{run, err}
	}()

	if !waitForFile(t, filepath.Join(dir, "entered"), 10*time.Second) {
		t.Fatal("the first run never reached restic")
	}
	second, err := f.svc.RunPlan(context.Background(), plan.ID)
	if !errors.Is(err, backup.ErrRunAlreadyRunning) {
		t.Errorf("second run error = %v, want ErrRunAlreadyRunning", err)
	}
	if second != nil {
		t.Errorf("second run returned %+v, want no record", second)
	}
	if n, countErr := f.db.CountRunningBackupRuns(plan.ID); countErr != nil {
		t.Fatalf("CountRunningBackupRuns: %v", countErr)
	} else if n != 1 {
		t.Errorf("running rows = %d, want 1: a blocked attempt must not add one", n)
	}

	if err := os.WriteFile(filepath.Join(dir, "release"), nil, 0o600); err != nil {
		t.Fatalf("release the run: %v", err)
	}
	got := <-done
	if got.err != nil {
		t.Fatalf("first run: %v", got.err)
	}
	if got.run.Status != models.BackupRunStatusOK {
		t.Errorf("first status = %q, want ok", got.run.Status)
	}
	runs, err := f.db.ListBackupRuns(plan.ID, 0)
	if err != nil {
		t.Fatalf("ListBackupRuns: %v", err)
	}
	if len(runs) != 1 {
		t.Errorf("runs = %d, want 1", len(runs))
	}
}

func TestSweepStaleStaging(t *testing.T) {
	base := t.TempDir()
	for _, name := range []string{"plan-1-100", "plan-2-200", "plan-3-300"} {
		dir := filepath.Join(base, name)
		if err := os.MkdirAll(filepath.Join(dir, "nested"), 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
		if err := os.WriteFile(filepath.Join(dir, "pg.sql"), []byte("dump"), 0o600); err != nil {
			t.Fatalf("write dump: %v", err)
		}
	}
	// Anything that is not a plan-* directory, or not a directory at
	// all, must survive the sweep.
	keep := filepath.Join(base, "keep-me")
	if err := os.MkdirAll(keep, 0o700); err != nil {
		t.Fatalf("mkdir keep: %v", err)
	}
	if err := os.WriteFile(filepath.Join(base, "plan-4-not-a-dir"), []byte("x"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}

	removed, err := backup.SweepStaleStaging(base)
	if err != nil {
		t.Fatalf("SweepStaleStaging: %v", err)
	}
	if removed != 3 {
		t.Errorf("removed = %d, want 3", removed)
	}
	left := stagingEntries(t, base)
	if len(left) != 2 {
		t.Errorf("staging base holds %q, want keep-me and the non-directory entry", left)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Errorf("keep-me was removed: %v", err)
	}

	t.Run("missing base is not an error", func(t *testing.T) {
		removed, err := backup.SweepStaleStaging(filepath.Join(base, "nowhere"))
		if err != nil {
			t.Fatalf("SweepStaleStaging: %v", err)
		}
		if removed != 0 {
			t.Errorf("removed = %d, want 0", removed)
		}
	})

	t.Run("empty base", func(t *testing.T) {
		empty := t.TempDir()
		removed, err := backup.SweepStaleStaging(empty)
		if err != nil || removed != 0 {
			t.Fatalf("SweepStaleStaging = %d, %v; want 0, nil", removed, err)
		}
	})
}
