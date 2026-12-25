package models

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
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

// Pre-step types understood by the backup pre-step runner.
const (
	// PreStepTypePGDumpAll dumps every PostgreSQL database with
	// pg_dumpall inside the step's container.
	PreStepTypePGDumpAll = "pg_dumpall"
	// PreStepTypeMySQL dumps every database with
	// mysqldump --all-databases inside the step's container.
	PreStepTypeMySQL = "mysql"
	// PreStepTypeMongoDump dumps every MongoDB database with
	// mongodump --archive inside the step's container.
	PreStepTypeMongoDump = "mongodump"
	// PreStepTypeCustom runs an arbitrary command, inside the
	// step's container or — when Container is empty — directly on
	// the host.
	PreStepTypeCustom = "custom"
)

// BackupPreStep is a database dump that runs before the plan's
// backup, so live database files are captured in a consistent state.
// The dump tool writes to stdout; the runner stores it under
// OutputFile inside the plan's staging directory, which is then added
// to the plan's sources automatically.
type BackupPreStep struct {
	Type       string `json:"type"`
	Container  string `json:"container"`         // docker container name; empty = host (custom only)
	User       string `json:"user,omitempty"`    // container user for docker exec -u
	OutputFile string `json:"output_file"`       // file name inside the staging dir
	Command    string `json:"command,omitempty"` // custom type only, run via sh -c
}

// ValidPreStepTypes lists the accepted BackupPreStep.Type values.
func ValidPreStepTypes() []string {
	return []string{PreStepTypePGDumpAll, PreStepTypeMySQL, PreStepTypeMongoDump, PreStepTypeCustom}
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
	PreSteps          []BackupPreStep `json:"pre_steps"`
	CronExpr          string          `json:"cron_expr"`
	Enabled           bool            `json:"enabled"`
	BandwidthUpKbps   int64           `json:"bandwidth_up_kbps"`
	BandwidthDownKbps int64           `json:"bandwidth_down_kbps"`
	WindowStart       string          `json:"window_start"` // "HH:MM", empty = no window
	WindowEnd         string          `json:"window_end"`   // "HH:MM", empty = no window
	Retention         BackupRetention `json:"retention"`
	RestoreTest       bool            `json:"restore_test"` // monthly restore test
	CreatedAt         time.Time       `json:"created_at"`
	UpdatedAt         time.Time       `json:"updated_at"`
}

// Validate checks a plan before it is stored: the name must be
// non-empty, there must be at least one source and every source must
// be an absolute path, exclude and exclude-preset entries must not be
// blank, pre-steps must be well formed (see validatePreSteps), the
// schedule must be a valid six-field cron expression, a time window
// must have both bounds or neither and each bound must be HH:MM, and
// all numbers must be non-negative.
//
// The cron expression is required: every plan is scheduled and
// manual-only runs are not modelled by this table (they would be a
// separate run-now feature), so an empty cron_expr is rejected even
// though the column defaults to ”.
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
	for _, exclude := range p.Excludes {
		if strings.TrimSpace(exclude) == "" {
			return errors.New("backup plan: exclude entries must not be blank")
		}
	}
	for _, preset := range p.ExcludePresets {
		if strings.TrimSpace(preset) == "" {
			return errors.New("backup plan: exclude preset entries must not be blank")
		}
	}
	if err := p.validatePreSteps(); err != nil {
		return err
	}
	if err := ValidateCron(p.CronExpr); err != nil {
		return fmt.Errorf("backup plan: invalid cron expression: %w", err)
	}
	if (p.WindowStart == "") != (p.WindowEnd == "") {
		return errors.New("backup plan: window_start and window_end must be set together")
	}
	if p.WindowStart != "" {
		if _, err := time.Parse("15:04", p.WindowStart); err != nil {
			return fmt.Errorf("backup plan: window_start %q is not HH:MM", p.WindowStart)
		}
	}
	if p.WindowEnd != "" {
		if _, err := time.Parse("15:04", p.WindowEnd); err != nil {
			return fmt.Errorf("backup plan: window_end %q is not HH:MM", p.WindowEnd)
		}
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

// preStepContainerPattern matches Docker container names: they must
// start with an alphanumeric and contain only alphanumerics, dots,
// underscores and hyphens. A container value starting with "-" (e.g.
// "--privileged") would be parsed as a docker exec option instead of a
// container name, so only this charset is accepted.
var preStepContainerPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

// validatePreSteps checks the plan's pre-steps: the type must be
// known, the output file must be a plain file name (it is joined with
// the plan's staging directory) and unique across the plan's steps
// (duplicates would silently overwrite each other's dump), the dump
// types need a container and no custom command, and the custom type
// needs a command and may run inside a container or — with an empty
// container — directly on the host. User is only meaningful with a
// container. The container name must be a valid Docker container name
// and the user must not start with "-", so neither can be parsed as a
// docker exec option. Newlines and NUL bytes are rejected in every
// field that reaches argv or a log line; the custom command itself may
// contain newlines (it is passed to sh -c as one argument).
func (p *BackupPlan) validatePreSteps() error {
	seenOutputs := make(map[string]int, len(p.PreSteps))
	for i, step := range p.PreSteps {
		label := fmt.Sprintf("pre-step %d", i)
		switch step.Type {
		case PreStepTypePGDumpAll, PreStepTypeMySQL, PreStepTypeMongoDump:
			if strings.TrimSpace(step.Container) == "" {
				return fmt.Errorf("backup plan: %s (%s): container is required", label, step.Type)
			}
			if step.Command != "" {
				return fmt.Errorf("backup plan: %s (%s): command is only allowed for the custom type", label, step.Type)
			}
		case PreStepTypeCustom:
			if strings.TrimSpace(step.Command) == "" {
				return fmt.Errorf("backup plan: %s (custom): command is required", label)
			}
			if step.User != "" && strings.TrimSpace(step.Container) == "" {
				return fmt.Errorf("backup plan: %s (custom): user requires a container", label)
			}
		default:
			return fmt.Errorf("backup plan: %s: unknown type %q", label, step.Type)
		}
		if err := checkNoControlChars(label+" container", step.Container); err != nil {
			return err
		}
		if err := checkNoControlChars(label+" user", step.User); err != nil {
			return err
		}
		if err := checkOutputFile(label, step.OutputFile); err != nil {
			return err
		}
		if step.Container != "" && !preStepContainerPattern.MatchString(step.Container) {
			return fmt.Errorf("backup plan: %s container %q is not a valid container name", label, step.Container)
		}
		if strings.HasPrefix(step.User, "-") {
			return fmt.Errorf("backup plan: %s user must not start with %q", label, "-")
		}
		if prev, ok := seenOutputs[step.OutputFile]; ok {
			return fmt.Errorf("backup plan: %s: output file %q duplicates pre-step %d", label, step.OutputFile, prev)
		}
		seenOutputs[step.OutputFile] = i
	}
	return nil
}

// checkNoControlChars rejects newlines, carriage returns and NUL
// bytes, which would corrupt argv, log lines or file names.
func checkNoControlChars(label, value string) error {
	if strings.ContainsAny(value, "\n\r\x00") {
		return fmt.Errorf("backup plan: %s must not contain newlines or NUL bytes", label)
	}
	return nil
}

// checkOutputFile requires a plain file name: no path separators, no
// absolute path, no "." or "..", no control characters. The runner
// joins it with the staging directory.
func checkOutputFile(label, name string) error {
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("backup plan: %s: output file is required", label)
	}
	if name == "." || name == ".." || filepath.Base(name) != name || filepath.IsAbs(name) {
		return fmt.Errorf("backup plan: %s: output file %q must be a plain file name", label, name)
	}
	return checkNoControlChars(label+" output file", name)
}
