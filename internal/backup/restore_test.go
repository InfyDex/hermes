package backup_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hermes-scheduler/hermes/internal/backup"
)

const goodID = "abcdef0123456789"

func TestRestoreOK(t *testing.T) {
	dir := t.TempDir()
	root := t.TempDir()
	out := `{"message_type":"status","percent_done":0.5}` + "\n" +
		`{"message_type":"summary","total_files":3,"files_restored":3,"total_bytes":100,"bytes_restored":100}` + "\n"
	bin := writeFakeResticJSON(t, dir, "0", out, "")
	target := filepath.Join(root, "sub", "r1")

	res, err := backup.Restic{Bin: bin}.Restore(context.Background(), testRepo(), goodID,
		[]string{"/data/a", "/data/b"}, target, root)
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if res.Files != 3 || res.Bytes != 100 {
		t.Fatalf("result = %+v", res)
	}
	fi, err := os.Stat(target)
	if err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("target not created 0700: %v %v", fi, err)
	}
	argv, _ := os.ReadFile(filepath.Join(dir, "argv"))
	realTgt, _ := filepath.EvalSymlinks(target)
	want := "restore\n" + goodID + "\n--target\n" + realTgt + "\n--json\n--include\n/data/a\n--include\n/data/b\n"
	if string(argv) != want {
		t.Fatalf("argv = %q, want %q", argv, want)
	}
	for _, secret := range []string{testPassword, testAccessKey, testSecretKey} {
		if strings.Contains(string(argv), secret) {
			t.Fatal("secret in argv")
		}
	}
}

func TestRestoreRootFromEnvAndLatest(t *testing.T) {
	dir := t.TempDir()
	root := t.TempDir()
	t.Setenv(backup.RestoreRootEnv, root)
	bin := writeFakeResticJSON(t, dir, "0", "", "")
	res, err := backup.Restic{Bin: bin}.Restore(context.Background(), testRepo(), "latest", nil, filepath.Join(root, "x"), "")
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if res != (backup.RestoreResult{}) {
		t.Fatalf("result = %+v", res)
	}
}

func TestRestoreSummaryFallbackAndBadJSON(t *testing.T) {
	dir := t.TempDir()
	root := t.TempDir()
	out := "not json\n" + `{"message_type":"summary","total_files":7,"total_bytes":9}` + "\n{broken\n"
	bin := writeFakeResticJSON(t, dir, "0", out, "")
	res, err := backup.Restic{Bin: bin}.Restore(context.Background(), testRepo(), goodID, nil, filepath.Join(root, "x"), root)
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if res.Files != 7 || res.Bytes != 9 {
		t.Fatalf("result = %+v", res)
	}
}

func TestRestoreValidation(t *testing.T) {
	root := t.TempDir()
	bin := writeFakeResticJSON(t, t.TempDir(), "0", "", "")
	r := backup.Restic{Bin: bin}
	ok := filepath.Join(root, "t")
	link := filepath.Join(root, "link")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name     string
		id       string
		includes []string
		target   string
		root     string
	}{
		{"bad id", "XYZ", nil, ok, root},
		{"short id", "abc", nil, ok, root},
		{"relative target", goodID, nil, "rel/dir", root},
		{"root target", goodID, nil, "/", "/"},
		{"NUL target", goodID, nil, ok + "\x00", root},
		{"dotdot target", goodID, nil, root + "/../etc", root},
		{"outside root", goodID, nil, "/etc/hermes", root},
		{"sibling prefix", goodID, nil, root + "-x/t", root},
		{"symlink escape", goodID, nil, filepath.Join(link, "t"), root},
		{"relative include", goodID, []string{"data"}, ok, root},
		{"NUL include", goodID, []string{"/a\x00b"}, ok, root},
		{"dotdot include", goodID, []string{"/a/../b"}, ok, root},
		{"no root", goodID, nil, ok, ""},
		{"relative root", goodID, nil, ok, "rel"},
	}
	t.Setenv(backup.RestoreRootEnv, "")
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := r.Restore(context.Background(), testRepo(), c.id, c.includes, c.target, c.root); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}

func TestRestoreMkdirFails(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "f")
	os.WriteFile(file, nil, 0o600)
	bin := writeFakeResticJSON(t, t.TempDir(), "0", "", "")
	_, err := backup.Restic{Bin: bin}.Restore(context.Background(), testRepo(), goodID, nil, filepath.Join(file, "x"), root)
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestRestoreFailureRedacted(t *testing.T) {
	root := t.TempDir()
	bin := writeFakeResticJSON(t, t.TempDir(), "1", "", "boom "+testPassword+" "+testSecretKey)
	_, err := backup.Restic{Bin: bin}.Restore(context.Background(), testRepo(), goodID, nil, filepath.Join(root, "x"), root)
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.HasPrefix(err.Error(), "restic restore: ") || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("error = %v", err)
	}
	if strings.Contains(err.Error(), testPassword) || strings.Contains(err.Error(), testSecretKey) {
		t.Fatalf("secret leaked: %v", err)
	}
}

func slowRestic(t *testing.T) (bin, pidFile string) {
	dir := t.TempDir()
	pidFile = filepath.Join(dir, "pid")
	// A background grandchild inherits the pipes; the group kill must
	// reap it too.
	script := "#!/bin/sh\nsleep 30 &\necho $! > " + pidFile + "\nwait\n"
	bin = filepath.Join(dir, "restic")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, pidFile
}

func TestRestoreTimeoutKillsGroup(t *testing.T) {
	root := t.TempDir()
	bin, pidFile := slowRestic(t)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := backup.Restic{Bin: bin}.Restore(ctx, testRepo(), goodID, nil, filepath.Join(root, "x"), root)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v", err)
	}
	if time.Since(start) > 4*time.Second {
		t.Fatal("restore did not stop promptly")
	}
	assertGrandchildDead(t, pidFile)
}

func assertGrandchildDead(t *testing.T, pidFile string) {
	t.Helper()
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("pid file: %v", err)
	}
	pid := strings.TrimSpace(string(b))
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat("/proc/" + pid); err != nil {
			return
		}
		if st, _ := os.ReadFile("/proc/" + pid + "/stat"); strings.Contains(string(st), ") Z ") {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("grandchild %s still running", pid)
}

func TestDumpStreams(t *testing.T) {
	dir := t.TempDir()
	bin := writeFakeResticJSON(t, dir, "0", "FILEBYTES", "")
	var buf bytes.Buffer
	if err := (backup.Restic{Bin: bin}).Dump(context.Background(), testRepo(), goodID, "/data/a.txt", false, &buf); err != nil {
		t.Fatalf("Dump: %v", err)
	}
	if buf.String() != "FILEBYTES" {
		t.Fatalf("got %q", buf.String())
	}
	argv, _ := os.ReadFile(filepath.Join(dir, "argv"))
	if string(argv) != "dump\n"+goodID+"\n--\n/data/a.txt\n" {
		t.Fatalf("argv = %q", argv)
	}
}

func TestDumpDirUsesTar(t *testing.T) {
	dir := t.TempDir()
	bin := writeFakeResticJSON(t, dir, "0", "x", "")
	var buf bytes.Buffer
	if err := (backup.Restic{Bin: bin}).Dump(context.Background(), testRepo(), "latest", "/data", true, &buf); err != nil {
		t.Fatalf("Dump: %v", err)
	}
	argv, _ := os.ReadFile(filepath.Join(dir, "argv"))
	if string(argv) != "dump\n--archive\ntar\nlatest\n--\n/data\n" {
		t.Fatalf("argv = %q", argv)
	}
}

func TestDumpValidation(t *testing.T) {
	bin := writeFakeResticJSON(t, t.TempDir(), "0", "", "")
	r := backup.Restic{Bin: bin}
	for name, c := range map[string][2]string{
		"bad id":   {"nope", "/a"},
		"relative": {goodID, "a/b"},
		"nul":      {goodID, "/a\x00"},
		"dotdot":   {goodID, "/a/../b"},
	} {
		t.Run(name, func(t *testing.T) {
			if err := r.Dump(context.Background(), testRepo(), c[0], c[1], false, &bytes.Buffer{}); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}

func TestDumpFailureRedacted(t *testing.T) {
	bin := writeFakeResticJSON(t, t.TempDir(), "1", "", "bad "+testPassword)
	err := backup.Restic{Bin: bin}.Dump(context.Background(), testRepo(), goodID, "/a", false, &bytes.Buffer{})
	if err == nil || strings.Contains(err.Error(), testPassword) || !strings.HasPrefix(err.Error(), "restic dump: ") {
		t.Fatalf("error = %v", err)
	}
}

func TestDumpTimeoutKillsGroup(t *testing.T) {
	bin, pidFile := slowRestic(t)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	err := backup.Restic{Bin: bin}.Dump(ctx, testRepo(), goodID, "/a", false, &bytes.Buffer{})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v", err)
	}
	assertGrandchildDead(t, pidFile)
}
