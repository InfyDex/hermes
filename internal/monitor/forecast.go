package monitor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/hermes-scheduler/hermes/internal/models"
)

// Forecast defaults.
const (
	DefaultForecastWarnDays = 30
	DefaultForecastWindow   = 30 * 24 * time.Hour
	// A trend needs this many points spread over at least this long.
	forecastMinPoints = 3
	forecastMinSpan   = 24 * time.Hour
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
// Each run stores a usage sample per path, and the growth is the trend
// of the samples within Window. Until there are enough samples, the
// bytes added by backups into local destinations on the same filesystem
// are used instead. Without either, nothing is reported.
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
		perDay, ok, err := c.growth(p, since, now)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !ok {
			continue
		}
		r := Result{Key: "forecast:" + p, Name: "Disk growth " + p, Level: OK, Message: "The disk usage is not growing."}
		if perDay > 0 {
			days := float64(usage.Avail) / perDay
			if days < float64(warnDays) {
				r.Level = Warn
				r.Message = fmt.Sprintf("The disk is estimated to be full in %.0f days (warning below %d).", days, warnDays)
			} else {
				r.Message = fmt.Sprintf("The disk is not expected to be full within %d days.", warnDays)
			}
		}
		results = append(results, r)
	}
	return results, errors.Join(errs...)
}

// growth returns the bytes per day by which the filesystem of path
// grows, and false if there is not enough data to tell.
func (c DiskForecast) growth(path string, since, now time.Time) (float64, bool, error) {
	samples, err := c.Store.ListDiskSamples(path, since)
	if err != nil {
		return 0, false, fmt.Errorf("monitor: list disk samples: %w", err)
	}
	if len(samples) >= forecastMinPoints && samples[len(samples)-1].TakenAt.Sub(samples[0].TakenAt) >= forecastMinSpan {
		return slopePerDay(samples), true, nil
	}
	return c.backupGrowth(path, since, now)
}

// slopePerDay is the least squares slope of the used bytes over time.
// The samples must not all be taken at the same moment.
func slopePerDay(samples []models.DiskSample) float64 {
	n := float64(len(samples))
	var sumX, sumY, sumXY, sumXX float64
	for _, s := range samples {
		x := s.TakenAt.Sub(samples[0].TakenAt).Hours() / 24
		y := float64(s.Used) - float64(samples[0].Used)
		sumX, sumY, sumXY, sumXX = sumX+x, sumY+y, sumXY+x*y, sumXX+x*x
	}
	return (n*sumXY - sumX*sumY) / (n*sumXX - sumX*sumX)
}

// backupGrowth averages, per day since the first of them, the bytes
// added by the recent successful runs into local destinations on the
// filesystem of path.
func (c DiskForecast) backupGrowth(path string, since, now time.Time) (float64, bool, error) {
	device, ok := deviceOf(path)
	if !ok {
		return 0, false, nil
	}
	plans, err := c.Store.ListBackupPlans()
	if err != nil {
		return 0, false, fmt.Errorf("monitor: list backup plans: %w", err)
	}
	var count int
	var added float64
	first := now
	for _, p := range plans {
		dest, err := c.Store.GetBackupDestination(p.DestinationID)
		if err != nil {
			return 0, false, fmt.Errorf("monitor: get backup destination: %w", err)
		}
		if dest == nil || dest.Type != "local" {
			continue
		}
		if d, ok := deviceOf(dest.Location); !ok || d != device {
			continue
		}
		runs, err := c.Store.ListBackupRuns(p.ID, 0)
		if err != nil {
			return 0, false, fmt.Errorf("monitor: list backup runs: %w", err)
		}
		for _, run := range runs {
			if run.Status != models.BackupRunStatusOK || run.StartedAt.Before(since) {
				continue
			}
			count++
			added += float64(run.BytesAdded)
			if run.StartedAt.Before(first) {
				first = run.StartedAt
			}
		}
	}
	span := now.Sub(first)
	if count < forecastMinPoints || span < forecastMinSpan {
		return 0, false, nil
	}
	return added / (span.Hours() / 24), true, nil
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
