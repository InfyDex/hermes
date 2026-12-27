package monitor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/models"
)

// Forecast defaults.
const (
	DefaultForecastWarnDays = 30
	DefaultForecastWindow   = 14 * 24 * time.Hour
	// Nothing is forecast from a shorter history.
	forecastMinSpan = 7 * 24 * time.Hour
	// The median of fewer daily changes would follow a single burst.
	forecastMinDeltas = 3
	// Samples this far apart count as different days; less than 24h so
	// that a scheduled run that starts a little early still counts.
	forecastDayGap = 23 * time.Hour
)

// ForecastStore is the data DiskForecast reads and writes.
type ForecastStore interface {
	AddDiskSample(models.DiskSample) error
	ListDiskSamples(path string, since time.Time) ([]models.DiskSample, error)
	DeleteDiskSamplesBefore(cutoff time.Time) error
	ListBackupPlans() ([]models.BackupPlan, error)
	ListBackupRuns(planID int64, limit int) ([]models.BackupRun, error)
	GetBackupDestination(id int64) (*models.BackupDestination, error)
}

// DiskForecast estimates when the filesystems holding Paths are full.
// Each run stores a usage sample per path, and the growth is the median
// daily change of the samples within Window, so that one-off bursts such
// as an image build do not count. Until the samples span a week, the
// bytes added by backups into local destinations on the same filesystem
// are used instead, in the same way. Without a week of either, nothing
// is reported.
type DiskForecast struct {
	Store    ForecastStore
	Paths    []string      // absolute
	WarnDays int           // 0 means DefaultForecastWarnDays
	Window   time.Duration // 0 means DefaultForecastWindow
	Now      func() time.Time
	Usage    func(path string) (DiskUsage, error) // nil means StatDisk
}

// Run implements Check. A path that cannot be read is left to Disk.
func (c DiskForecast) Run(context.Context) ([]Result, error) {
	now := time.Now()
	if c.Now != nil {
		now = c.Now()
	}
	warnDays, window, stat := c.WarnDays, c.Window, c.Usage
	if warnDays <= 0 {
		warnDays = DefaultForecastWarnDays
	}
	if window <= 0 {
		window = DefaultForecastWindow
	}
	if stat == nil {
		stat = StatDisk
	}
	since := now.Add(-window)
	if err := c.Store.DeleteDiskSamplesBefore(since); err != nil {
		return nil, fmt.Errorf("monitor: delete old disk samples: %w", err)
	}

	var results []Result
	var errs []error
	for _, p := range c.Paths {
		p = filepath.Clean(p)
		usage, err := stat(p)
		if err != nil {
			continue
		}
		if err := c.Store.AddDiskSample(models.DiskSample{Path: p, TakenAt: now, Used: usage.Used, Avail: usage.Avail}); err != nil {
			errs = append(errs, fmt.Errorf("monitor: add disk sample: %w", err))
			continue
		}
		t, ok, err := c.growth(p, since, now)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !ok {
			continue
		}
		r := Result{Key: "forecast:" + p, Name: "Disk growth " + p, Level: OK, Message: "The disk usage is not growing."}
		if t.perDay > 0 {
			days := float64(usage.Avail) / t.perDay
			history := fmt.Sprintf("It grows about %s per day, based on %d days of history.",
				backup.FormatBytes(int64(t.perDay)), t.days)
			if days < float64(warnDays) {
				r.Level = Warn
				r.Message = fmt.Sprintf("The disk is estimated to be full in %.0f days (warning below %d). %s", days, warnDays, history)
			} else {
				r.Message = fmt.Sprintf("The disk is not expected to be full within %d days. %s", warnDays, history)
			}
		}
		results = append(results, r)
	}
	return results, errors.Join(errs...)
}

// trend is the growth of a filesystem and the history it is based on.
type trend struct {
	perDay float64 // bytes
	days   int
}

// growth returns the trend of the filesystem of path, and false if there
// is not enough data to tell.
func (c DiskForecast) growth(path string, since, now time.Time) (trend, bool, error) {
	samples, err := c.Store.ListDiskSamples(path, since)
	if err != nil {
		return trend{}, false, fmt.Errorf("monitor: list disk samples: %w", err)
	}
	if t, ok := sampleTrend(samples); ok {
		return t, true, nil
	}
	return c.backupGrowth(path, since, now)
}

// sampleTrend is the median change per day between daily samples. The
// samples are ordered oldest first.
func sampleTrend(samples []models.DiskSample) (trend, bool) {
	if len(samples) == 0 {
		return trend{}, false
	}
	last := samples[len(samples)-1]
	span := last.TakenAt.Sub(samples[0].TakenAt)
	if span < forecastMinSpan {
		return trend{}, false
	}
	var deltas []float64
	next := last
	for i := len(samples) - 2; i >= 0; i-- {
		gap := next.TakenAt.Sub(samples[i].TakenAt)
		if gap < forecastDayGap {
			continue
		}
		deltas = append(deltas, (float64(next.Used)-float64(samples[i].Used))/(gap.Hours()/24))
		next = samples[i]
	}
	if len(deltas) < forecastMinDeltas {
		return trend{}, false
	}
	return trend{perDay: median(deltas), days: int(span / (24 * time.Hour))}, true
}

// median sorts values, which must not be empty.
func median(values []float64) float64 {
	slices.Sort(values)
	n := len(values)
	return (values[(n-1)/2] + values[n/2]) / 2
}

// backupGrowth is the median of the bytes added per day, days without a
// run included, by the successful runs into local destinations on the
// filesystem of path.
func (c DiskForecast) backupGrowth(path string, since, now time.Time) (trend, bool, error) {
	device, ok := deviceOf(path)
	if !ok {
		return trend{}, false, nil
	}
	plans, err := c.Store.ListBackupPlans()
	if err != nil {
		return trend{}, false, fmt.Errorf("monitor: list backup plans: %w", err)
	}
	added := map[int]int64{} // by age in days
	var span time.Duration
	for _, p := range plans {
		dest, err := c.Store.GetBackupDestination(p.DestinationID)
		if err != nil {
			return trend{}, false, fmt.Errorf("monitor: get backup destination: %w", err)
		}
		if dest == nil || dest.Type != "local" {
			continue
		}
		if d, ok := deviceOf(dest.Location); !ok || d != device {
			continue
		}
		runs, err := c.Store.ListBackupRuns(p.ID, 0)
		if err != nil {
			return trend{}, false, fmt.Errorf("monitor: list backup runs: %w", err)
		}
		for _, run := range runs {
			if run.Status != models.BackupRunStatusOK || run.StartedAt.Before(since) {
				continue
			}
			age := now.Sub(run.StartedAt)
			added[int(age/(24*time.Hour))] += run.BytesAdded
			span = max(span, age)
		}
	}
	if span < forecastMinSpan {
		return trend{}, false, nil
	}
	// The oldest, partial day is left out: it usually holds the initial
	// full backup.
	daily := make([]float64, int(span/(24*time.Hour)))
	for i := range daily {
		daily[i] = float64(added[i])
	}
	return trend{perDay: median(daily), days: len(daily)}, true, nil
}

func deviceOf(path string) (uint64, bool) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return uint64(st.Dev), true
}
