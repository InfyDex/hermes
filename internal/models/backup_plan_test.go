package models_test

import (
	"strings"
	"testing"

	"github.com/hermes-scheduler/hermes/internal/models"
)

func validBackupPlan() models.BackupPlan {
	return models.BackupPlan{
		Name:          "nightly",
		DestinationID: 1,
		Sources:       []string{"/srv/data"},
		CronExpr:      "0 30 2 * * *",
	}
}

func TestBackupPlanValidateOK(t *testing.T) {
	p := validBackupPlan()
	if err := p.Validate(); err != nil {
		t.Fatalf("Validate() = %v, want nil", err)
	}

	p.Excludes = []string{"/srv/data/cache"}
	p.ExcludePresets = []string{"node_modules"}
	p.Enabled = true
	p.BandwidthUpKbps = 1024
	p.BandwidthDownKbps = 2048
	p.WindowStart = "01:00"
	p.WindowEnd = "05:00"
	p.Retention = models.BackupRetention{KeepLast: 7, KeepDaily: 14, KeepWeekly: 8, KeepMonthly: 6, KeepYearly: 2}
	if err := p.Validate(); err != nil {
		t.Fatalf("Validate full = %v, want nil", err)
	}

	for _, expr := range []string{"@daily", "@hourly", "TZ=UTC 0 0 0 * * *", "CRON_TZ=Europe/Berlin 0 0 0 * * *"} {
		p.CronExpr = expr
		if err := p.Validate(); err != nil {
			t.Errorf("Validate(cron %q) = %v, want nil", expr, err)
		}
	}
}

func TestBackupPlanValidateRejects(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*models.BackupPlan)
		want   string
	}{
		{"empty name", func(p *models.BackupPlan) { p.Name = "" }, "name is required"},
		{"blank name", func(p *models.BackupPlan) { p.Name = "   " }, "name is required"},
		{"no sources", func(p *models.BackupPlan) { p.Sources = nil }, "at least one source"},
		{"empty sources", func(p *models.BackupPlan) { p.Sources = []string{} }, "at least one source"},
		{"relative source", func(p *models.BackupPlan) { p.Sources = []string{"data"} }, "absolute path"},
		{"one relative source", func(p *models.BackupPlan) { p.Sources = []string{"/srv/data", "cache"} }, "absolute path"},
		{"bad cron", func(p *models.BackupPlan) { p.CronExpr = "not-a-cron" }, "cron"},
		{"five-field cron", func(p *models.BackupPlan) { p.CronExpr = "0 30 2 * *" }, "cron"},
		{"empty cron", func(p *models.BackupPlan) { p.CronExpr = "" }, "cron"},
		{"window start only", func(p *models.BackupPlan) { p.WindowStart = "01:00" }, "set together"},
		{"window end only", func(p *models.BackupPlan) { p.WindowEnd = "05:00" }, "set together"},
		{"window start not HH:MM", func(p *models.BackupPlan) { p.WindowStart = "99:99"; p.WindowEnd = "05:00" }, "window_start"},
		{"window end not HH:MM", func(p *models.BackupPlan) { p.WindowStart = "01:00"; p.WindowEnd = "abc" }, "window_end"},
		{"window minute out of range", func(p *models.BackupPlan) { p.WindowStart = "01:00"; p.WindowEnd = "05:99" }, "window_end"},
		{"blank exclude entry", func(p *models.BackupPlan) { p.Excludes = []string{"/srv/data", "  "} }, "exclude entries"},
		{"blank exclude preset entry", func(p *models.BackupPlan) { p.ExcludePresets = []string{"node_modules", ""} }, "exclude preset entries"},
		{"negative up bandwidth", func(p *models.BackupPlan) { p.BandwidthUpKbps = -1 }, "negative"},
		{"negative down bandwidth", func(p *models.BackupPlan) { p.BandwidthDownKbps = -1 }, "negative"},
		{"negative keep_last", func(p *models.BackupPlan) { p.Retention.KeepLast = -1 }, "negative"},
		{"negative keep_daily", func(p *models.BackupPlan) { p.Retention.KeepDaily = -1 }, "negative"},
		{"negative keep_weekly", func(p *models.BackupPlan) { p.Retention.KeepWeekly = -1 }, "negative"},
		{"negative keep_monthly", func(p *models.BackupPlan) { p.Retention.KeepMonthly = -1 }, "negative"},
		{"negative keep_yearly", func(p *models.BackupPlan) { p.Retention.KeepYearly = -1 }, "negative"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := validBackupPlan()
			tc.mutate(&p)
			err := p.Validate()
			if err == nil {
				t.Fatalf("Validate() = nil, want error containing %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate() = %q, want it to contain %q", err.Error(), tc.want)
			}
		})
	}
}
