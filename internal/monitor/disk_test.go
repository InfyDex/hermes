package monitor

import (
	"context"
	"path/filepath"
	"testing"
)

func TestDiskLevels(t *testing.T) {
	dir := t.TempDir()
	usage, err := StatDisk(dir)
	if err != nil {
		t.Fatal(err)
	}
	// Thresholds are chosen around the real usage of the temp filesystem,
	// which can shift slightly between calls.
	percent := int(usage.Percent())
	if percent < 3 || percent > 96 {
		t.Skipf("filesystem %d%% used", percent)
	}
	cases := []struct {
		warn, crit int
		want       Level
	}{
		{percent + 2, percent + 3, OK},
		{percent - 2, percent + 3, Warn},
		{percent - 2, percent - 1, Crit},
	}
	for _, c := range cases {
		results, err := Disk{Paths: []string{dir}, WarnPercent: c.warn, CritPercent: c.crit}.Run(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(results) != 1 || results[0].Level != c.want || results[0].Key != "disk:"+dir {
			t.Errorf("warn %d crit %d: results = %+v, want %s", c.warn, c.crit, results, c.want)
		}
	}
}

func TestDiskMissingPath(t *testing.T) {
	dir := t.TempDir()
	results, err := Disk{Paths: []string{filepath.Join(dir, "gone"), dir}}.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 2 || results[0].Level != Warn {
		t.Fatalf("results = %+v", results)
	}
}

func TestDiskBadConfig(t *testing.T) {
	for _, d := range []Disk{
		{Paths: []string{"relative"}},
		{WarnPercent: 95},
		{WarnPercent: 50, CritPercent: 50},
		{WarnPercent: -1},
		{CritPercent: 101},
	} {
		if _, err := d.Run(context.Background()); err == nil {
			t.Errorf("%+v: no error", d)
		}
	}
	if err := (Disk{}).Validate(); err != nil {
		t.Errorf("defaults: %v", err)
	}
}

func TestDiskPercent(t *testing.T) {
	if got := (DiskUsage{}).Percent(); got != 0 {
		t.Errorf("empty = %v", got)
	}
	if got := (DiskUsage{Used: 3, Avail: 1}).Percent(); got != 75 {
		t.Errorf("percent = %v", got)
	}
}
