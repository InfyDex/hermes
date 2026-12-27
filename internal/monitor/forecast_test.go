package monitor

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hermes-scheduler/hermes/internal/backup"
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
		"steady growth":     {[]uint64{100, 150, 200, 250, 300, 350, 400, 450}, Warn},
		"growing slow":      {[]uint64{100, 101, 102, 103, 104, 105, 106, 107}, OK},
		"flat":              {[]uint64{500, 500, 500, 500, 500, 500, 500, 500}, OK},
		"shrinking":         {[]uint64{800, 700, 600, 500, 400, 300, 200, 100}, OK},
		"burst then flat":   {[]uint64{100, 700, 700, 700, 700, 700, 700, 700}, OK},
		"bursts on 3 days":  {[]uint64{100, 300, 300, 500, 500, 700, 700, 700, 700}, OK},
		"under seven days":  {[]uint64{100, 200, 300, 400, 500, 600, 700}, ""},
		"two days of burst": {[]uint64{100, 500, 900}, ""},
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

func TestForecastMessage(t *testing.T) {
	results := forecastDays(t, 100, 150, 200, 250, 300, 350, 400, 450)
	want := "The disk is estimated to be full in 11 days (warning below 30). " +
		"It grows about " + backup.FormatBytes(50) + " per day, based on 7 days of history."
	if len(results) != 1 || results[0].Message != want {
		t.Errorf("results = %+v, want %q", results, want)
	}
}

func TestSampleTrendUsesOneSamplePerDay(t *testing.T) {
	start := time.Unix(1_700_000_000, 0)
	var samples []models.DiskSample
	// Every 6 hours for 8 days, 10 bytes more each time, with extra
	// samples taken by "Run now".
	for i := range 33 {
		at := start.Add(time.Duration(i) * 6 * time.Hour)
		samples = append(samples,
			models.DiskSample{TakenAt: at, Used: uint64(10 * i)},
			models.DiskSample{TakenAt: at.Add(time.Minute), Used: uint64(10 * i)})
	}
	got, ok := sampleTrend(samples)
	if !ok || got.days != 8 || got.perDay < 39 || got.perDay > 41 {
		t.Errorf("trend = %+v, %v", got, ok)
	}
	// A week spanned by too few samples is not enough.
	if got, ok := sampleTrend([]models.DiskSample{samples[0], samples[len(samples)-1]}); ok {
		t.Errorf("two samples: trend = %+v", got)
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
	// The initial full backup is a burst that must not count.
	addRun(t, db, plan.ID, now.Add(-7*24*time.Hour-time.Hour), models.BackupRunStatusOK, 100_000)
	for i := 1; i <= 6; i++ {
		addRun(t, db, plan.ID, now.Add(-time.Duration(i)*24*time.Hour+time.Hour), models.BackupRunStatusOK, 100)
	}
	results, err := check.Run(context.Background())
	if err != nil || len(results) != 1 || results[0].Level != Warn ||
		!strings.Contains(results[0].Message, "7 days of history") {
		t.Fatalf("results = %+v, %v", results, err)
	}
}

func TestForecastIgnoresShortBackupHistory(t *testing.T) {
	db := newDB(t)
	dir := t.TempDir()
	plan := addPlan(t, db, "p", addDestination(t, db, "local", dir), true)
	now := time.Now().UTC()
	for i := range 3 {
		addRun(t, db, plan.ID, now.Add(-time.Duration(i)*24*time.Hour), models.BackupRunStatusOK, 100_000)
	}
	results, err := DiskForecast{
		Store: db,
		Paths: []string{dir},
		Now:   func() time.Time { return now },
		Usage: func(string) (DiskUsage, error) { return DiskUsage{Used: 500, Avail: 500}, nil },
	}.Run(context.Background())
	if err != nil || len(results) != 0 {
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
