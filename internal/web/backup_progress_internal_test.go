package web

import (
	"testing"

	"github.com/hermes-scheduler/hermes/internal/backup"
)

func TestFormatETA(t *testing.T) {
	for seconds, want := range map[int64]string{
		-1: "0s", 0: "0s", 59: "59s", 61: "1m 1s", 3700: "1h 1m",
		86400: "1d 0h", 10*86400 + 5*3600 + 59: "10d 5h",
	} {
		if got := formatETA(seconds); got != want {
			t.Errorf("formatETA(%d) = %q, want %q", seconds, got, want)
		}
	}
}

func TestDescribeProgressUnknowns(t *testing.T) {
	scanning := describeProgress(backup.Progress{Phase: backup.PhaseBackup})
	if scanning.Label != "backup" || scanning.Percent != nil || scanning.ETA != "" || scanning.Speed != "" {
		t.Fatalf("no status yet = %+v", scanning)
	}
	// Counters left over from the backup say nothing about retention.
	after := describeProgress(backup.Progress{
		Phase: backup.PhaseRetention, Step: "applying retention", Percent: 100, BytesTotal: 10,
	})
	if after.Copying || after.Percent != nil {
		t.Fatalf("retention = %+v", after)
	}
	if got := describeProgress(backup.Progress{Phase: backup.PhaseBackup, Speed: 2048}).Speed; got != "2.0 KiB/s" {
		t.Fatalf("speed = %q", got)
	}
}
