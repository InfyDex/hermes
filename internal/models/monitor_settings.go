package models

// Names of the monitor checks that run on a schedule.
const (
	MonitorBackupAge    = "backup-age"
	MonitorDisk         = "disk"
	MonitorDiskForecast = "disk-forecast"
	MonitorMdstat       = "mdstat"
	MonitorSmart        = "smart"
)

// MonitorChecks lists the scheduled monitor checks.
var MonitorChecks = []string{MonitorBackupAge, MonitorDisk, MonitorDiskForecast, MonitorMdstat, MonitorSmart}

// MonitorSettings configures one monitor check. Fields that do not
// apply to the check are ignored, and zero thresholds mean the default
// of the check.
type MonitorSettings struct {
	Check    string `json:"check"`
	Enabled  bool   `json:"enabled"`
	CronExpr string `json:"cron_expr"` // six fields, seconds first

	Paths       []string `json:"paths,omitempty"`        // disk, disk-forecast
	WarnPercent int      `json:"warn_percent,omitempty"` // disk
	CritPercent int      `json:"crit_percent,omitempty"` // disk
	WarnDays    int      `json:"warn_days,omitempty"`    // disk-forecast
	MdstatPath  string   `json:"mdstat_path,omitempty"`  // mdstat
	Devices     []string `json:"devices,omitempty"`      // smart

	MaxAgeHours     int           `json:"max_age_hours,omitempty"`      // backup-age
	PlanMaxAgeHours map[int64]int `json:"plan_max_age_hours,omitempty"` // backup-age, by plan ID
}
