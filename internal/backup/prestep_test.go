package backup_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/models"
)

func TestBuildPreStepCommand(t *testing.T) {
	cases := []struct {
		name    string
		step    models.BackupPreStep
		want    []string
		wantErr string
	}{
		{
			name: "pg_dumpall in container",
			step: models.BackupPreStep{Type: models.PreStepTypePGDumpAll, Container: "pg", OutputFile: "pg.sql"},
			want: []string{"docker", "exec", "pg", "pg_dumpall"},
		},
		{
			name: "pg_dumpall with user",
			step: models.BackupPreStep{Type: models.PreStepTypePGDumpAll, Container: "pg", User: "postgres", OutputFile: "pg.sql"},
			want: []string{"docker", "exec", "-u", "postgres", "pg", "pg_dumpall"},
		},
		{
			name: "mysql dumps all databases",
			step: models.BackupPreStep{Type: models.PreStepTypeMySQL, Container: "mysql", OutputFile: "mysql.sql"},
			want: []string{"docker", "exec", "mysql", "mysqldump", "--all-databases"},
		},
		{
			name: "mongodump writes archive",
			step: models.BackupPreStep{Type: models.PreStepTypeMongoDump, Container: "mongo", User: "mongod", OutputFile: "mongo.archive"},
			want: []string{"docker", "exec", "-u", "mongod", "mongo", "mongodump", "--archive"},
		},
		{
			name: "custom command in container",
			step: models.BackupPreStep{Type: models.PreStepTypeCustom, Container: "app", Command: "echo dump", OutputFile: "app.out"},
			want: []string{"docker", "exec", "app", "sh", "-c", "echo dump"},
		},
		{
			name: "custom command with container user",
			step: models.BackupPreStep{Type: models.PreStepTypeCustom, Container: "app", User: "root", Command: "echo dump", OutputFile: "app.out"},
			want: []string{"docker", "exec", "-u", "root", "app", "sh", "-c", "echo dump"},
		},
		{
			name: "custom command on host",
			step: models.BackupPreStep{Type: models.PreStepTypeCustom, Command: "echo host", OutputFile: "host.out"},
			want: []string{"sh", "-c", "echo host"},
		},
		{
			name: "docker-style container name accepted",
			step: models.BackupPreStep{Type: models.PreStepTypePGDumpAll, Container: "my_pg-1.2", OutputFile: "pg.sql"},
			want: []string{"docker", "exec", "my_pg-1.2", "pg_dumpall"},
		},
		{
			name:    "container option injection rejected",
			step:    models.BackupPreStep{Type: models.PreStepTypePGDumpAll, Container: "--privileged", OutputFile: "x.sql"},
			wantErr: "not a valid container name",
		},
		{
			name:    "container with space rejected",
			step:    models.BackupPreStep{Type: models.PreStepTypeCustom, Container: "my db", Command: "x", OutputFile: "x.out"},
			wantErr: "not a valid container name",
		},
		{
			name:    "container with separator rejected",
			step:    models.BackupPreStep{Type: models.PreStepTypeCustom, Container: "db;rm", Command: "x", OutputFile: "x.out"},
			wantErr: "not a valid container name",
		},
		{
			name:    "user option injection rejected",
			step:    models.BackupPreStep{Type: models.PreStepTypePGDumpAll, Container: "pg", User: "--privileged", OutputFile: "x.sql"},
			wantErr: "must not start",
		},
		{
			name:    "unknown type rejected",
			step:    models.BackupPreStep{Type: "sqlite", Container: "db", OutputFile: "x.sql"},
			wantErr: "unknown type",
		},
		{
			name:    "dump type without container rejected",
			step:    models.BackupPreStep{Type: models.PreStepTypePGDumpAll, OutputFile: "x.sql"},
			wantErr: "requires a container",
		},
		{
			name:    "custom without command rejected",
			step:    models.BackupPreStep{Type: models.PreStepTypeCustom, OutputFile: "x.out"},
			wantErr: "requires a command",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := backup.BuildPreStepCommand(tc.step)
			if tc.wantErr != "" {
				if err == nil {
					t.Fatalf("BuildPreStepCommand() = %v, want error containing %q", got, tc.wantErr)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("BuildPreStepCommand() = %q, want it to contain %q", err.Error(), tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("BuildPreStepCommand() = %v, want nil", err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("argv = %q, want %q", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("argv = %q, want %q", got, tc.want)
				}
			}
		})
	}
}

func TestStagingDirFor(t *testing.T) {
	got := backup.StagingDirFor("/data/backup-staging", 42)
	if want := filepath.Join("/data/backup-staging", "plan-42"); got != want {
		t.Fatalf("StagingDirFor() = %q, want %q", got, want)
	}
	if got == backup.StagingDirFor("/data/backup-staging", 43) {
		t.Fatal("expected distinct staging dirs for distinct plan ids")
	}
}

func TestPreStepExecutorEmptiesStaleStagingDir(t *testing.T) {
	base := filepath.Join(t.TempDir(), "staging")
	dir := backup.StagingDirFor(base, 7)
	stale := filepath.Join(dir, "stale.sql")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stale, []byte("old dump"), 0o600); err != nil {
		t.Fatal(err)
	}
	exec := backup.PreStepExecutor{StagingBase: base, Runner: &fakePreStepRunner{}}
	got, err := exec.Run(context.Background(), 7, []models.BackupPreStep{
		{Type: models.PreStepTypeCustom, Command: "echo host", OutputFile: "host.out"},
	})
	if err != nil || got != dir {
		t.Fatalf("Run() = %q, %v, want %q", got, err, dir)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("stale dump still present: %v", err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o700 {
		t.Errorf("staging dir mode = %o, want 700", mode)
	}
}

func TestCleanup(t *testing.T) {
	base := t.TempDir()
	staging := filepath.Join(base, "plan-1-2")
	if err := os.MkdirAll(filepath.Join(staging, "nested"), 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(staging, "nested", "dump.sql"), []byte("data"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := backup.Cleanup(staging); err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if _, err := os.Stat(staging); !os.IsNotExist(err) {
		t.Fatalf("staging dir still present after Cleanup: %v", err)
	}

	if err := backup.Cleanup(""); err != nil {
		t.Fatalf("Cleanup(\"\") = %v, want nil", err)
	}
	if err := backup.Cleanup(filepath.Join(base, "missing")); err != nil {
		t.Fatalf("Cleanup(missing) = %v, want nil", err)
	}
}

func TestSourcesWithStaging(t *testing.T) {
	sources := []string{"/srv/data", "/etc"}

	got := backup.SourcesWithStaging(sources, "/stage/plan-1-2")
	want := []string{"/srv/data", "/etc", "/stage/plan-1-2"}
	if len(got) != len(want) {
		t.Fatalf("sources = %q, want %q", got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("sources = %q, want %q", got, want)
		}
	}
	if len(sources) != 2 {
		t.Fatalf("caller slice mutated: %q", sources)
	}

	// Already present: returned unchanged.
	withStaging := []string{"/srv/data", "/stage/plan-1-2"}
	got = backup.SourcesWithStaging(withStaging, "/stage/plan-1-2")
	if len(got) != 2 {
		t.Fatalf("sources = %q, want no duplicate staging entry", got)
	}

	// Empty staging dir: sources unchanged.
	got = backup.SourcesWithStaging(sources, "")
	if len(got) != 2 || got[0] != "/srv/data" {
		t.Fatalf("sources = %q, want unchanged", got)
	}
}

// fakePreStepRunner records the commands it is asked to run and, when
// fn is set, defers to it.
type fakePreStepRunner struct {
	calls    [][]string
	outFiles []string
	ctxs     []context.Context
	fn       func(ctx context.Context, argv []string, outFile string) error
}

func (f *fakePreStepRunner) Run(ctx context.Context, argv []string, outFile string) error {
	f.calls = append(f.calls, argv)
	f.outFiles = append(f.outFiles, outFile)
	f.ctxs = append(f.ctxs, ctx)
	if f.fn != nil {
		return f.fn(ctx, argv, outFile)
	}
	return nil
}

func TestPreStepExecutorRun(t *testing.T) {
	base := t.TempDir()
	steps := []models.BackupPreStep{
		{Type: models.PreStepTypePGDumpAll, Container: "pg", OutputFile: "pg.sql"},
		{Type: models.PreStepTypeCustom, Command: "echo host", OutputFile: "host.out"},
	}

	t.Run("no steps creates nothing", func(t *testing.T) {
		fake := &fakePreStepRunner{}
		exec := backup.PreStepExecutor{StagingBase: base, Runner: fake}
		dir, err := exec.Run(context.Background(), 1, nil)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if dir != "" {
			t.Fatalf("Run() = %q, want empty", dir)
		}
		if len(fake.calls) != 0 {
			t.Fatalf("runner called %d times, want 0", len(fake.calls))
		}
		entries, err := os.ReadDir(base)
		if err != nil {
			t.Fatalf("ReadDir: %v", err)
		}
		if len(entries) != 0 {
			t.Fatalf("staging base not empty: %v", entries)
		}
	})

	t.Run("empty staging base rejected", func(t *testing.T) {
		exec := backup.PreStepExecutor{Runner: &fakePreStepRunner{}}
		if _, err := exec.Run(context.Background(), 1, steps); err == nil {
			t.Fatal("expected error for empty staging base")
		}
	})

	t.Run("success runs steps in order into staging dir", func(t *testing.T) {
		fake := &fakePreStepRunner{
			fn: func(_ context.Context, _ []string, outFile string) error {
				return os.WriteFile(outFile, []byte("dump"), 0o600)
			},
		}
		exec := backup.PreStepExecutor{StagingBase: base, Runner: fake}
		dir, err := exec.Run(context.Background(), 7, steps)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if dir == "" || filepath.Dir(dir) != base {
			t.Fatalf("Run() = %q, want a dir under %q", dir, base)
		}
		if filepath.Base(dir) != "plan-7" {
			t.Fatalf("staging dir %q is not plan-<id>", dir)
		}
		if len(fake.calls) != 2 {
			t.Fatalf("runner called %d times, want 2", len(fake.calls))
		}
		want := [][]string{
			{"docker", "exec", "pg", "pg_dumpall"},
			{"sh", "-c", "echo host"},
		}
		for i := range want {
			if len(fake.calls[i]) != len(want[i]) {
				t.Fatalf("call %d = %q, want %q", i, fake.calls[i], want[i])
			}
			for j := range want[i] {
				if fake.calls[i][j] != want[i][j] {
					t.Fatalf("call %d = %q, want %q", i, fake.calls[i], want[i])
				}
			}
		}
		for i, step := range steps {
			outFile := filepath.Join(dir, step.OutputFile)
			if fake.outFiles[i] != outFile {
				t.Fatalf("outFile %d = %q, want %q", i, fake.outFiles[i], outFile)
			}
			data, err := os.ReadFile(outFile)
			if err != nil {
				t.Fatalf("read %s: %v", outFile, err)
			}
			if string(data) != "dump" {
				t.Fatalf("%s = %q, want %q", outFile, data, "dump")
			}
		}
		// Success leaves cleanup to the caller.
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("staging dir removed on success: %v", err)
		}
		if err := backup.Cleanup(dir); err != nil {
			t.Fatalf("Cleanup: %v", err)
		}
	})

	t.Run("failure removes staging dir", func(t *testing.T) {
		fake := &fakePreStepRunner{
			fn: func(_ context.Context, argv []string, _ string) error {
				if argv[0] == "sh" {
					return errors.New("boom")
				}
				return nil
			},
		}
		exec := backup.PreStepExecutor{StagingBase: base, Runner: fake}
		dir, err := exec.Run(context.Background(), 7, steps)
		if err == nil {
			t.Fatal("expected error from failing step")
		}
		if !strings.Contains(err.Error(), "boom") {
			t.Fatalf("error = %q, want it to carry the step failure", err.Error())
		}
		if !strings.Contains(err.Error(), "pre-step 1") {
			t.Fatalf("error = %q, want it to name the failing step index", err.Error())
		}
		if dir != "" {
			t.Fatalf("Run() = %q, want empty on failure", dir)
		}
		entries, err := os.ReadDir(base)
		if err != nil {
			t.Fatalf("ReadDir: %v", err)
		}
		if len(entries) != 0 {
			t.Fatalf("staging dir not cleaned up after failure: %v", entries)
		}
	})

	t.Run("invalid step removes staging dir", func(t *testing.T) {
		fake := &fakePreStepRunner{}
		exec := backup.PreStepExecutor{StagingBase: base, Runner: fake}
		bad := []models.BackupPreStep{{Type: "sqlite", Container: "db", OutputFile: "x.sql"}}
		if _, err := exec.Run(context.Background(), 7, bad); err == nil {
			t.Fatal("expected error for invalid step")
		}
		if len(fake.calls) != 0 {
			t.Fatalf("runner called %d times, want 0", len(fake.calls))
		}
		entries, err := os.ReadDir(base)
		if err != nil {
			t.Fatalf("ReadDir: %v", err)
		}
		if len(entries) != 0 {
			t.Fatalf("staging dir not cleaned up after invalid step: %v", entries)
		}
	})

	t.Run("unsafe output file rejected by executor", func(t *testing.T) {
		// Defense in depth: the step type and command are valid, but the
		// output file would escape the staging directory. The executor
		// must re-check it instead of trusting stored rows.
		fake := &fakePreStepRunner{}
		exec := backup.PreStepExecutor{StagingBase: base, Runner: fake}
		bad := []models.BackupPreStep{{Type: models.PreStepTypeCustom, Command: "x", OutputFile: "../escape.out"}}
		if _, err := exec.Run(context.Background(), 7, bad); err == nil {
			t.Fatal("expected error for unsafe output file")
		}
		if len(fake.calls) != 0 {
			t.Fatalf("runner called %d times, want 0", len(fake.calls))
		}
		entries, err := os.ReadDir(base)
		if err != nil {
			t.Fatalf("ReadDir: %v", err)
		}
		if len(entries) != 0 {
			t.Fatalf("staging dir not cleaned up after unsafe output file: %v", entries)
		}
	})
}

func TestPreStepExecutorTimeout(t *testing.T) {
	base := t.TempDir()
	steps := []models.BackupPreStep{
		{Type: models.PreStepTypePGDumpAll, Container: "pg", OutputFile: "pg.sql"},
	}

	t.Run("per-step timeout applied when caller has no deadline", func(t *testing.T) {
		fake := &fakePreStepRunner{
			fn: func(ctx context.Context, _ []string, _ string) error {
				deadline, ok := ctx.Deadline()
				if !ok {
					return errors.New("step context has no deadline")
				}
				if until := time.Until(deadline); until <= 0 || until > 5*time.Second {
					return fmt.Errorf("unexpected deadline in %v", until)
				}
				<-ctx.Done()
				return ctx.Err()
			},
		}
		exec := backup.PreStepExecutor{StagingBase: base, Timeout: 100 * time.Millisecond, Runner: fake}
		_, err := exec.Run(context.Background(), 1, steps)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v, want DeadlineExceeded", err)
		}
	})

	t.Run("no deadline when unset", func(t *testing.T) {
		fake := &fakePreStepRunner{
			fn: func(ctx context.Context, _ []string, _ string) error {
				if deadline, ok := ctx.Deadline(); ok {
					return fmt.Errorf("unexpected deadline %v", deadline)
				}
				return nil
			},
		}
		exec := backup.PreStepExecutor{StagingBase: base, Runner: fake}
		if _, err := exec.Run(context.Background(), 1, steps); err != nil {
			t.Fatalf("Run: %v", err)
		}
	})

	t.Run("caller deadline wins over executor timeout", func(t *testing.T) {
		fake := &fakePreStepRunner{
			fn: func(ctx context.Context, _ []string, _ string) error {
				deadline, ok := ctx.Deadline()
				if !ok {
					return errors.New("step context has no deadline")
				}
				if time.Until(deadline) > time.Second {
					return fmt.Errorf("executor timeout overrode caller deadline: %v", time.Until(deadline))
				}
				<-ctx.Done()
				return ctx.Err()
			},
		}
		parent, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		exec := backup.PreStepExecutor{StagingBase: base, Timeout: time.Hour, Runner: fake}
		_, err := exec.Run(parent, 1, steps)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v, want DeadlineExceeded", err)
		}
	})
}

func TestDockerPreStepRunner(t *testing.T) {
	dir := t.TempDir()

	t.Run("empty argv rejected", func(t *testing.T) {
		err := backup.DockerPreStepRunner{}.Run(context.Background(), nil, filepath.Join(dir, "out"))
		if err == nil {
			t.Fatal("expected error for empty argv")
		}
	})

	t.Run("stdout captured into output file", func(t *testing.T) {
		outFile := filepath.Join(dir, "dump.sql")
		err := backup.DockerPreStepRunner{}.Run(context.Background(),
			[]string{"sh", "-c", "echo hello"}, outFile)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		data, err := os.ReadFile(outFile)
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		if strings.TrimSpace(string(data)) != "hello" {
			t.Fatalf("output = %q, want %q", data, "hello")
		}
		info, err := os.Stat(outFile)
		if err != nil {
			t.Fatalf("Stat: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("output file mode = %o, want 600", perm)
		}
	})

	t.Run("failure carries stderr tail", func(t *testing.T) {
		outFile := filepath.Join(dir, "fail.out")
		err := backup.DockerPreStepRunner{}.Run(context.Background(),
			[]string{"sh", "-c", "echo boom >&2; exit 3"}, outFile)
		if err == nil {
			t.Fatal("expected error for failing command")
		}
		if !strings.Contains(err.Error(), "boom") {
			t.Fatalf("error = %q, want it to carry the stderr tail", err.Error())
		}
	})

	t.Run("missing binary fails", func(t *testing.T) {
		outFile := filepath.Join(dir, "missing.out")
		err := backup.DockerPreStepRunner{}.Run(context.Background(),
			[]string{"/nonexistent-hermes-binary"}, outFile)
		if err == nil {
			t.Fatal("expected error for missing binary")
		}
	})

	t.Run("context deadline kills the command", func(t *testing.T) {
		outFile := filepath.Join(dir, "slow.out")
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		err := backup.DockerPreStepRunner{}.Run(ctx,
			[]string{"sh", "-c", "sleep 5"}, outFile)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v, want DeadlineExceeded", err)
		}
	})

	t.Run("deadline kills orphaned grandchildren", func(t *testing.T) {
		// The background `sleep 8 &` inherits the stderr pipe; killing
		// only the direct child (sh) would leave Run blocked until the
		// orphan exits at ~8s. The process-group kill must return at the
		// 1s deadline instead.
		outFile := filepath.Join(dir, "orphan.out")
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		start := time.Now()
		err := backup.DockerPreStepRunner{}.Run(ctx,
			[]string{"sh", "-c", "sleep 8 & sleep 8"}, outFile)
		elapsed := time.Since(start)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v, want DeadlineExceeded", err)
		}
		if elapsed > 5*time.Second {
			t.Fatalf("Run returned after %v; an orphaned child kept the pipes open", elapsed)
		}
	})
}

func TestDockerPreStepRunnerEnvAllowlist(t *testing.T) {
	t.Setenv("HERMES_SESSION_SECRET", "top-secret-value")
	t.Setenv("DOCKER_HOST", "unix:///tmp/hermes-fake.sock")

	dir := t.TempDir()
	outFile := filepath.Join(dir, "env.out")
	err := backup.DockerPreStepRunner{}.Run(context.Background(),
		[]string{"sh", "-c", `printf '%s|%s' "$HERMES_SESSION_SECRET" "$DOCKER_HOST"`}, outFile)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	data, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if got := string(data); got != "|unix:///tmp/hermes-fake.sock" {
		t.Fatalf("child env = %q, want hermes secret absent and DOCKER_HOST passed", got)
	}
}
