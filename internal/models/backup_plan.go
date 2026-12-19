package models

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

// BackupRetention says how many snapshots to keep per age bucket.
// A zero count means the bucket keeps nothing extra.
type BackupRetention struct {
	KeepLast    int `json:"keep_last"`
	KeepDaily   int `json:"keep_daily"`
	KeepWeekly  int `json:"keep_weekly"`
	KeepMonthly int `json:"keep_monthly"`
	KeepYearly  int `json:"keep_yearly"`
}

// BackupPlan is a scheduled backup configuration: which sources to
// copy to a backup destination, on which schedule, with optional
// bandwidth limits, a daily time window and snapshot retention.
type BackupPlan struct {
	ID                int64           `json:"id"`
	Name              string          `json:"name"`
	DestinationID     int64           `json:"destination_id"`
	Sources           []string        `json:"sources"`
	Excludes          []string        `json:"excludes"`
	ExcludePresets    []string        `json:"exclude_presets"`
	CronExpr          string          `json:"cron_expr"`
	Enabled           bool            `json:"enabled"`
	BandwidthUpKbps   int64           `json:"bandwidth_up_kbps"`
	BandwidthDownKbps int64           `json:"bandwidth_down_kbps"`
	WindowStart       string          `json:"window_start"` // "HH:MM", empty = no window
	WindowEnd         string          `json:"window_end"`   // "HH:MM", empty = no window
	Retention         BackupRetention `json:"retention"`
	CreatedAt         time.Time       `json:"created_at"`
	UpdatedAt         time.Time       `json:"updated_at"`
}

// Validate checks a plan before it is stored: the name must be
// non-empty, there must be at least one source and every source must
// be an absolute path, the schedule must be a valid six-field cron
// expression, a time window must have both bounds or neither, and all
// numbers must be non-negative.
func (p *BackupPlan) Validate() error {
	if strings.TrimSpace(p.Name) == "" {
		return errors.New("backup plan: name is required")
	}
	if len(p.Sources) == 0 {
		return errors.New("backup plan: at least one source is required")
	}
	for _, source := range p.Sources {
		if !filepath.IsAbs(source) {
			return fmt.Errorf("backup plan: source %q is not an absolute path", source)
		}
	}
	if err := ValidateCron(p.CronExpr); err != nil {
		return fmt.Errorf("backup plan: invalid cron expression: %w", err)
	}
	if (p.WindowStart == "") != (p.WindowEnd == "") {
		return errors.New("backup plan: window_start and window_end must be set together")
	}
	if p.BandwidthUpKbps < 0 || p.BandwidthDownKbps < 0 {
		return errors.New("backup plan: bandwidth limits must not be negative")
	}
	if p.Retention.KeepLast < 0 || p.Retention.KeepDaily < 0 || p.Retention.KeepWeekly < 0 ||
		p.Retention.KeepMonthly < 0 || p.Retention.KeepYearly < 0 {
		return errors.New("backup plan: retention counts must not be negative")
	}
	return nil
}
