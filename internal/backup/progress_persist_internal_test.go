package backup

import (
	"testing"
	"time"
)

func TestTrackerDueThrottles(t *testing.T) {
	tracker := NewTracker()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	tracker.now = func() time.Time { return now }

	if _, ok := tracker.due(1, true); ok {
		t.Error("untracked run is due")
	}
	tracker.Start(1, 2, PhaseBackup)
	steps := []struct {
		after time.Duration
		force bool
		want  bool
	}{
		{0, true, true},
		{time.Second, false, false},
		{28 * time.Second, false, false},
		{time.Second, false, true}, // 30s after the last save
		{time.Second, false, false},
		{0, true, true}, // phase change
		{29 * time.Second, false, false},
		{time.Second, false, true},
	}
	for i, step := range steps {
		now = now.Add(step.after)
		if _, ok := tracker.due(1, step.force); ok != step.want {
			t.Errorf("step %d: due = %v, want %v", i, ok, step.want)
		}
	}

	var none *Tracker
	if _, ok := none.due(1, true); ok {
		t.Error("nil tracker is due")
	}
}
