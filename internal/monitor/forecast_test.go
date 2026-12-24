package monitor

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/hermes-scheduler/hermes/internal/models"
)

// forecastDays runs a forecast once a day, with the used bytes of a
// disk of 1000 bytes taken from used, and returns the last results.
func forecastDays(t *testing.T, used ...uint64) []Result {
	t.Helper()
	db := newDB(t)
	start := time.Unix(1_700_000_000, 0)
	var results []Result
	for i, u := range used {
		var err error
		results, err = DiskForecast{
			Store: db,
			Paths: []string{"/data"},
			Now:   func() time.Time { return start.Add(time.Duration(i) * 24 * time.Hour) },
			Usage: func(string) (DiskUsage, error) { return DiskUsage{Used: u, Avail: 1000 - u}, nil },
		}.Run(context.Background())
		if err != nil {
			t.Fatal(err)
		}
	}
	return results
}

func TestForecast(t *testing.T) {
	cases := map[string]struct {
		used []uint64
		want Level // "" means nothing reported
	}{
		"growing fast": {[]uint64{100, 200, 300}, Warn},
		"growing slow": {[]uint64{100, 101, 102}, OK},
		"flat":         {[]uint64{500, 500, 500}, OK},
		"shrinking":    {[]uint64{500, 400, 300}, OK},
		"too few":      {[]uint64{100, 900}, ""},
	}
	for name, c := range cases {
		results := forecastDays(t, c.used...)
		var got Level
		if len(results) == 1 {
			got = results[0].Level
		}
		if got != c.want {
			t.Errorf("%s: results = %+v, want %q", name, results, c.want)
		}
	}
}

func TestForecastFromBackupRuns(t *testing.T) {
	db := newDB(t)
	dir := t.TempDir()
	plan := addPlan(t, db, "p", addDestination(t, db, "local", dir), true)
	addPlan(t, db, "elsewhere", addDestination(t, db, "gone", filepath.Join(dir, "gone")), true)
	now := time.Now().UTC()
	check := DiskForecast{
		Store: db,
		Paths: []string{dir},
		Now:   func() time.Time { return now },
		Usage: func(string) (DiskUsage, error) { return DiskUsage{Used: 500, Avail: 500}, nil },
	}
	for i := 1; i <= 3; i++ {
		results, err := check.Run(context.Background())
		if err != nil || len(results) != 0 {
			t.Fatalf("with %d runs = %+v, %v", i-1, results, err)
		}
		addRun(t, db, plan.ID, now.Add(-time.Duration(i)*24*time.Hour), models.BackupRunStatusOK, 100)
	}
	results, err := check.Run(context.Background())
	if err != nil || len(results) != 1 || results[0].Level != Warn {
		t.Fatalf("results = %+v, %v", results, err)
	}
}

func TestForecastSkipsUnreadablePathAndReportsStoreErrors(t *testing.T) {
	db := newDB(t)
	results, err := DiskForecast{
		Store: db,
		Paths: []string{"/x"},
		Usage: func(string) (DiskUsage, error) { return DiskUsage{}, errors.New("gone") },
	}.Run(context.Background())
	if err != nil || len(results) != 0 {
		t.Fatalf("results = %+v, %v", results, err)
	}
	db.Close()
	if _, err := (DiskForecast{Store: db}).Run(context.Background()); err == nil {
		t.Error("closed database: no error")
	}
}
