package backup_test

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hermes-scheduler/hermes/internal/models"
)

// newVerifyFixture is a check fixture whose peer shares no password,
// with a sound repository on disk. It returns the path of a data file.
func newVerifyFixture(t *testing.T) (*checkFixture, string, string) {
	t.Helper()
	f := newCheckFixture(t)
	f.repo.SealedRepoPassword = ""
	f.update(t)
	dir := t.TempDir()
	f.checker.RepoDir = func(*models.ReceiveRepo) string { return dir }

	put := func(sub, content string) string {
		sum := sha256.Sum256([]byte(content))
		path := filepath.Join(dir, sub, hex.EncodeToString(sum[:]))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		writeFile(t, path, content)
		return path
	}
	writeFile(t, filepath.Join(dir, "config"), "config")
	put("keys", "key")
	put("snapshots", "snapshot")
	data := put("data/ab", "pack")
	// An unfinished upload is not a repository file.
	writeFile(t, filepath.Join(dir, "data", "ab", "upload.tmp"), "partial")
	return f, dir, data
}

func TestReceiveVerifyOKIsDistinctFromFullCheck(t *testing.T) {
	f, _, data := newVerifyFixture(t)
	check, commands := f.run(t)
	assertCheck(t, check, commands, models.ReceiveCheckOK, "")
	if !check.IntegrityOnly || check.LastOKAt.IsZero() || !check.PrunedAt.IsZero() ||
		!strings.HasPrefix(check.Message, "3 files match") || len(f.pruned) != 0 {
		t.Fatalf("check = %+v, restarts = %v", check, f.pruned)
	}
	if content, err := os.ReadFile(data); err != nil || string(content) != "pack" {
		t.Fatalf("data file changed: %q, %v", content, err)
	}

	// With the password shared again the full check is recorded as such.
	sealed, err := f.checker.Sealer.Seal(sharedPassword)
	if err != nil {
		t.Fatal(err)
	}
	f.repo.SealedRepoPassword = sealed
	f.update(t)
	full, commands := f.run(t)
	assertCheck(t, full, commands, models.ReceiveCheckOK, "check snapshots forget")
	if full.IntegrityOnly {
		t.Fatalf("check = %+v", full)
	}
}

func TestReceiveVerifyFailures(t *testing.T) {
	for name, c := range map[string]struct {
		damage func(t *testing.T, dir, data string)
		want   string
	}{
		"corrupted file": {func(t *testing.T, _, data string) { writeFile(t, data, "rotten") }, "1 damaged files"},
		"unreadable file": {func(t *testing.T, _, data string) {
			if os.Geteuid() == 0 {
				t.Skip("root reads everything")
			}
			if err := os.Chmod(data, 0); err != nil {
				t.Fatal(err)
			}
		}, "cannot be read"},
		"unreadable locks": {func(t *testing.T, dir, _ string) { writeFile(t, filepath.Join(dir, "locks"), "") }, "locks cannot be read"},
		"no key": {func(t *testing.T, dir, _ string) {
			if err := os.RemoveAll(filepath.Join(dir, "keys")); err != nil {
				t.Fatal(err)
			}
		}, "no key"},
	} {
		t.Run(name, func(t *testing.T) {
			f, dir, data := newVerifyFixture(t)
			c.damage(t, dir, data)
			check, commands := f.run(t)
			assertCheck(t, check, commands, models.ReceiveCheckFailed, "")
			if !check.IntegrityOnly || !check.LastOKAt.IsZero() || !strings.Contains(check.Message, c.want) {
				t.Fatalf("check = %+v", check)
			}
		})
	}
}

func TestReceiveVerifyLocksAndMissingConfig(t *testing.T) {
	f, dir, _ := newVerifyFixture(t)
	lock := filepath.Join(dir, "locks", "lock")
	if err := os.Mkdir(filepath.Dir(lock), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, lock, "")
	check, commands := f.run(t)
	assertCheck(t, check, commands, models.ReceiveCheckLocked, "")

	// A stale lock does not hold back the verification.
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(lock, old, old); err != nil {
		t.Fatal(err)
	}
	ok, commands := f.run(t)
	assertCheck(t, ok, commands, models.ReceiveCheckOK, "")

	// A config that disappears after a success is a failure.
	if err := os.Remove(filepath.Join(dir, "config")); err != nil {
		t.Fatal(err)
	}
	gone, commands := f.run(t)
	assertCheck(t, gone, commands, models.ReceiveCheckFailed, "")
}
