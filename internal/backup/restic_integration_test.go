package backup_test

// Integration tests against a real restic binary. They use
// HERMES_TEST_RESTIC_BIN, else "restic" from PATH, and skip when
// neither exists. Only local repositories and a closed loopback port
// are used.

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/models"
	"github.com/hermes-scheduler/hermes/internal/testutil"
)

func realResticBin(t *testing.T) string {
	t.Helper()
	if bin := os.Getenv("HERMES_TEST_RESTIC_BIN"); bin != "" {
		return bin
	}
	bin, err := exec.LookPath("restic")
	if err != nil {
		t.Skip("restic not installed (set HERMES_TEST_RESTIC_BIN)")
	}
	return bin
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
}

func TestIntegrationResticService(t *testing.T) {
	bin := realResticBin(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	writeFile(t, filepath.Join(src, "a.txt"), "alpha")
	writeFile(t, filepath.Join(src, "sub", "b.txt"), "bravo!")
	writeFile(t, filepath.Join(src, "skip.log"), "excluded")

	db := testutil.TestDB(t)
	staging := filepath.Join(dir, "staging")
	svc := backup.NewServiceWithRuns(db, newTestSealer(t, testKey),
		backup.Restic{Bin: bin, CacheDir: filepath.Join(dir, "cache")},
		staging, filepath.Join(dir, "logs"),
		backup.PreStepExecutor{StagingBase: staging, Runner: &fakePreStepRunner{}})
	svc.RestoreRoot = filepath.Join(dir, "restore")

	in := validLocalInput()
	in.Location = filepath.Join(dir, "repo")
	dest, err := svc.Create(in)
	if err != nil {
		t.Fatalf("create destination: %v", err)
	}

	// test, init, test
	res, err := svc.Test(ctx, dest.ID)
	if err != nil || res.Outcome != backup.OutcomeNotInitialised {
		t.Fatalf("test before init = %+v, %v", res, err)
	}
	if err := svc.Init(ctx, dest.ID); err != nil {
		t.Fatalf("init: %v", err)
	}
	if res, err = svc.Test(ctx, dest.ID); err != nil || res.Outcome != backup.OutcomeOK {
		t.Fatalf("test after init = %+v, %v", res, err)
	}
	if err := svc.Init(ctx, dest.ID); err == nil {
		t.Fatal("second init succeeded")
	}
	empty, err := svc.ListSnapshots(ctx, dest.ID, backup.SnapshotFilter{})
	if err != nil || len(empty) != 0 {
		t.Fatalf("snapshots of empty repo = %v, %v", empty, err)
	}

	// backup (stats), with excludes and bandwidth flags
	plan := &models.BackupPlan{
		Name:              "it",
		DestinationID:     dest.ID,
		Sources:           []string{src},
		Excludes:          []string{"*.log"},
		CronExpr:          "0 30 2 * * *",
		BandwidthUpKbps:   100000,
		BandwidthDownKbps: 100000,
		Retention:         models.BackupRetention{KeepLast: 1},
	}
	if err := db.CreateBackupPlan(plan); err != nil {
		t.Fatalf("create plan: %v", err)
	}
	first, err := svc.RunPlan(ctx, plan.ID)
	if err != nil {
		t.Fatalf("first run: %v", err)
	}
	if first.Status != models.BackupRunStatusOK || first.Warning != "" || first.SnapshotID == "" ||
		first.FilesNew != 2 || first.BytesAdded <= 0 || first.BytesTotal != 11 {
		t.Fatalf("first run = %+v", first)
	}

	// second run: changed file, then forget removes the first snapshot
	writeFile(t, filepath.Join(src, "a.txt"), "alpha-two")
	second, err := svc.RunPlan(ctx, plan.ID)
	if err != nil {
		t.Fatalf("second run: %v", err)
	}
	if second.Warning != "" || second.FilesChanged != 1 || second.BytesTotal != 15 {
		t.Fatalf("second run = %+v", second)
	}
	snaps, err := svc.ListSnapshots(ctx, dest.ID, backup.SnapshotFilter{})
	if err != nil || len(snaps) != 1 {
		t.Fatalf("snapshots after forget = %+v, %v", snaps, err)
	}
	s := snaps[0]
	if s.ID != second.SnapshotID || !strings.HasPrefix(s.ID, s.ShortID) || s.Time.IsZero() ||
		s.Hostname == "" || len(s.Paths) != 1 || s.Paths[0] != src {
		t.Fatalf("snapshot = %+v, run id %s", s, second.SnapshotID)
	}
	byHost, err := svc.ListSnapshots(ctx, dest.ID, backup.SnapshotFilter{Host: s.Hostname})
	if err != nil || len(byHost) != 1 {
		t.Fatalf("host filter = %v, %v", byHost, err)
	}
	byTag, err := svc.ListSnapshots(ctx, dest.ID, backup.SnapshotFilter{Tag: "none"})
	if err != nil || len(byTag) != 0 {
		t.Fatalf("tag filter = %v, %v", byTag, err)
	}

	// ls: one level, excluded file absent
	entries, err := svc.BrowseSnapshot(ctx, dest.ID, s.ShortID, src)
	if err != nil {
		t.Fatalf("ls: %v", err)
	}
	got := map[string]backup.Entry{}
	for _, e := range entries {
		got[e.Name] = e
	}
	if len(got) != 2 || got["a.txt"].Type != "file" || got["a.txt"].Size != 9 ||
		got["a.txt"].Mtime.IsZero() || got["sub"].Type != "dir" {
		t.Fatalf("ls entries = %+v", entries)
	}
	root, err := svc.BrowseSnapshot(ctx, dest.ID, "latest", "/")
	if err != nil || len(root) != 1 {
		t.Fatalf("ls / = %+v, %v", root, err)
	}
	stat, err := svc.StatSnapshotPath(ctx, dest.ID, s.ID, filepath.Join(src, "sub", "b.txt"))
	if err != nil || stat.Size != 6 {
		t.Fatalf("stat = %+v, %v", stat, err)
	}
	if _, err := svc.StatSnapshotPath(ctx, dest.ID, s.ID, filepath.Join(src, "nope")); !errors.Is(err, backup.ErrPathNotFound) {
		t.Fatalf("stat missing = %v", err)
	}

	// restore: everything, then one include
	all, err := svc.RestoreSnapshot(ctx, dest.ID, s.ID, nil, "all")
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	assertContent(t, filepath.Join(svc.RestoreRoot, "all", src, "a.txt"), "alpha-two")
	assertContent(t, filepath.Join(svc.RestoreRoot, "all", src, "sub", "b.txt"), "bravo!")
	if all.Bytes != 15 || all.Files < 2 {
		t.Fatalf("restore result = %+v", all)
	}
	if _, err := svc.RestoreSnapshot(ctx, dest.ID, s.ID, []string{filepath.Join(src, "sub")}, "one"); err != nil {
		t.Fatalf("restore include: %v", err)
	}
	assertContent(t, filepath.Join(svc.RestoreRoot, "one", src, "sub", "b.txt"), "bravo!")
	if _, err := os.Stat(filepath.Join(svc.RestoreRoot, "one", src, "a.txt")); !os.IsNotExist(err) {
		t.Fatalf("include restored a.txt too: %v", err)
	}

	// include paths with glob characters are taken literally
	writeFile(t, filepath.Join(src, `g[1]*?.txt`), "glob")
	if _, err := svc.RunPlan(ctx, plan.ID); err != nil {
		t.Fatalf("glob run: %v", err)
	}
	if _, err := svc.RestoreSnapshot(ctx, dest.ID, "latest", []string{filepath.Join(src, `g[1]*?.txt`)}, "glob"); err != nil {
		t.Fatalf("restore glob name: %v", err)
	}
	assertContent(t, filepath.Join(svc.RestoreRoot, "glob", src, `g[1]*?.txt`), "glob")
	if snaps, err = svc.ListSnapshots(ctx, dest.ID, backup.SnapshotFilter{}); err != nil || len(snaps) != 1 {
		t.Fatalf("snapshots = %+v, %v", snaps, err)
	}
	s = snaps[0]

	// dump: file and directory
	var out bytes.Buffer
	if err := svc.DumpSnapshot(ctx, dest.ID, s.ID, filepath.Join(src, "a.txt"), false, &out); err != nil {
		t.Fatalf("dump file: %v", err)
	}
	if out.String() != "alpha-two" {
		t.Fatalf("dump file = %q", out.String())
	}
	out.Reset()
	if err := svc.DumpSnapshot(ctx, dest.ID, s.ID, src, true, &out); err != nil {
		t.Fatalf("dump dir: %v", err)
	}
	found := false
	tr := tar.NewReader(&out)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("read tar: %v", err)
		}
		if strings.HasSuffix(hdr.Name, "sub/b.txt") {
			found = true
		}
	}
	if !found {
		t.Fatal("tar lacks sub/b.txt")
	}
	if err := svc.DumpSnapshot(ctx, dest.ID, s.ID, "/nope", false, io.Discard); err == nil {
		t.Fatal("dump of a missing path succeeded")
	}

	// wrong password
	bad := backup.Restic{Bin: bin, CacheDir: filepath.Join(dir, "cache")}.
		Test(ctx, backup.Repo{Type: "local", Location: in.Location, Password: "not-the-password"})
	if bad.Outcome != backup.OutcomeWrongPassword {
		t.Fatalf("wrong password = %+v", bad)
	}
}

// An S3 endpoint nobody listens on: exercises the unreachable path
// without any network.
func TestIntegrationResticUnreachable(t *testing.T) {
	bin := realResticBin(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	res := backup.Restic{Bin: bin, CacheDir: t.TempDir()}.Test(ctx, backup.Repo{
		Type: "s3", Location: "s3:http://127.0.0.1:1/bucket",
		Password: "pw-pw-pw-pw", AccessKey: "AKIATEST", SecretKey: "sekrit-value",
	})
	if res.Outcome != backup.OutcomeUnreachable {
		t.Fatalf("unreachable = %+v", res)
	}
}

func assertContent(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil || string(got) != want {
		t.Fatalf("%s = %q, %v; want %q", path, got, err, want)
	}
}

// An unreadable source file makes restic exit 3 with a snapshot of the
// rest: the run is ok with a warning.
func TestIntegrationResticUnreadableFile(t *testing.T) {
	bin := realResticBin(t)
	if os.Geteuid() == 0 {
		t.Skip("root can read any file")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	writeFile(t, filepath.Join(src, "a.txt"), "alpha")
	writeFile(t, filepath.Join(src, "locked.txt"), "bravo")
	if err := os.Chmod(filepath.Join(src, "locked.txt"), 0); err != nil {
		t.Fatalf("chmod: %v", err)
	}

	db := testutil.TestDB(t)
	staging := filepath.Join(dir, "staging")
	svc := backup.NewServiceWithRuns(db, newTestSealer(t, testKey),
		backup.Restic{Bin: bin, CacheDir: filepath.Join(dir, "cache")},
		staging, filepath.Join(dir, "logs"),
		backup.PreStepExecutor{StagingBase: staging, Runner: &fakePreStepRunner{}})

	in := validLocalInput()
	in.Location = filepath.Join(dir, "repo")
	dest, err := svc.Create(in)
	if err != nil {
		t.Fatalf("create destination: %v", err)
	}
	if err := svc.Init(ctx, dest.ID); err != nil {
		t.Fatalf("init: %v", err)
	}
	plan := &models.BackupPlan{
		Name:          "partial",
		DestinationID: dest.ID,
		Sources:       []string{src},
		CronExpr:      "0 30 2 * * *",
		Retention:     models.BackupRetention{KeepLast: 1},
	}
	if err := db.CreateBackupPlan(plan); err != nil {
		t.Fatalf("create plan: %v", err)
	}
	run, err := svc.RunPlan(ctx, plan.ID)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if run.Status != models.BackupRunStatusOK || run.SnapshotID == "" || run.FilesNew != 1 ||
		run.BytesTotal != 5 || !strings.Contains(run.Warning, "locked.txt") {
		t.Fatalf("run = %+v", run)
	}
}
