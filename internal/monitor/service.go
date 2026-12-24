package monitor

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/hermes-scheduler/hermes/internal/models"
	"github.com/hermes-scheduler/hermes/internal/scheduler"
)

// maxHours and maxDays bound the age and forecast thresholds.
const (
	maxDays  = 3650
	maxHours = maxDays * 24
)

// ErrUnknownCheck is returned for a check name that does not exist.
var ErrUnknownCheck = errors.New("monitor: unknown check")

// ServiceStore is the data the service and its checks use.
type ServiceStore interface {
	ForecastStore
	GetMonitorSettings(check string) (*models.MonitorSettings, error)
	SaveMonitorSettings(models.MonitorSettings) error
}

// Scheduler runs a function on a cron schedule.
type Scheduler interface {
	AddMonitor(name, cronExpr string, enabled bool, run func()) error
	RemoveMonitor(name string)
}

// Service schedules the monitor checks according to their settings and
// reports what they find to the manager.
type Service struct {
	store   ServiceStore
	manager *Manager
	sched   Scheduler
	dataDir string

	mu   sync.Mutex
	last map[string]LastRun
}

// LastRun is what the latest run of a check found. It is kept in memory
// only, so a check has none until it runs after a restart.
type LastRun struct {
	At      time.Time
	Results []Result
	Error   string // why the check could not be completed, if it could not
}

// LastRun returns the latest run of a check.
func (s *Service) LastRun(check string) (LastRun, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.last[check]
	return r, ok
}

// recorder keeps the results of a check before they are reported.
// Errors of the reporting are left out: they can name alert endpoints.
type recorder struct {
	service *Service
	name    string
	check   Check
}

// Run implements Check.
func (r recorder) Run(ctx context.Context) ([]Result, error) {
	results, err := r.check.Run(ctx)
	last := LastRun{At: time.Now(), Results: results}
	if err != nil {
		last.Error = err.Error()
	}
	r.service.mu.Lock()
	defer r.service.mu.Unlock()
	if r.service.last == nil {
		r.service.last = map[string]LastRun{}
	}
	r.service.last[r.name] = last
	return results, err
}

// NewService returns a Service. dataDir is the directory the disk
// checks watch unless configured otherwise.
func NewService(store ServiceStore, manager *Manager, sched Scheduler, dataDir string) *Service {
	return &Service{store: store, manager: manager, sched: sched, dataDir: dataDir}
}

// Defaults returns the settings of a check that was never configured.
// The drive health check is off because it needs device access.
func (s *Service) Defaults(check string) (models.MonitorSettings, error) {
	d := models.MonitorSettings{Check: check, Enabled: true}
	switch check {
	case models.MonitorBackupAge:
		d.CronExpr = "0 15 * * * *"
		d.MaxAgeHours = int(DefaultBackupMaxAge / time.Hour)
	case models.MonitorDisk:
		d.CronExpr = "0 */15 * * * *"
		d.Paths = []string{s.dataDir}
		d.WarnPercent, d.CritPercent = DefaultDiskWarnPercent, DefaultDiskCritPercent
	case models.MonitorDiskForecast:
		d.CronExpr = "0 30 */6 * * *"
		d.Paths = []string{s.dataDir}
		d.WarnDays = DefaultForecastWarnDays
	case models.MonitorMdstat:
		d.CronExpr = "0 */5 * * * *"
		d.MdstatPath = DefaultMdstatPath
	case models.MonitorSmart:
		d.CronExpr = "0 45 */6 * * *"
		d.Enabled = false
	default:
		return models.MonitorSettings{}, fmt.Errorf("%w: %q", ErrUnknownCheck, check)
	}
	return d, nil
}

// Settings returns the saved settings of a check, or its defaults.
func (s *Service) Settings(check string) (models.MonitorSettings, error) {
	defaults, err := s.Defaults(check)
	if err != nil {
		return defaults, err
	}
	saved, err := s.store.GetMonitorSettings(check)
	if err != nil {
		return models.MonitorSettings{}, fmt.Errorf("monitor: read settings of %s: %w", check, err)
	}
	if saved == nil {
		return defaults, nil
	}
	return *saved, nil
}

// Validate checks the settings of a check, including disabled ones.
func (s *Service) Validate(m models.MonitorSettings) error {
	if !slices.Contains(models.MonitorChecks, m.Check) {
		return fmt.Errorf("%w: %q", ErrUnknownCheck, m.Check)
	}
	if err := scheduler.ValidateCron(m.CronExpr); err != nil {
		return fmt.Errorf("monitor: cron expression: %w", err)
	}
	switch m.Check {
	case models.MonitorBackupAge:
		if m.MaxAgeHours < 0 || m.MaxAgeHours > maxHours {
			return fmt.Errorf("monitor: max age must be 0 to %d hours", maxHours)
		}
		for _, h := range m.PlanMaxAgeHours {
			if h < 0 || h > maxHours {
				return fmt.Errorf("monitor: plan max age must be 0 to %d hours", maxHours)
			}
		}
	case models.MonitorDisk:
		return Disk{Paths: m.Paths, WarnPercent: m.WarnPercent, CritPercent: m.CritPercent}.Validate()
	case models.MonitorDiskForecast:
		if m.WarnDays < 0 || m.WarnDays > maxDays {
			return fmt.Errorf("monitor: warn days must be 0 to %d", maxDays)
		}
		return Disk{Paths: m.Paths}.Validate()
	case models.MonitorMdstat:
		if m.MdstatPath != "" && !filepath.IsAbs(m.MdstatPath) {
			return fmt.Errorf("monitor: mdstat path %q is not absolute", m.MdstatPath)
		}
	case models.MonitorSmart:
		return Smart{Devices: m.Devices}.Validate()
	}
	return nil
}

// Save validates and stores the settings of a check and applies them to
// its schedule.
func (s *Service) Save(m models.MonitorSettings) error {
	if err := s.Validate(m); err != nil {
		return err
	}
	if err := s.store.SaveMonitorSettings(m); err != nil {
		return fmt.Errorf("monitor: save settings of %s: %w", m.Check, err)
	}
	return s.schedule(m)
}

// ScheduleAll schedules the enabled checks. A check that cannot be
// scheduled does not stop the others.
func (s *Service) ScheduleAll() error {
	var errs []error
	for _, check := range models.MonitorChecks {
		m, err := s.Settings(check)
		if err == nil {
			err = s.Validate(m)
		}
		if err != nil {
			s.sched.RemoveMonitor(check)
			errs = append(errs, fmt.Errorf("monitor: schedule %s: %w", check, err))
			continue
		}
		errs = append(errs, s.schedule(m))
	}
	return errors.Join(errs...)
}

func (s *Service) schedule(m models.MonitorSettings) error {
	check := m.Check
	err := s.sched.AddMonitor(check, m.CronExpr, m.Enabled, func() {
		// The settings are read again so that a fire never uses old ones.
		current, err := s.Settings(check)
		if err == nil && current.Enabled {
			err = s.run(context.Background(), current)
		}
		if err != nil {
			log.Printf("Warning: monitor %s: %v", check, err)
		}
	})
	if err != nil {
		return fmt.Errorf("monitor: schedule %s: %w", check, err)
	}
	return nil
}

// RunNow runs a check immediately, also a disabled one.
func (s *Service) RunNow(ctx context.Context, check string) error {
	m, err := s.Settings(check)
	if err != nil {
		return err
	}
	return s.run(ctx, m)
}

func (s *Service) run(ctx context.Context, m models.MonitorSettings) error {
	if err := s.Validate(m); err != nil {
		return err
	}
	return s.manager.Evaluate(ctx, recorder{service: s, name: m.Check, check: s.check(m)})
}

// check builds the Check of validated settings.
func (s *Service) check(m models.MonitorSettings) Check {
	switch m.Check {
	case models.MonitorBackupAge:
		planMaxAge := make(map[int64]time.Duration, len(m.PlanMaxAgeHours))
		for id, h := range m.PlanMaxAgeHours {
			planMaxAge[id] = time.Duration(h) * time.Hour
		}
		return BackupAge{Store: s.store, MaxAge: time.Duration(m.MaxAgeHours) * time.Hour, PlanMaxAge: planMaxAge}
	case models.MonitorDisk:
		return Disk{Paths: m.Paths, WarnPercent: m.WarnPercent, CritPercent: m.CritPercent}
	case models.MonitorDiskForecast:
		return DiskForecast{Store: s.store, Paths: m.Paths, WarnDays: m.WarnDays}
	case models.MonitorMdstat:
		return Mdstat{Path: m.MdstatPath}
	default:
		return Smart{Devices: m.Devices}
	}
}
