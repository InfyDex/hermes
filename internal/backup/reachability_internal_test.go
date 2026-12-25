package backup

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRetryLogRateLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "run.log")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	now := time.Now()
	l := newRetryLog(file, Repo{Password: "hunter2"})
	l.now = func() time.Time { return now }

	l.line("first hunter2")
	l.line("second")
	now = now.Add(retryLogInterval)
	l.line("third")
	l.flush()

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	log := string(data)
	if strings.Contains(log, "hunter2") || strings.Contains(log, "second") ||
		!strings.Contains(log, "restic: first [redacted]") ||
		!strings.Contains(log, "restic (1 similar messages not shown): third") ||
		strings.Count(log, "\n") != 2 {
		t.Fatalf("log:\n%s", log)
	}
}

func TestRetryLineWriter(t *testing.T) {
	var got []string
	w := newRetryLineWriter(func(line string) { got = append(got, line) })
	for _, chunk := range []string{"noise\nLoad() returned error, ", "retrying after 1s: x\n{\"message_type\":\"summary\"}\n"} {
		if _, err := w.Write([]byte(chunk)); err != nil {
			t.Fatal(err)
		}
	}
	if len(got) != 1 || got[0] != "Load() returned error, retrying after 1s: x" {
		t.Fatalf("got %q", got)
	}
}
