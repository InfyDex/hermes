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
)

// writeFakeResticJSON writes a fake restic into dir that appends its
// argv to dir/argv, prints the contents of dir/stdout.json to stdout,
// message to stderr and exits with exitCode. The JSON payload goes
// through a file so its quotes never touch the shell script.
func writeFakeResticJSON(t *testing.T, dir, exitCode, stdoutContent, message string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "stdout.json"), []byte(stdoutContent), 0644); err != nil {
		t.Fatalf("write fake stdout: %v", err)
	}
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$@\" >> \"" + dir + "/argv\"\n" +
		"cat \"" + dir + "/stdout.json\"\n" +
		"printf '%s\\n' \"" + message + "\" >&2\n" +
		"exit " + exitCode + "\n"
	path := filepath.Join(dir, "restic")
	if err := os.WriteFile(path, []byte(script), 0755); err != nil {
		t.Fatalf("write fake restic: %v", err)
	}
	return path
}

func TestResticSnapshotsSuccess(t *testing.T) {
	dir := t.TempDir()
	stdout := `[
		{
			"snapshot_id": "1111111111111111111111111111111111111111111111111111111111111111",
			"short_id": "11111111",
			"time": "2026-12-14T04:00:00.000000000Z",
			"parent": null,
			"tree": "2222222222222222222222222222222222222222222222222222222222222222",
			"paths": ["/data"],
			"hostname": "host-a",
			"username": "root",
			"tags": ["hermes-plan-1"]
		}
	]`
	bin := writeFakeResticJSON(t, dir, "0", stdout, "")
	r := backup.Restic{Bin: bin}

	got, err := r.Snapshots(context.Background(), testRepo(), backup.SnapshotFilter{})
	if err != nil {
		t.Fatalf("Snapshots: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d snapshots, want 1", len(got))
	}
	s := got[0]
	if s.ID != "1111111111111111111111111111111111111111111111111111111111111111" {
		t.Errorf("ID = %q", s.ID)
	}
	if s.ShortID != "11111111" {
		t.Errorf("ShortID = %q", s.ShortID)
	}
	if !s.Time.Equal(time.Date(2026, 12, 14, 4, 0, 0, 0, time.UTC)) {
		t.Errorf("Time = %v", s.Time)
	}
	if s.Hostname != "host-a" {
		t.Errorf("Hostname = %q", s.Hostname)
	}
	if len(s.Paths) != 1 || s.Paths[0] != "/data" {
		t.Errorf("Paths = %v", s.Paths)
	}
	if len(s.Tags) != 1 || s.Tags[0] != "hermes-plan-1" {
		t.Errorf("Tags = %v", s.Tags)
	}

	argv := readFileOrFatal(t, filepath.Join(dir, "argv"))
	if strings.TrimSpace(argv) != "snapshots\n--json" {
		t.Fatalf("argv = %q, want just snapshots --json", argv)
	}
	assertNoSecrets(t, "argv", argv)
}

func TestResticSnapshotsFilterArgs(t *testing.T) {
	dir := t.TempDir()
	bin := writeFakeResticJSON(t, dir, "0", "[]", "")
	r := backup.Restic{Bin: bin}

	if _, err := r.Snapshots(context.Background(), testRepo(),
		backup.SnapshotFilter{Tag: "hermes-plan-3", Host: "host-b"}); err != nil {
		t.Fatalf("Snapshots: %v", err)
	}

	argv := readFileOrFatal(t, filepath.Join(dir, "argv"))
	for _, want := range []string{"snapshots", "--json", "--tag", "hermes-plan-3", "--host", "host-b"} {
		if !strings.Contains(argv, want) {
			t.Errorf("argv missing %q:\n%s", want, argv)
		}
	}
	assertNoSecrets(t, "argv", argv)
}

func TestResticSnapshotsEmpty(t *testing.T) {
	cases := []struct {
		name   string
		stdout string
	}{
		{"empty array", "[]"},
		{"null", "null"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			bin := writeFakeResticJSON(t, dir, "0", tc.stdout, "")
			r := backup.Restic{Bin: bin}

			got, err := r.Snapshots(context.Background(), testRepo(), backup.SnapshotFilter{})
			if err != nil {
				t.Fatalf("Snapshots: %v", err)
			}
			if got == nil {
				t.Fatal("Snapshots returned nil, want empty slice")
			}
			if len(got) != 0 {
				t.Fatalf("got %d snapshots, want 0", len(got))
			}
		})
	}
}

func TestResticSnapshotsFailureScrubsSecrets(t *testing.T) {
	dir := t.TempDir()
	// Simulate restic echoing the password back in its error output.
	bin := writeFakeResticJSON(t, dir, "1", "", "Fatal: wrong password or no key found (was: "+testPassword+")")
	r := backup.Restic{Bin: bin}

	_, err := r.Snapshots(context.Background(), testRepo(), backup.SnapshotFilter{})
	if err == nil {
		t.Fatal("expected error from Snapshots")
	}
	msg := err.Error()
	assertNoSecrets(t, "Snapshots error", msg)
	if !strings.Contains(msg, "[redacted]") {
		t.Fatalf("Snapshots error not scrubbed: %s", msg)
	}
	if !strings.HasPrefix(msg, "restic snapshots: ") {
		t.Fatalf("Snapshots error does not name the command: %s", msg)
	}
}

func TestResticSnapshotsBadJSON(t *testing.T) {
	dir := t.TempDir()
	bin := writeFakeResticJSON(t, dir, "0", "not json at all", "")
	r := backup.Restic{Bin: bin}

	_, err := r.Snapshots(context.Background(), testRepo(), backup.SnapshotFilter{})
	if err == nil {
		t.Fatal("expected error from Snapshots on bad JSON")
	}
	if !strings.Contains(err.Error(), "parse restic snapshots output") {
		t.Fatalf("error does not report a parse failure: %v", err)
	}
}

func TestResticSnapshotsTimeoutWrapsContextError(t *testing.T) {
	dir := t.TempDir()
	script := "#!/bin/sh\nprintf '%s\\n' \"loading keys...\" >&2\nexec sleep 5\n"
	bin := filepath.Join(dir, "restic")
	if err := os.WriteFile(bin, []byte(script), 0755); err != nil {
		t.Fatalf("write fake restic: %v", err)
	}
	r := backup.Restic{Bin: bin}

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	_, err := r.Snapshots(ctx, testRepo(), backup.SnapshotFilter{})
	if err == nil {
		t.Fatal("expected error from Snapshots")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error does not wrap context.DeadlineExceeded: %v", err)
	}
	if !strings.HasPrefix(err.Error(), "restic snapshots: ") {
		t.Fatalf("error does not name the command: %v", err)
	}
	if !strings.Contains(err.Error(), "loading keys") {
		t.Fatalf("error missing the stderr tail: %v", err)
	}
}

// lsLine builds one `restic ls --json` entry line. Real restic node
// lines carry no parent field; the parent is derived from the path.
func lsLine(name, typ, entryPath string, size int64, mtime string) string {
	return `{"name":"` + name + `","type":"` + typ + `","path":"` + entryPath +
		`","size":` + fmt.Sprint(size) + `,"mtime":"` + mtime + `"}`
}

func TestResticListFilesSuccess(t *testing.T) {
	dir := t.TempDir()
	// First line is the snapshot object and must be skipped; entries
	// whose path's parent is not dir must be dropped; a non-node
	// struct line must be ignored.
	stdout := strings.Join([]string{
		`{"snapshot_id":"aaaaaaaaaaaaaaaa","short_id":"aaaaaaaa","paths":["/data"]}`,
		lsLine("notes.txt", "file", "/data/app/notes.txt", 12, "2026-12-14T04:00:01Z"),
		lsLine("sub", "dir", "/data/app/sub", 0, "2026-12-14T04:00:01Z"),
		`{"path":"/data/app/tree","struct_type":"tree"}`,
		lsLine("elsewhere", "file", "/data/other/x", 3, "2026-12-14T04:00:01Z"),
	}, "\n") + "\n"
	bin := writeFakeResticJSON(t, dir, "0", stdout, "")
	r := backup.Restic{Bin: bin}

	got, err := r.ListFiles(context.Background(), testRepo(), "aaaaaaaa", "/data/app")
	if err != nil {
		t.Fatalf("ListFiles: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d entries, want 2: %+v", len(got), got)
	}
	if got[0].Name != "notes.txt" || got[0].Path != "/data/app/notes.txt" ||
		got[0].Type != "file" || got[0].Size != 12 {
		t.Errorf("entry 0 = %+v", got[0])
	}
	if !got[0].Mtime.Equal(time.Date(2026, 12, 14, 4, 0, 1, 0, time.UTC)) {
		t.Errorf("entry 0 mtime = %v", got[0].Mtime)
	}
	if got[1].Name != "sub" || got[1].Type != "dir" {
		t.Errorf("entry 1 = %+v", got[1])
	}

	argv := readFileOrFatal(t, filepath.Join(dir, "argv"))
	for _, want := range []string{"ls", "--json", "aaaaaaaa", "--", "/data/app"} {
		if !strings.Contains(argv, want) {
			t.Errorf("argv missing %q:\n%s", want, argv)
		}
	}
	assertNoSecrets(t, "argv", argv)
}

func TestResticListFilesLatestAccepted(t *testing.T) {
	dir := t.TempDir()
	bin := writeFakeResticJSON(t, dir, "0",
		`{"snapshot_id":"aaaaaaaaaaaaaaaa"}`+"\n", "")
	r := backup.Restic{Bin: bin}

	got, err := r.ListFiles(context.Background(), testRepo(), "latest", "/data/app")
	if err != nil {
		t.Fatalf("ListFiles with latest: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("got %d entries, want 0", len(got))
	}
	argv := readFileOrFatal(t, filepath.Join(dir, "argv"))
	if !strings.Contains(argv, "latest") {
		t.Errorf("argv missing latest:\n%s", argv)
	}
}

func TestResticListFilesRootDir(t *testing.T) {
	dir := t.TempDir()
	// Entries of "/" have parent "/"; deeper entries must be dropped.
	stdout := strings.Join([]string{
		`{"snapshot_id":"aaaaaaaaaaaaaaaa"}`,
		lsLine("data", "dir", "/data", 0, "2026-12-14T04:00:01Z"),
		lsLine("etc", "dir", "/etc", 0, "2026-12-14T04:00:01Z"),
		lsLine("deep", "file", "/data/app/deep", 1, "2026-12-14T04:00:01Z"),
	}, "\n") + "\n"
	bin := writeFakeResticJSON(t, dir, "0", stdout, "")
	r := backup.Restic{Bin: bin}

	got, err := r.ListFiles(context.Background(), testRepo(), "aaaaaaaa", "/")
	if err != nil {
		t.Fatalf("ListFiles: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d entries, want 2: %+v", len(got), got)
	}
	if got[0].Name != "data" || got[1].Name != "etc" {
		t.Errorf("entries = %+v", got)
	}
}

func TestResticListFilesTrailingSlashDir(t *testing.T) {
	dir := t.TempDir()
	// "/data/app/" cleans to "/data/app"; its entries must still match.
	stdout := strings.Join([]string{
		`{"snapshot_id":"aaaaaaaaaaaaaaaa"}`,
		lsLine("notes.txt", "file", "/data/app/notes.txt", 12, "2026-12-14T04:00:01Z"),
		lsLine("elsewhere", "file", "/data/other/x", 3, "2026-12-14T04:00:01Z"),
	}, "\n") + "\n"
	bin := writeFakeResticJSON(t, dir, "0", stdout, "")
	r := backup.Restic{Bin: bin}

	got, err := r.ListFiles(context.Background(), testRepo(), "aaaaaaaa", "/data/app/")
	if err != nil {
		t.Fatalf("ListFiles: %v", err)
	}
	if len(got) != 1 || got[0].Name != "notes.txt" {
		t.Fatalf("got %+v, want just notes.txt", got)
	}
}

func TestResticListFilesRejectsBadSnapshotID(t *testing.T) {
	for _, id := range []string{
		"", "short", "AAAAAAAA", "zzzzzzzz",
		strings.Repeat("a", 65), "../escape", "-flag",
	} {
		dir := t.TempDir()
		bin := writeFakeResticJSON(t, dir, "0", "[]", "")
		r := backup.Restic{Bin: bin}

		_, err := r.ListFiles(context.Background(), testRepo(), id, "/data/app")
		if err == nil {
			t.Fatalf("ListFiles accepted snapshot id %q", id)
		}
		if _, statErr := os.Stat(filepath.Join(dir, "argv")); !os.IsNotExist(statErr) {
			t.Fatalf("restic was invoked for invalid snapshot id %q", id)
		}
	}
}

func TestResticListFilesRejectsBadDir(t *testing.T) {
	for _, dir := range []string{"relative/path", "", "/data\x00evil"} {
		tmp := t.TempDir()
		bin := writeFakeResticJSON(t, tmp, "0", "[]", "")
		r := backup.Restic{Bin: bin}

		_, err := r.ListFiles(context.Background(), testRepo(), "aaaaaaaa", dir)
		if err == nil {
			t.Fatalf("ListFiles accepted directory %q", dir)
		}
		if _, statErr := os.Stat(filepath.Join(tmp, "argv")); !os.IsNotExist(statErr) {
			t.Fatalf("restic was invoked for invalid directory %q", dir)
		}
	}
}

func TestResticListFilesEmpty(t *testing.T) {
	dir := t.TempDir()
	// Only the snapshot object line: no entries of the directory.
	bin := writeFakeResticJSON(t, dir, "0",
		`{"snapshot_id":"aaaaaaaaaaaaaaaa"}`+"\n", "")
	r := backup.Restic{Bin: bin}

	got, err := r.ListFiles(context.Background(), testRepo(), "aaaaaaaa", "/data/app")
	if err != nil {
		t.Fatalf("ListFiles: %v", err)
	}
	if got == nil {
		t.Fatal("ListFiles returned nil, want empty slice")
	}
	if len(got) != 0 {
		t.Fatalf("got %d entries, want 0", len(got))
	}
}

func TestResticListFilesFailureScrubsSecrets(t *testing.T) {
	dir := t.TempDir()
	// Simulate restic echoing the password back in its error output.
	bin := writeFakeResticJSON(t, dir, "1", "", "Fatal: wrong password or no key found (was: "+testPassword+")")
	r := backup.Restic{Bin: bin}

	_, err := r.ListFiles(context.Background(), testRepo(), "aaaaaaaa", "/data/app")
	if err == nil {
		t.Fatal("expected error from ListFiles")
	}
	msg := err.Error()
	assertNoSecrets(t, "ListFiles error", msg)
	if !strings.Contains(msg, "[redacted]") {
		t.Fatalf("ListFiles error not scrubbed: %s", msg)
	}
	if !strings.HasPrefix(msg, "restic ls: ") {
		t.Fatalf("ListFiles error does not name the command: %s", msg)
	}
}

func TestResticListFilesBadJSONLine(t *testing.T) {
	dir := t.TempDir()
	stdout := `{"snapshot_id":"aaaaaaaaaaaaaaaa"}` + "\n" + "not json\n"
	bin := writeFakeResticJSON(t, dir, "0", stdout, "")
	r := backup.Restic{Bin: bin}

	_, err := r.ListFiles(context.Background(), testRepo(), "aaaaaaaa", "/data/app")
	if err == nil {
		t.Fatal("expected error from ListFiles on bad JSON line")
	}
	if !strings.Contains(err.Error(), "parse restic ls output") {
		t.Fatalf("error does not report a parse failure: %v", err)
	}
}

func TestResticListFilesTimeoutWrapsContextError(t *testing.T) {
	dir := t.TempDir()
	script := "#!/bin/sh\nprintf '%s\\n' \"loading keys...\" >&2\nexec sleep 5\n"
	bin := filepath.Join(dir, "restic")
	if err := os.WriteFile(bin, []byte(script), 0755); err != nil {
		t.Fatalf("write fake restic: %v", err)
	}
	r := backup.Restic{Bin: bin}

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	_, err := r.ListFiles(ctx, testRepo(), "aaaaaaaa", "/data/app")
	if err == nil {
		t.Fatal("expected error from ListFiles")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error does not wrap context.DeadlineExceeded: %v", err)
	}
	if !strings.HasPrefix(err.Error(), "restic ls: ") {
		t.Fatalf("error does not name the command: %v", err)
	}
	if !strings.Contains(err.Error(), "loading keys") {
		t.Fatalf("error missing the stderr tail: %v", err)
	}
}
