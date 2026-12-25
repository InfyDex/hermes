package monitor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/hermes-scheduler/hermes/internal/database"
	"github.com/hermes-scheduler/hermes/internal/models"
)

type fakeScheduler struct {
	runs map[string]func()
	err  map[string]error
}

func (f *fakeScheduler) AddMonitor(name, _ string, enabled bool, run func()) error {
	delete(f.runs, name)
	if err := f.err[name]; err != nil {
		return err
	}
	if enabled {
		f.runs[name] = run
	}
	return nil
}

func (f *fakeScheduler) RemoveMonitor(name string) { delete(f.runs, name) }

type countingAlerter struct{ titles []string }

func (a *countingAlerter) Record(_, title, _ string) error {
	a.titles = append(a.titles, title)
	return nil
}

func (a *countingAlerter) Deliver(_, _, _ string) error { return nil }

func newTestService(t *testing.T) (*Service, *fakeScheduler, *countingAlerter, *database.DB) {
	t.Helper()
	db, err := database.New(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	sched := &fakeScheduler{runs: map[string]func(){}, err: map[string]error{}}
	alerts := &countingAlerter{}
	return NewService(db, New(db, alerts), sched, t.TempDir()), sched, alerts, db
}

// brokenArray returns settings of an mdstat check that finds a problem.
func brokenArray(t *testing.T, s *Service) models.MonitorSettings {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mdstat")
	if err := os.WriteFile(path, []byte("md0 : broken raid0 sdb1[1] sda1[0]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := s.Settings(models.MonitorMdstat)
	if err != nil {
		t.Fatal(err)
	}
	m.MdstatPath = path
	return m
}

func TestServiceDefaults(t *testing.T) {
	s, sched, _, _ := newTestService(t)
	if err := s.ScheduleAll(); err != nil {
		t.Fatal(err)
	}
	if len(sched.runs) != 4 || sched.runs[models.MonitorSmart] != nil {
		t.Errorf("scheduled %d checks, smart must be off", len(sched.runs))
	}
	for _, check := range models.MonitorChecks {
		m, err := s.Settings(check)
		if err != nil || s.Validate(m) != nil {
			t.Errorf("%s defaults: %v, %v", check, err, s.Validate(m))
		}
		if err := s.RunNow(context.Background(), check); err != nil && check != models.MonitorMdstat {
			t.Errorf("run %s: %v", check, err)
		}
	}
}

func TestServiceScheduleAndUnschedule(t *testing.T) {
	s, sched, alerts, _ := newTestService(t)
	m := brokenArray(t, s)
	if err := s.Save(m); err != nil {
		t.Fatal(err)
	}
	run := sched.runs[models.MonitorMdstat]
	if run == nil {
		t.Fatal("not scheduled")
	}
	got, err := s.Settings(models.MonitorMdstat)
	if err != nil || got.MdstatPath != m.MdstatPath {
		t.Fatalf("saved settings = %+v, %v", got, err)
	}

	m.Enabled = false
	if err := s.Save(m); err != nil {
		t.Fatal(err)
	}
	if sched.runs[models.MonitorMdstat] != nil {
		t.Error("disabled check is scheduled")
	}
	run() // a fire queued before the check was disabled
	if len(alerts.titles) != 0 {
		t.Errorf("disabled check alerted: %v", alerts.titles)
	}

	m.Enabled = true
	if err := s.Save(m); err != nil {
		t.Fatal(err)
	}
	sched.runs[models.MonitorMdstat]()
	if len(alerts.titles) != 1 {
		t.Errorf("alerts = %v", alerts.titles)
	}
}

func TestServiceRejectsBadSettings(t *testing.T) {
	s, sched, _, db := newTestService(t)
	base := func(check string) models.MonitorSettings {
		m, err := s.Defaults(check)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	bad := map[string]func() models.MonitorSettings{
		"cron": func() models.MonitorSettings { m := base(models.MonitorDisk); m.CronExpr = "* * * * *"; return m },
		"disabled bad cron": func() models.MonitorSettings {
			m := base(models.MonitorSmart)
			m.CronExpr = "x"
			return m
		},
		"thresholds": func() models.MonitorSettings { m := base(models.MonitorDisk); m.WarnPercent = 95; return m },
		"disk path":  func() models.MonitorSettings { m := base(models.MonitorDisk); m.Paths = []string{"x"}; return m },
		"warn days":  func() models.MonitorSettings { m := base(models.MonitorDiskForecast); m.WarnDays = -1; return m },
		"mdstat":     func() models.MonitorSettings { m := base(models.MonitorMdstat); m.MdstatPath = "x"; return m },
		"device": func() models.MonitorSettings {
			m := base(models.MonitorSmart)
			m.Devices = []string{"-x"}
			return m
		},
		"max age": func() models.MonitorSettings { m := base(models.MonitorBackupAge); m.MaxAgeHours = -1; return m },
		"plan max age": func() models.MonitorSettings {
			m := base(models.MonitorBackupAge)
			m.PlanMaxAgeHours = map[int64]int{1: maxHours + 1}
			return m
		},
		"unknown": func() models.MonitorSettings { return models.MonitorSettings{Check: "no", CronExpr: "@daily"} },
	}
	for name, settings := range bad {
		m := settings()
		if err := s.Save(m); err == nil {
			t.Errorf("%s: saved", name)
		}
		if saved, err := db.GetMonitorSettings(m.Check); err != nil || saved != nil {
			t.Errorf("%s: stored %+v, %v", name, saved, err)
		}
	}
	if len(sched.runs) != 0 {
		t.Errorf("scheduled %d", len(sched.runs))
	}
	if err := s.RunNow(context.Background(), "no"); !errors.Is(err, ErrUnknownCheck) {
		t.Errorf("run unknown: %v", err)
	}
}

func TestServiceOneFailureDoesNotStopOthers(t *testing.T) {
	s, sched, alerts, db := newTestService(t)
	// A stored bad cron and a scheduler error each affect only their check.
	if err := db.SaveMonitorSettings(models.MonitorSettings{Check: models.MonitorBackupAge, Enabled: true, CronExpr: "bad"}); err != nil {
		t.Fatal(err)
	}
	sched.err[models.MonitorDisk] = errors.New("no")
	if err := s.Save(brokenArray(t, s)); err != nil {
		t.Fatal(err)
	}
	if err := s.ScheduleAll(); err == nil {
		t.Fatal("no error")
	}
	if len(sched.runs) != 2 || sched.runs[models.MonitorMdstat] == nil {
		t.Fatalf("scheduled %d checks", len(sched.runs))
	}

	// A check that fails when it runs is logged, and the next one works.
	broken := brokenArray(t, s)
	broken.MdstatPath = t.TempDir() // cannot be read as a file
	if err := db.SaveMonitorSettings(broken); err != nil {
		t.Fatal(err)
	}
	sched.runs[models.MonitorMdstat]()
	sched.runs[models.MonitorDiskForecast]()
	if err := s.Save(brokenArray(t, s)); err != nil {
		t.Fatal(err)
	}
	sched.runs[models.MonitorMdstat]()
	if len(alerts.titles) != 1 {
		t.Errorf("alerts = %v", alerts.titles)
	}
}

func TestServiceStoreErrors(t *testing.T) {
	s, _, _, db := newTestService(t)
	m, err := s.Defaults(models.MonitorDisk)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	if err := s.Save(m); err == nil {
		t.Error("save: no error")
	}
	if err := s.RunNow(context.Background(), m.Check); err == nil {
		t.Error("run: no error")
	}
	if err := s.ScheduleAll(); err == nil {
		t.Error("schedule all: no error")
	}
}
