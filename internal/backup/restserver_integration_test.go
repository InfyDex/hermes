package backup_test

// Integration tests of the receive server against real rest-server
// (HERMES_TEST_RESTSERVER_BIN or PATH) and restic binaries; they skip
// without them and only use loopback.

import (
	"context"
	"crypto/rand"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/testutil"
)

func TestIntegrationReceiveServer(t *testing.T) {
	restServer := os.Getenv("HERMES_TEST_RESTSERVER_BIN")
	if restServer == "" {
		var err error
		if restServer, err = exec.LookPath("rest-server"); err != nil {
			t.Skip("rest-server not installed (set HERMES_TEST_RESTSERVER_BIN)")
		}
	}
	restic := realResticBin(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	captureLog(t)

	const quota = 6 << 20
	db := testutil.TestDB(t)
	alpha := addReceiveRepo(t, db, "alpha", "pw-alpha", quota)
	addReceiveRepo(t, db, "beta", "pw-beta", quota)
	if err := db.SetReceiveEnabled(true); err != nil {
		t.Fatal(err)
	}
	s := newReceiveServer(t, db, backup.ReceiveConfig{Binary: restServer})
	mustSync(t, s)
	host := s.Addr().String()

	cache := t.TempDir()
	run := func(user, password, repo string, args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, restic, append([]string{"--retry-lock", "5s"}, args...)...)
		cmd.Env = append(os.Environ(),
			"RESTIC_REPOSITORY=rest:http://"+user+":"+password+"@"+host+"/"+repo+"/",
			"RESTIC_PASSWORD=repo-password", "RESTIC_CACHE_DIR="+cache)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	// ready waits for an instance to accept requests.
	ready := func(user, password string) {
		t.Helper()
		restDo(t, http.DefaultClient, "HEAD", "http://"+host+"/"+user+"/main/config", user, password)
	}
	src := t.TempDir()
	backupRandom := func(user string, size int) (string, error) {
		t.Helper()
		data := make([]byte, size) // incompressible and never deduplicated
		if _, err := rand.Read(data); err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(src, "data")
		writeFile(t, file, string(data))
		return run(user, "pw-"+user, user+"/main", "backup", file)
	}
	must := func(out string, err error) string {
		t.Helper()
		if err != nil {
			t.Fatalf("restic: %v\n%s", err, out)
		}
		return out
	}

	ready("alpha", "pw-alpha")
	ready("beta", "pw-beta")
	must(run("alpha", "pw-alpha", "alpha/main", "init"))
	must(run("beta", "pw-beta", "beta/main", "init"))
	if _, err := os.Stat(filepath.Join(s.RepoDir(alpha), "config")); err != nil {
		t.Fatalf("repository not at RepoDir: %v", err)
	}
	// Restart so that each instance counts the empty repository.
	for _, user := range []string{"alpha", "beta"} {
		if err := s.Restart(user); err != nil {
			t.Fatal(err)
		}
		ready(user, "pw-"+user)
	}

	// Each peer has its own quota: together these exceed one quota.
	must(backupRandom("alpha", 3<<20))
	must(backupRandom("beta", 3<<20))

	// Append-only: nothing can be removed.
	snapshotFiles, err := filepath.Glob(filepath.Join(s.RepoDir(alpha), "snapshots", "*"))
	if err != nil || len(snapshotFiles) != 1 {
		t.Fatalf("snapshot files = %v, %v", snapshotFiles, err)
	}
	out, _ := run("alpha", "pw-alpha", "alpha/main", "forget", filepath.Base(snapshotFiles[0]))
	if !strings.Contains(out, "403") {
		t.Fatalf("forget was not refused:\n%s", out)
	}
	if out := must(run("alpha", "pw-alpha", "alpha/main", "snapshots", "--json")); !strings.Contains(out, `"short_id"`) {
		t.Fatalf("snapshot gone: %s", out)
	}
	blobs, err := filepath.Glob(filepath.Join(s.RepoDir(alpha), "data", "*", "*"))
	if err != nil || len(blobs) == 0 {
		t.Fatalf("no data files: %v", err)
	}
	blobURL := "http://" + host + "/alpha/main/data/" + filepath.Base(blobs[0])
	if code, _ := restDo(t, http.DefaultClient, "DELETE", blobURL, "alpha", "pw-alpha"); code != http.StatusForbidden {
		t.Fatalf("DELETE = %d, want 403", code)
	}
	if _, err := os.Stat(blobs[0]); err != nil {
		t.Fatalf("data file removed: %v", err)
	}

	// Isolation.
	for _, c := range []struct{ user, password, repo string }{
		{"beta", "pw-beta", "alpha/main"},
		{"alpha", "pw-beta", "alpha/main"},
	} {
		if out, err := run(c.user, c.password, c.repo, "snapshots"); err == nil || !strings.Contains(out, "401") {
			t.Fatalf("%s reading %s: %v\n%s", c.user, c.repo, err, out)
		}
	}
	if code, _ := restDo(t, http.DefaultClient, "GET", blobURL, "beta", "pw-beta"); code != http.StatusUnauthorized {
		t.Fatalf("beta fetching alpha's data = %d", code)
	}

	// Quota: alpha is stopped at its limit, beta still has room.
	if out, err := backupRandom("alpha", 5<<20); err == nil || !strings.Contains(out, "maximum size") && !strings.Contains(out, "507") {
		t.Fatalf("backup over quota not refused: %v\n%s", err, out)
	}
	must(backupRandom("beta", 1<<20))
}
