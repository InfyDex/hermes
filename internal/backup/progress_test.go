package backup

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// Lines captured from restic 0.20.0 `backup --json`.
const (
	sampleStatus      = `{"message_type":"status","seconds_elapsed":1,"seconds_remaining":1,"percent_done":0.49121367931365967,"total_files":40,"files_done":18,"total_bytes":167772160,"bytes_done":82411980,"current_files":["/tmp/src/f26","/tmp/src/f27"]}`
	sampleStatusNoETA = `{"message_type":"status","percent_done":0.3071949326134332,"total_files":3,"total_bytes":83886081,"bytes_done":25769379,"error_count":1,"current_files":["/tmp/src/big","/tmp/src/big2"]}`
	sampleSummary     = `{"message_type":"summary","files_new":2,"files_changed":0,"files_unmodified":0,"dirs_new":4,"dirs_changed":0,"dirs_unmodified":0,"data_blobs":51,"tree_blobs":5,"data_added":83891636,"data_added_packed":83895819,"total_files_processed":2,"total_bytes_processed":83886080,"total_duration":2.845320031,"backup_start":"2026-12-25T10:18:44.308571747Z","backup_end":"2026-12-25T10:18:47.153891763Z","snapshot_id":"df9abc07e74f08f3be85b78ed8a0255d09d08ea7e94d7ba2a201e124486d9ccd"}`
	sampleError       = `{"message_type":"error","error":{"message":"open /tmp/src/locked: permission denied"},"during":"archival","item":"/tmp/src/locked"}`
	sampleExitError   = `{"message_type":"exit_error","code":3,"message":"Warning: at least one source file could not be read"}`
	samplePlain       = `/tmp/nope does not exist, skipping`
)

// feed writes the lines to a stream in small chunks, so lines are split
// across writes, and flushes it.
func feed(s *resticStream, input string) {
	for len(input) > 0 {
		n := min(7, len(input))
		_, _ = s.Write([]byte(input[:n]))
		input = input[n:]
	}
	s.flush()
}

func TestResticStreamRealSamples(t *testing.T) {
	var statuses []ResticStatus
	s := &resticStream{onStatus: func(st ResticStatus) { statuses = append(statuses, st) }}
	// The last line has no newline.
	feed(s, strings.Join([]string{samplePlain, sampleStatusNoETA, "", sampleError,
		sampleStatus, sampleSummary, sampleExitError}, "\n"))

	if len(statuses) != 2 {
		t.Fatalf("got %d statuses, want 2", len(statuses))
	}
	first, second := statuses[0], statuses[1]
	if first.SecondsRemaining != nil || first.FilesDone != 0 || first.TotalBytes != 83886081 || first.BytesDone != 25769379 {
		t.Errorf("first status = %+v", first)
	}
	if second.SecondsRemaining == nil || *second.SecondsRemaining != 1 || second.FilesDone != 18 ||
		second.TotalFiles != 40 || len(second.CurrentFiles) != 2 {
		t.Errorf("second status = %+v", second)
	}
	wantText := samplePlain + "\n" +
		"error: open /tmp/src/locked: permission denied\n" +
		"restic exit code 3: Warning: at least one source file could not be read\n"
	if got := s.text.String(); got != wantText {
		t.Errorf("text = %q, want %q", got, wantText)
	}
	stats, ok := parseResticSummary(s.summary.Bytes())
	if !ok || stats.FilesNew != 2 || stats.BytesTotal != 83886080 || !strings.HasPrefix(stats.SnapshotID, "df9abc07") {
		t.Errorf("stats = %+v, %v", stats, ok)
	}
}

func TestResticStreamOtherLines(t *testing.T) {
	s := &resticStream{}
	feed(s, strings.Join([]string{
		sampleStatus, // no onStatus: dropped
		`{"message_type":"verbose_status","action":"new","item":"/a"}`,
		`{"message_type":"error","error":{"message":"denied"},"item":"/b"}`,
		`{"message_type":"something_new"}`,
		`{broken`,
		`{"message_type":"status","current_files":["` + strings.Repeat("x", maxResticLine) + `"]}`,
		strings.Repeat("y", maxResticLine+100),
		"after",
	}, "\n"))

	lines := strings.Split(strings.TrimSpace(s.text.String()), "\n")
	long := strings.Repeat("y", maxResticLine) + " [line truncated]"
	want := []string{"error: /b: denied", `{"message_type":"something_new"}`, "{broken", long, "after"}
	if !slices.Equal(lines, want) {
		t.Errorf("got %d lines: %.300q", len(lines), lines)
	}
}

func TestTracker(t *testing.T) {
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	tr := NewTracker()
	tr.now = func() time.Time { return clock }
	tr.Start(2, 7, PhaseBackup)
	tr.Start(1, 6, PhasePreSteps)

	eta := int64(9)
	update := func(after time.Duration, done int64) Progress {
		clock = clock.Add(after)
		tr.Update(2, ResticStatus{PercentDone: 0.5, BytesDone: done, TotalBytes: 1000,
			FilesDone: 1, TotalFiles: 2, SecondsRemaining: &eta, CurrentFiles: []string{"/a"}})
		p, ok := tr.Get(2)
		if !ok {
			t.Fatal("run 2 not tracked")
		}
		return p
	}
	if p := update(time.Second, 100); p.Speed != 0 || p.Percent != 50 || *p.ETASeconds != 9 || p.PlanID != 7 {
		t.Errorf("first update = %+v", p)
	}
	if p := update(2*time.Second, 300); p.Speed != 100 || p.BytesTotal != 1000 || p.FilesTotal != 2 {
		t.Errorf("second update = %+v", p)
	}
	// Samples older than the window no longer count.
	update(20*time.Second, 300)
	p := update(5*time.Second, 800)
	if p.Speed != 100 || !p.UpdatedAt.Equal(clock) || !p.StartedAt.Before(clock) {
		t.Errorf("windowed update = %+v", p)
	}

	// Get returns a copy.
	p.CurrentFiles[0] = "changed"
	*p.ETASeconds = 1
	if again, _ := tr.Get(2); again.CurrentFiles[0] != "/a" || *again.ETASeconds != 9 {
		t.Errorf("tracker state was shared: %+v", again)
	}

	tr.SetPhase(2, PhaseRetention, "applying retention")
	p, _ = tr.Get(2)
	if p.Phase != PhaseRetention || p.Step != "applying retention" || p.Speed != 0 ||
		p.ETASeconds != nil || len(p.CurrentFiles) != 0 || p.BytesDone != 800 {
		t.Errorf("after SetPhase = %+v", p)
	}

	if list := tr.List(); len(list) != 2 || list[0].RunID != 1 || list[1].RunID != 2 {
		t.Errorf("list = %+v", list)
	}
	tr.Finish(2)
	if _, ok := tr.Get(2); ok {
		t.Error("finished run still tracked")
	}
	tr.Update(2, ResticStatus{})
	tr.SetPhase(2, PhaseBackup, "")
	if len(tr.List()) != 1 {
		t.Error("updates must not revive a finished run")
	}

	var none *Tracker
	none.Start(1, 1, PhaseBackup)
	none.Update(1, ResticStatus{})
	none.SetPhase(1, PhaseBackup, "")
	none.Finish(1)
	if _, ok := none.Get(1); ok || len(none.List()) != 0 {
		t.Error("a nil Tracker must hold nothing")
	}
}
