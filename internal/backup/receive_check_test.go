package backup_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/database"
	"github.com/hermes-scheduler/hermes/internal/models"
	"github.com/hermes-scheduler/hermes/internal/testutil"
)

const sharedPassword = "shared-repo-password"

type checkFixture struct {
	dir     string
	db      *database.DB
	checker *backup.ReceiveChecker
	repo    *models.ReceiveRepo
	pruned  []string
}

// newCheckFixture has one repository with a shared password and a
// retention, and a fake restic. The fake exits with the status in
// dir/<command>.exit (one status per line, consumed one per call, the
// last one stays) and prints dir/stderr on failure.
func newCheckFixture(t *testing.T) *checkFixture {
	t.Helper()
	f := &checkFixture{dir: t.TempDir(), db: testutil.TestDB(t)}
	script := "#!/bin/sh\n" +
		"d=\"" + f.dir + "\"\n" +
		"echo \"$@\" >> \"$d/argv\"\n" +
		"env >> \"$d/env\"\n" +
		"[ \"$1\" = snapshots ] && [ ! -f \"$d/snapshots.exit\" ] && { cat \"$d/snapshots.json\"; exit 0; }\n" +
		"[ -f \"$d/$1.exit\" ] || exit 0\n" +
		"code=$(head -n 1 \"$d/$1.exit\")\n" +
		"[ $(wc -l < \"$d/$1.exit\") -gt 1 ] && sed -i 1d \"$d/$1.exit\"\n" +
		"[ \"$code\" = 0 ] || cat \"$d/stderr\" >&2\n" +
		"exit $code\n"
	writeFile(t, filepath.Join(f.dir, "stderr"), "boom with "+sharedPassword)
	writeFile(t, filepath.Join(f.dir, "snapshots.json"), `[{"tags":["hermes-plan-2-200"]},{"tags":["hermes-plan-1-100","x"]},{"tags":["hermes-plan-1-100"]},{"tags":["hermes-plan-x"]},{}]`)

	if err := f.db.SetReceiveEnabled(true); err != nil {
		t.Fatal(err)
	}
	f.repo = addReceiveRepo(t, f.db, "alpha", "rest-pw", 0)
	sealer := newTestSealer(t, testKey)
	sealed, err := sealer.Seal(sharedPassword)
	if err != nil {
		t.Fatal(err)
	}
	f.repo.SealedRepoPassword = sealed
	f.repo.Retention = models.BackupRetention{KeepDaily: 7}
	f.update(t)
	f.checker = &backup.ReceiveChecker{
		Store:   f.db,
		Sealer:  sealer,
		Restic:  backup.Restic{Bin: writeScript(t, f.dir, "restic", script)},
		RepoDir: func(r *models.ReceiveRepo) string { return "/repos/" + r.Username },
		Pruned:  func(user string) error { f.pruned = append(f.pruned, user); return nil },
	}
	return f
}

func (f *checkFixture) update(t *testing.T) {
	t.Helper()
	if err := f.db.UpdateReceiveRepo(f.repo); err != nil {
		t.Fatal(err)
	}
}

func (f *checkFixture) exit(t *testing.T, command string, codes ...int) {
	t.Helper()
	lines := ""
	for _, c := range codes {
		lines += strconv.Itoa(c) + "\n"
	}
	writeFile(t, filepath.Join(f.dir, command+".exit"), lines)
}

// run runs the checker and returns the stored result and the commands
// restic was called with.
func (f *checkFixture) run(t *testing.T) (models.ReceiveCheck, []string) {
	t.Helper()
	argv := filepath.Join(f.dir, "argv")
	_ = os.Remove(argv)
	if err := f.checker.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	check, err := f.db.GetReceiveCheck(f.repo.ID)
	if err != nil || check == nil {
		t.Fatalf("GetReceiveCheck = %v, %v", check, err)
	}
	data, err := os.ReadFile(argv)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var commands []string
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line != "" {
			commands = append(commands, strings.Fields(line)[0])
		}
	}
	return *check, commands
}

func assertCheck(t *testing.T, check models.ReceiveCheck, commands []string, status, want string) {
	t.Helper()
	if check.Status != status || strings.Join(commands, " ") != want {
		t.Fatalf("status %q (%s), commands %v; want %q, %q", check.Status, check.Message, commands, status, want)
	}
}

func TestReceiveCheckPrunes(t *testing.T) {
	f := newCheckFixture(t)
	var told []models.ReceiveCheck
	f.checker.OnFinished = func(_ models.ReceiveRepo, c models.ReceiveCheck) { told = append(told, c) }
	check, commands := f.run(t)
	assertCheck(t, check, commands, models.ReceiveCheckOK, "check snapshots forget")
	if check.LastOKAt.IsZero() || check.PrunedAt.IsZero() || check.PeerID != f.repo.PeerID {
		t.Fatalf("check = %+v", check)
	}
	argv, _ := os.ReadFile(filepath.Join(f.dir, "argv"))
	if !strings.Contains(string(argv), "forget --keep-daily 7 --prune --tag hermes-plan-1-100 --tag hermes-plan-2-200 --group-by tags --retry-lock 10m") {
		t.Fatalf("argv = %s", argv)
	}
	env, _ := os.ReadFile(filepath.Join(f.dir, "env"))
	for _, want := range []string{"RESTIC_REPOSITORY=/repos/alpha\n", "RESTIC_PASSWORD=" + sharedPassword} {
		if !strings.Contains(string(env), want) {
			t.Fatalf("env lacks %q", want)
		}
	}
	if len(f.pruned) != 1 || f.pruned[0] != "alpha" || len(told) != 1 {
		t.Fatalf("pruned = %v, told = %v", f.pruned, told)
	}

	// Without a retention nothing is forgotten; the last prune is kept.
	f.repo.Retention = models.BackupRetention{}
	f.update(t)
	again, commands := f.run(t)
	assertCheck(t, again, commands, models.ReceiveCheckOK, "check")
	if !again.PrunedAt.Equal(check.PrunedAt) {
		t.Fatalf("PrunedAt = %v, want %v", again.PrunedAt, check.PrunedAt)
	}
}

func TestReceiveCheckWithoutOptIn(t *testing.T) {
	f := newCheckFixture(t)
	f.repo.SealedRepoPassword = ""
	f.update(t)
	check, commands := f.run(t)
	assertCheck(t, check, commands, models.ReceiveCheckSkipped, "")
}

func TestReceiveCheckFailureIsRedactedAndNotPruned(t *testing.T) {
	f := newCheckFixture(t)
	f.exit(t, "check", 1)
	logs := captureLog(t)
	check, commands := f.run(t)
	assertCheck(t, check, commands, models.ReceiveCheckFailed, "check")
	if !strings.Contains(check.Message, "boom with [redacted]") || !check.LastOKAt.IsZero() {
		t.Fatalf("check = %+v", check)
	}
	if strings.Contains(check.Message+logs.String(), sharedPassword) {
		t.Fatalf("password leaked: %q %q", check.Message, logs.String())
	}
}

func TestReceiveCheckForgetFailure(t *testing.T) {
	f := newCheckFixture(t)
	f.exit(t, "forget", 1)
	check, commands := f.run(t)
	assertCheck(t, check, commands, models.ReceiveCheckFailed, "check snapshots forget")
	if !check.PrunedAt.IsZero() || len(f.pruned) != 1 || strings.Contains(check.Message, sharedPassword) {
		t.Fatalf("check = %+v, restarts = %v", check, f.pruned)
	}
}

func TestReceiveCheckLocks(t *testing.T) {
	f := newCheckFixture(t)
	// A stale lock is removed and the check retried.
	f.exit(t, "check", 11, 0)
	check, commands := f.run(t)
	assertCheck(t, check, commands, models.ReceiveCheckOK, "check unlock check snapshots forget")

	// A live one stays.
	f.exit(t, "check", 11)
	f.pruned = nil
	locked, commands := f.run(t)
	assertCheck(t, locked, commands, models.ReceiveCheckLocked, "check unlock check")
	if !locked.LastOKAt.Equal(check.LastOKAt) {
		t.Fatalf("LastOKAt = %v, want %v", locked.LastOKAt, check.LastOKAt)
	}

	f.exit(t, "check", 0)
	f.exit(t, "forget", 11)
	locked, commands = f.run(t)
	assertCheck(t, locked, commands, models.ReceiveCheckLocked, "check snapshots forget unlock forget")
	if len(f.pruned) != 0 {
		t.Fatalf("restarted after a locked prune: %v", f.pruned)
	}

	f.exit(t, "check", 11)
	f.exit(t, "unlock", 1)
	failed, commands := f.run(t)
	assertCheck(t, failed, commands, models.ReceiveCheckFailed, "check unlock")
}

func TestReceiveCheckNotInitialised(t *testing.T) {
	f := newCheckFixture(t)
	f.exit(t, "check", 10)
	check, commands := f.run(t)
	assertCheck(t, check, commands, models.ReceiveCheckSkipped, "check")

	// A repository that was there before and is gone is a failure.
	f.exit(t, "check", 0, 10)
	f.run(t)
	gone, commands := f.run(t)
	assertCheck(t, gone, commands, models.ReceiveCheckFailed, "check")
}

func TestReceiveCheckUnusablePassword(t *testing.T) {
	f := newCheckFixture(t)
	f.checker.Sealer = nil
	check, commands := f.run(t)
	assertCheck(t, check, commands, models.ReceiveCheckFailed, "")

	f.checker.Sealer = newTestSealer(t, strings.Repeat("x", 40))
	check, commands = f.run(t)
	assertCheck(t, check, commands, models.ReceiveCheckFailed, "")
}

// withdrawingStore withdraws the opt-in while the check is running.
type withdrawingStore struct{ *database.DB }

func (s withdrawingStore) GetReceiveRepo(id int64) (*models.ReceiveRepo, error) {
	r, err := s.DB.GetReceiveRepo(id)
	if r != nil {
		r.SealedRepoPassword = ""
	}
	return r, err
}

func TestReceiveCheckOptInWithdrawnDuringCheck(t *testing.T) {
	f := newCheckFixture(t)
	f.checker.Store = withdrawingStore{f.db}
	check, commands := f.run(t)
	assertCheck(t, check, commands, models.ReceiveCheckOK, "check")
}

func TestReceiveCheckOffAndCancelled(t *testing.T) {
	f := newCheckFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := f.checker.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run = %v", err)
	}
	if err := f.db.SetReceiveEnabled(false); err != nil {
		t.Fatal(err)
	}
	if err := f.checker.Run(context.Background()); err != nil {
		t.Fatalf("Run = %v", err)
	}
	if check, err := f.db.GetReceiveCheck(f.repo.ID); err != nil || check != nil {
		t.Fatalf("recorded %+v, %v", check, err)
	}
	f.db.Close()
	if err := f.checker.Run(context.Background()); err == nil {
		t.Fatal("Run on a closed database succeeded")
	}
}

// Without a tag restic would forget across plans.
func TestReceiveCheckLeavesUntaggedSnapshots(t *testing.T) {
	f := newCheckFixture(t)
	writeFile(t, filepath.Join(f.dir, "snapshots.json"), `[{"tags":["mine"]},{}]`)
	check, commands := f.run(t)
	assertCheck(t, check, commands, models.ReceiveCheckOK, "check snapshots")
	if !check.PrunedAt.IsZero() || len(f.pruned) != 0 {
		t.Fatalf("check = %+v, restarts = %v", check, f.pruned)
	}

	f.exit(t, "snapshots", 1)
	check, commands = f.run(t)
	assertCheck(t, check, commands, models.ReceiveCheckFailed, "check snapshots")
	if strings.Contains(check.Message, sharedPassword) {
		t.Fatalf("password leaked: %q", check.Message)
	}
}
