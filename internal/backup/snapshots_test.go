package backup_test

import (
	"context"
	"errors"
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
