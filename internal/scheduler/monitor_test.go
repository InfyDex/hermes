package scheduler

import (
	"sync/atomic"
	"testing"
	"time"
)

func TestAddMonitor(t *testing.T) {
	s := New(nil, nil)
	entries := func() int { return len(s.cron.Entries()) }

	if err := s.AddMonitor("disk", "0 0 * * * *", true, func() {}); err != nil || entries() != 1 {
		t.Fatalf("schedule: %v, %d entries", err, entries())
	}
	if err := s.AddMonitor("disk", "0 30 * * * *", true, func() {}); err != nil || entries() != 1 {
		t.Fatalf("reschedule: %v, %d entries", err, entries())
	}
	if err := s.AddMonitor("disk", "0 30 * * * *", false, func() {}); err != nil || entries() != 0 {
		t.Fatalf("disabled: %v, %d entries", err, entries())
	}
	for _, bad := range []string{"", "* * * * *", "nope"} {
		if err := s.AddMonitor("disk", bad, true, func() {}); err == nil || entries() != 0 {
			t.Errorf("cron %q: %v, %d entries", bad, err, entries())
		}
	}
	if err := s.AddMonitor("disk", "0 0 * * * *", true, func() {}); err != nil {
		t.Fatal(err)
	}
	s.RemoveMonitor("disk")
	s.RemoveMonitor("unknown")
	if entries() != 0 {
		t.Errorf("remove: %d entries", entries())
	}
}

func TestAddMonitorSkipsOverlap(t *testing.T) {
	s := New(nil, nil)
	var calls atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	if err := s.AddMonitor("slow", "@hourly", true, func() {
		calls.Add(1)
		started <- struct{}{}
		<-release
	}); err != nil {
		t.Fatal(err)
	}
	job := s.cron.Entries()[0].WrappedJob
	done := make(chan struct{})
	go func() { job.Run(); close(done) }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("not started")
	}
	job.Run() // returns at once
	close(release)
	<-done
	if calls.Load() != 1 {
		t.Errorf("calls = %d", calls.Load())
	}
}
