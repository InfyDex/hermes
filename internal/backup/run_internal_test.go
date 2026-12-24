package backup

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuildBackupArgs(t *testing.T) {
	cases := []struct {
		name    string
		sources []string
		exclude []string
		up      int64
		down    int64
		want    []string
	}{
		{
			name:    "sources only",
			sources: []string{"/srv/data"},
			want:    []string{"backup", "--json", "/srv/data"},
		},
		{
			name:    "excludes and limits",
			sources: []string{"/srv/data", "/etc"},
			exclude: []string{"*.log", "/tmp/*"},
			up:      512,
			down:    2048,
			want: []string{"backup", "--json", "--exclude", "*.log", "--exclude", "/tmp/*",
				"--limit-upload", "512", "--limit-download", "2048", "/srv/data", "/etc"},
		},
		{
			name:    "zero and negative limits are left to restic",
			sources: []string{"/srv"},
			up:      0,
			down:    -1,
			want:    []string{"backup", "--json", "/srv"},
		},
		{
			name:    "no sources",
			exclude: []string{"*.log"},
			up:      10,
			want:    []string{"backup", "--json", "--exclude", "*.log", "--limit-upload", "10"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := buildBackupArgs(tc.sources, tc.exclude, tc.up, tc.down)
			if strings.Join(got, "\x00") != strings.Join(tc.want, "\x00") {
				t.Errorf("args = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestParseResticSummary(t *testing.T) {
	const summary = `{"message_type":"summary","snapshot_id":"ab12cd34","files_new":3,` +
		`"files_changed":1,"data_added":1024,"total_bytes_processed":204800}`

	t.Run("summary line", func(t *testing.T) {
		stats, ok := parseResticSummary([]byte(summary + "\n"))
		if !ok {
			t.Fatal("no summary found")
		}
		want := BackupStats{SnapshotID: "ab12cd34", FilesNew: 3, FilesChanged: 1, BytesAdded: 1024, BytesTotal: 204800}
		if stats != want {
			t.Errorf("stats = %+v, want %+v", stats, want)
		}
	})

	t.Run("other messages and junk are skipped", func(t *testing.T) {
		out := "not json at all\n" +
			`{"message_type":"status","seconds_per_file":0.1}` + "\n" +
			"{broken json\n" +
			"\n" +
			summary + "\n"
		stats, ok := parseResticSummary([]byte(out))
		if !ok {
			t.Fatal("no summary found")
		}
		if stats.SnapshotID != "ab12cd34" {
			t.Errorf("stats = %+v, want the summary's", stats)
		}
	})

	t.Run("no summary", func(t *testing.T) {
		for _, out := range []string{"", "opening repo\n", `{"message_type":"status"}`} {
			if stats, ok := parseResticSummary([]byte(out)); ok || stats != (BackupStats{}) {
				t.Errorf("parseResticSummary(%q) = %+v, %v; want zero stats, false", out, stats, ok)
			}
		}
	})

	t.Run("last summary wins", func(t *testing.T) {
		out := summary + "\n" +
			`{"message_type":"summary","snapshot_id":"ff","files_new":9,"total_bytes_processed":7}` + "\n"
		stats, ok := parseResticSummary([]byte(out))
		if !ok {
			t.Fatal("no summary found")
		}
		if stats.SnapshotID != "ff" || stats.FilesNew != 9 || stats.BytesTotal != 7 {
			t.Errorf("stats = %+v, want the last summary", stats)
		}
	})

	t.Run("line longer than the scanner buffer does not panic", func(t *testing.T) {
		long := strings.Repeat("x", summaryScanBuffer+10)
		if _, ok := parseResticSummary([]byte(long + "\n" + summary)); ok {
			t.Error("a truncated read must not report a summary")
		}
	})
}

func TestRunLocks(t *testing.T) {
	var s Service
	if !s.acquireRun(7) {
		t.Fatal("first acquire failed")
	}
	if s.acquireRun(7) {
		t.Error("second acquire of the same plan succeeded")
	}
	if !s.acquireRun(8) {
		t.Error("acquire of another plan failed")
	}
	s.releaseRun(7)
	if !s.acquireRun(7) {
		t.Error("plan 7 is still locked after release")
	}
	s.releaseRun(7)
	s.releaseRun(7)
	if s.acquireRun(7) != true {
		t.Error("double release broke the guard")
	}
}

func TestLogRunLine(t *testing.T) {
	t.Run("nil file is a no-op", func(t *testing.T) {
		logRunLine(nil, "should not panic %d", 1)
	})

	t.Run("writes a timestamped line", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "backup-1-1.log")
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			t.Fatalf("open log: %v", err)
		}
		logRunLine(f, "run ok: %d files", 3)
		logRunLine(f, "plain")
		if err := f.Close(); err != nil {
			t.Fatalf("close log: %v", err)
		}
		text := readFileForTest(t, path)
		lines := strings.Split(strings.TrimSpace(text), "\n")
		if len(lines) != 2 {
			t.Fatalf("log has %d lines, want 2:\n%s", len(lines), text)
		}
		if !strings.HasSuffix(lines[0], " run ok: 3 files") {
			t.Errorf("line = %q, want a timestamp and the message", lines[0])
		}
		if len(lines[0]) <= len(" run ok: 3 files") {
			t.Errorf("line %q carries no timestamp", lines[0])
		}
		if !strings.HasSuffix(lines[1], " plain") {
			t.Errorf("line = %q, want the second message", lines[1])
		}
	})
}

func TestWriteResticOutputScrubsSecrets(t *testing.T) {
	path := filepath.Join(t.TempDir(), "run.log")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("open log: %v", err)
	}
	repo := Repo{Password: "hunter2", AccessKey: "ak-value", SecretKey: "sk-value"}
	writeResticOutput(f, []byte("opening repo with hunter2 and sk-value\n"), repo)
	writeResticOutput(f, nil, repo)
	if err := f.Close(); err != nil {
		t.Fatalf("close log: %v", err)
	}
	text := readFileForTest(t, path)
	for _, secret := range []string{"hunter2", "sk-value"} {
		if strings.Contains(text, secret) {
			t.Errorf("log leaks %q:\n%s", secret, text)
		}
	}
	if !strings.Contains(text, "[redacted]") {
		t.Errorf("log does not carry the redaction marker:\n%s", text)
	}
	if strings.Count(strings.TrimSpace(text), "\n") != 1 {
		t.Errorf("empty stderr wrote a line:\n%s", text)
	}
}

func readFileForTest(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}
