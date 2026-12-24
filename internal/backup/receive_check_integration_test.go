package backup_test

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/models"
)

// Real restic: check and prune, a repository held by a running backup
// and the lock that backup leaves behind when it dies.
func TestIntegrationReceiveCheck(t *testing.T) {
	bin := realResticBin(t)
	f := newCheckFixture(t)
	f.checker.Restic.Bin = bin
	f.checker.Restic.CacheDir = filepath.Join(f.dir, "cache")
	repoDir := filepath.Join(f.dir, "repo")
	f.checker.RepoDir = func(*models.ReceiveRepo) string { return repoDir }
	f.repo.Retention = models.BackupRetention{KeepLast: 1}
	f.update(t)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	command := func(args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, bin, args...)
		cmd.Env = append(os.Environ(), "RESTIC_REPOSITORY="+repoDir, "RESTIC_PASSWORD="+sharedPassword,
			"RESTIC_CACHE_DIR="+filepath.Join(f.dir, "cache"))
		return cmd
	}
	restic := func(args ...string) {
		t.Helper()
		if out, err := command(args...).CombinedOutput(); err != nil {
			t.Fatalf("restic %v: %v\n%s", args, err, out)
		}
	}

	check, _ := f.run(t)
	if check.Status != models.ReceiveCheckSkipped {
		t.Fatalf("uninitialised: %+v", check)
	}
	restic("init")
	source := filepath.Join(f.dir, "source")
	for _, content := range []string{"one", "two"} {
		writeFile(t, source, content)
		restic("backup", source)
	}
	check, _ = f.run(t)
	snapshots, err := filepath.Glob(filepath.Join(repoDir, "snapshots", "*"))
	if err != nil || check.Status != models.ReceiveCheckOK || check.PrunedAt.IsZero() || len(snapshots) != 1 {
		t.Fatalf("prune: %+v, snapshots %v, %v", check, snapshots, err)
	}

	// A backup waiting for its input keeps the repository locked.
	writer := command("backup", "--stdin")
	stdin, err := writer.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	writer.Stdout, writer.Stderr = io.Discard, io.Discard
	if err := writer.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stdin.Close(); _ = writer.Process.Kill() }()
	for {
		if locks, _ := filepath.Glob(filepath.Join(repoDir, "locks", "*")); len(locks) > 0 {
			break
		}
		if ctx.Err() != nil {
			t.Fatal("no lock appeared")
		}
		time.Sleep(50 * time.Millisecond)
	}
	defer backup.SetLockWait("1s")()
	check, _ = f.run(t)
	if check.Status != models.ReceiveCheckLocked {
		t.Fatalf("during a backup: %+v", check)
	}

	// The dead backup's lock is removed and the check succeeds.
	_ = writer.Process.Kill()
	_ = writer.Wait()
	check, _ = f.run(t)
	if check.Status != models.ReceiveCheckOK {
		t.Fatalf("after a dead backup: %+v", check)
	}
}
