package backup_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/database"
	"github.com/hermes-scheduler/hermes/internal/models"
	"github.com/hermes-scheduler/hermes/internal/testutil"
)

const sharedPassword = "shared-repo-password-zzz"

type maintenanceFixture struct {
	db       *database.DB
	repo     *models.ReceiveRepo
	dir      string
	m        *backup.Maintainer
	results  []models.ReceiveMaintenance
	restarts []string
	calls    string // file the fake restic appends its argv to
}

// newMaintenance builds one received repository and a fake restic whose
// shell body decides how each command ends; $1 is the subcommand.
func newMaintenance(t *testing.T, shared bool, script string) *maintenanceFixture {
	t.Helper()
	db := testutil.TestDB(t)
	f := &maintenanceFixture{db: db, repo: addReceiveRepo(t, db, "alpha", "rest-pw", 1<<20)}
	if err := db.SetReceiveEnabled(true); err != nil {
		t.Fatal(err)
	}
	if shared {
		sealed, err := newTestSealer(t, testKey).Seal(sharedPassword)
		if err != nil {
			t.Fatal(err)
		}
		f.repo.SealedRepoPassword = sealed
		f.repo.Retention = models.BackupRetention{KeepDaily: 3}
		f.update(t)
	}
	tmp := t.TempDir()
	f.dir = filepath.Join(tmp, "repo")
	f.calls = filepath.Join(tmp, "calls")
	bin := filepath.Join(tmp, "restic")
	body := "#!/bin/sh\necho \"$@\" >> '" + f.calls + "'\n" + script + "\n"
	if err := os.WriteFile(bin, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(f.dir, "config"), "config")
	f.m = &backup.Maintainer{
		Store:   db,
		Sealer:  newTestSealer(t, testKey),
		Restic:  backup.Restic{Bin: bin},
		RepoDir: func(*models.ReceiveRepo) string { return f.dir },
		Restart: func(user string) error { f.restarts = append(f.restarts, user); return nil },
		OnResult: func(_ models.ReceiveRepo, m models.ReceiveMaintenance) {
			f.results = append(f.results, m)
		},
	}
	return f
}

func (f *maintenanceFixture) update(t *testing.T) {
	t.Helper()
	if err := f.db.UpdateReceiveRepo(f.repo); err != nil {
		t.Fatal(err)
	}
}

// run maintains once and returns the stored result.
func (f *maintenanceFixture) run(t *testing.T) *models.ReceiveMaintenance {
	t.Helper()
	if err := f.m.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	m, err := f.db.GetReceiveMaintenance(f.repo.ID)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func (f *maintenanceFixture) commands(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(f.calls)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(b)
}

// addRepoFile writes a file named after its content, as restic does.
func addRepoFile(t *testing.T, dir, sub, content string) string {
	t.Helper()
	sum := sha256.Sum256([]byte(content))
	path := filepath.Join(dir, sub, hex.EncodeToString(sum[:]))
	writeFile(t, path, content)
	return path
}

func TestMaintenanceWithoutOptInVerifiesFilesOnly(t *testing.T) {
	f := newMaintenance(t, false, "exit 1")
	f.repo.Retention = models.BackupRetention{KeepLast: 1}
	f.update(t)
	addRepoFile(t, f.dir, "keys", "key")
	pack := addRepoFile(t, f.dir, "data/ab", "pack")
	writeFile(t, filepath.Join(f.dir, "data", "ab", ".upload-tmp"), "partial")

	m := f.run(t)
	if m.Status != models.ReceiveCheckOK || m.LastOKAt == nil || m.PrunedAt != nil {
		t.Fatalf("result = %+v", m)
	}
	writeFile(t, pack, "tampered")
	m = f.run(t)
	if m.Status != models.ReceiveCheckFailed || !strings.Contains(m.Message, "1 damaged") || m.LastOKAt == nil {
		t.Fatalf("after damage = %+v", m)
	}
	if got := f.commands(t); got != "" {
		t.Errorf("restic ran without a password: %q", got)
	}
	if len(f.results) != 2 || len(f.restarts) != 0 {
		t.Errorf("results %d, restarts %v", len(f.results), f.restarts)
	}
}

func TestMaintenanceWithoutOptInProblems(t *testing.T) {
	f := newMaintenance(t, false, "exit 1")
	if m := f.run(t); m.Status != models.ReceiveCheckFailed || !strings.Contains(m.Message, "no key") {
		t.Fatalf("no key = %+v", m)
	}
	lock := addRepoFile(t, f.dir, "locks", "lock")
	if m := f.run(t); m.Status != models.ReceiveCheckLocked {
		t.Fatalf("live lock = %+v", m)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(lock, old, old); err != nil {
		t.Fatal(err)
	}
	addRepoFile(t, f.dir, "keys", "key")
	if m := f.run(t); m.Status != models.ReceiveCheckOK {
		t.Fatalf("stale lock = %+v", m)
	}
	// A repository that was fine and lost its config is a failure.
	if err := os.Remove(filepath.Join(f.dir, "config")); err != nil {
		t.Fatal(err)
	}
	if m := f.run(t); m.Status != models.ReceiveCheckFailed {
		t.Fatalf("lost config = %+v", m)
	}
}

func TestMaintenanceCheckFailureNeverPrunes(t *testing.T) {
	f := newMaintenance(t, true, `echo "pack broken $RESTIC_PASSWORD" >&2; exit 1`)
	logs := captureLog(t)
	m := f.run(t)
	if m.Status != models.ReceiveCheckFailed || !strings.Contains(m.Message, "pack broken [redacted]") {
		t.Fatalf("result = %+v", m)
	}
	if strings.Contains(m.Message+logs.String(), sharedPassword) {
		t.Errorf("password leaked: %q / %q", m.Message, logs.String())
	}
	if got := f.commands(t); got != "check\n" {
		t.Errorf("commands = %q", got)
	}
}

func TestMaintenancePrunes(t *testing.T) {
	f := newMaintenance(t, true, `[ "$RESTIC_PASSWORD" = '`+sharedPassword+`' ] || exit 12`)
	m := f.run(t)
	if m.Status != models.ReceiveCheckOK || m.PrunedAt == nil {
		t.Fatalf("result = %+v", m)
	}
	if got := f.commands(t); got != "check\nforget --keep-daily 3 --prune\n" {
		t.Errorf("commands = %q", got)
	}
	if len(f.restarts) != 1 || f.restarts[0] != "alpha" {
		t.Errorf("restarts = %v", f.restarts)
	}

	// Without a receiver retention there is only the check.
	f.repo.Retention = models.BackupRetention{}
	f.update(t)
	if err := os.Remove(f.calls); err != nil {
		t.Fatal(err)
	}
	pruned := *m.PrunedAt
	m = f.run(t)
	if got := f.commands(t); got != "check\n" || m.PrunedAt == nil || !m.PrunedAt.Equal(pruned) {
		t.Errorf("commands = %q, result %+v", got, m)
	}
}

func TestMaintenanceLockedRepository(t *testing.T) {
	f := newMaintenance(t, true, `[ "$1" = unlock ] || exit 11`)
	m := f.run(t)
	if m.Status != models.ReceiveCheckLocked || m.LastOKAt != nil || m.PrunedAt != nil {
		t.Fatalf("result = %+v", m)
	}
	if got := f.commands(t); got != "check\nunlock\ncheck\n" {
		t.Errorf("commands = %q", got)
	}
}

func TestMaintenanceStaleLockAndLockedPrune(t *testing.T) {
	// The first check finds a stale lock; unlock clears it.
	f := newMaintenance(t, true, `case "$1" in
unlock) touch "$0.unlocked" ;;
check) [ -e "$0.unlocked" ] || exit 11 ;;
forget) exit 11 ;;
esac`)
	m := f.run(t)
	if m.Status != models.ReceiveCheckLocked || m.PrunedAt != nil || len(f.restarts) != 0 {
		t.Fatalf("result = %+v, restarts %v", m, f.restarts)
	}
}

func TestMaintenanceSkips(t *testing.T) {
	f := newMaintenance(t, true, "exit 0")
	if err := os.Remove(filepath.Join(f.dir, "config")); err != nil {
		t.Fatal(err)
	}
	if m := f.run(t); m != nil {
		t.Errorf("uninitialised repository recorded %+v", m)
	}
	writeFile(t, filepath.Join(f.dir, "config"), "config")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := f.m.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.db.SetReceiveEnabled(false); err != nil {
		t.Fatal(err)
	}
	if m := f.run(t); m != nil || f.commands(t) != "" {
		t.Errorf("receiving off: result %+v, commands %q", m, f.commands(t))
	}
}

func TestMaintenanceKeyProblems(t *testing.T) {
	f := newMaintenance(t, true, "exit 0")
	f.m.Sealer = nil
	if m := f.run(t); m.Status != models.ReceiveCheckFailed {
		t.Errorf("no key = %+v", m)
	}
	f.m.Sealer = newTestSealer(t, strings.Repeat("o", 40))
	if m := f.run(t); m.Status != models.ReceiveCheckFailed {
		t.Errorf("wrong key = %+v", m)
	}
}

func TestIntegrationMaintenance(t *testing.T) {
	bin := realResticBin(t)
	f := newMaintenance(t, true, "exit 0")
	f.m.Restic = backup.Restic{Bin: bin, CacheDir: t.TempDir()}
	f.repo.Retention = models.BackupRetention{KeepLast: 1}
	f.update(t)
	if err := os.RemoveAll(f.dir); err != nil {
		t.Fatal(err)
	}
	repo := backup.Repo{Type: "local", Location: f.dir, Password: sharedPassword}
	ctx := context.Background()
	if err := f.m.Restic.Init(ctx, repo); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(t.TempDir(), "file")
	for _, content := range []string{"one", "two"} {
		writeFile(t, source, content)
		if _, _, err := f.m.Restic.Backup(ctx, repo, "backup", source); err != nil {
			t.Fatal(err)
		}
	}
	if m := f.run(t); m.Status != models.ReceiveCheckOK || m.PrunedAt == nil {
		t.Fatalf("with password = %+v", m)
	}
	// The same repository passes the password-less verification.
	f.repo.SealedRepoPassword = ""
	f.update(t)
	if m := f.run(t); m.Status != models.ReceiveCheckOK {
		t.Fatalf("without password = %+v", m)
	}
}
