package monitor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

const (
	defaultSmartctl = "smartctl"
	smartTimeout    = 30 * time.Second

	// Bits of the smartctl exit status.
	smartExitFailing = 1 << 3

	// ATA attribute IDs.
	attrReallocatedSectors = 5
	attrPendingSectors     = 197
)

var smartDevicePattern = regexp.MustCompile(`^/dev/[A-Za-z0-9/_.:-]+$`)

// SmartSkip is a drive whose health could not be checked, which is not
// an alert.
type SmartSkip struct {
	Device string
	Reason string
}

// Smart checks the health of drives with smartctl (smartmontools).
type Smart struct {
	Devices []string // such as /dev/sda or /dev/nvme0
	Command string   // "" means smartctl from PATH
}

// Validate checks the configuration.
func (c Smart) Validate() error {
	for _, d := range c.Devices {
		if !smartDevicePattern.MatchString(d) {
			return fmt.Errorf("monitor: %q is not a device path below /dev", d)
		}
	}
	return nil
}

// Run implements Check. Skipped drives are logged.
func (c Smart) Run(ctx context.Context) ([]Result, error) {
	results, skipped, err := c.Inspect(ctx)
	for _, s := range skipped {
		log.Printf("monitor: drive health of %s skipped: %s", s.Device, s.Reason)
	}
	return results, err
}

// Inspect returns the health of the drives, and those that could not be
// checked with the reason.
func (c Smart) Inspect(ctx context.Context) ([]Result, []SmartSkip, error) {
	if err := c.Validate(); err != nil {
		return nil, nil, err
	}
	var results []Result
	var skipped []SmartSkip
	var errs []error
	for _, device := range c.Devices {
		r, reason, err := c.inspect(ctx, device)
		switch {
		case err != nil:
			errs = append(errs, err)
		case reason != "":
			skipped = append(skipped, SmartSkip{Device: device, Reason: reason})
		default:
			results = append(results, r)
		}
	}
	return results, skipped, errors.Join(errs...)
}

type smartReport struct {
	Smartctl struct {
		ExitStatus int `json:"exit_status"`
		Messages   []struct {
			String string `json:"string"`
		} `json:"messages"`
	} `json:"smartctl"`
	SmartStatus *struct {
		Passed bool `json:"passed"`
	} `json:"smart_status"`
	Attributes struct {
		Table []struct {
			ID  int `json:"id"`
			Raw struct {
				Value uint64 `json:"value"`
			} `json:"raw"`
		} `json:"table"`
	} `json:"ata_smart_attributes"`
	NVMe struct {
		MediaErrors uint64 `json:"media_errors"`
	} `json:"nvme_smart_health_information_log"`
}

// inspect returns the result of one drive, or the reason to skip it.
func (c Smart) inspect(ctx context.Context, device string) (Result, string, error) {
	command := c.Command
	if command == "" {
		command = defaultSmartctl
	}
	ctx, cancel := context.WithTimeout(ctx, smartTimeout)
	defer cancel()
	// -n standby leaves a sleeping disk asleep.
	cmd := exec.CommandContext(ctx, command, "-j", "-n", "standby", "-H", "-A", device)
	cmd.WaitDelay = time.Second
	out, runErr := cmd.Output()
	switch {
	case errors.Is(runErr, exec.ErrNotFound), errors.Is(runErr, fs.ErrNotExist):
		return Result{}, "smartctl is not installed", nil
	case errors.Is(runErr, fs.ErrPermission):
		return Result{}, "not permitted to run smartctl", nil
	case ctx.Err() != nil:
		return Result{}, "", fmt.Errorf("monitor: smartctl %s: %w", device, ctx.Err())
	}

	// smartctl reports problems in its exit status, so the output is
	// read even after a failed run.
	var report smartReport
	if err := json.Unmarshal(out, &report); err != nil {
		return Result{}, "", fmt.Errorf("monitor: smartctl %s: unreadable output: %w", device, errors.Join(runErr, err))
	}
	var messages strings.Builder
	for _, m := range report.Smartctl.Messages {
		messages.WriteString(strings.ToLower(m.String) + "\n")
	}
	said := func(texts ...string) bool {
		for _, t := range texts {
			if strings.Contains(messages.String(), t) {
				return true
			}
		}
		return false
	}

	r := Result{Key: "smart:" + device, Name: "Drive " + device}
	var problems []string
	for _, a := range report.Attributes.Table {
		if a.Raw.Value == 0 {
			continue
		}
		switch a.ID {
		case attrReallocatedSectors:
			problems = append(problems, fmt.Sprintf("%d reallocated sectors", a.Raw.Value))
		case attrPendingSectors:
			problems = append(problems, fmt.Sprintf("%d pending sectors", a.Raw.Value))
		}
	}
	if n := report.NVMe.MediaErrors; n > 0 {
		problems = append(problems, fmt.Sprintf("%d media errors", n))
	}

	failing := report.Smartctl.ExitStatus&smartExitFailing != 0 ||
		(report.SmartStatus != nil && !report.SmartStatus.Passed)
	switch {
	case failing:
		r.Level, r.Message = Crit, "The drive reports that it is failing. Back it up and replace it."
	case len(problems) > 0:
		r.Level, r.Message = Warn, "The drive has "+strings.Join(problems, ", ")+"."
	case report.SmartStatus != nil:
		r.Level, r.Message = OK, "The drive is healthy."
	case said("permission denied", "operation not permitted"):
		return Result{}, "not permitted to access the device", nil
	case said("standby mode", "sleep mode"):
		return Result{}, "the drive is asleep", nil
	case said("no such file", "no such device"):
		r.Level, r.Message = Warn, "The drive cannot be found."
	default:
		return Result{}, "the drive reports no health status", nil
	}
	return r, "", nil
}
