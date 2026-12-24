package monitor

import (
	"context"
	"fmt"
	"path/filepath"
	"syscall"
)

// Default disk usage thresholds in percent.
const (
	DefaultDiskWarnPercent = 80
	DefaultDiskCritPercent = 90
)

// DiskUsage is the space of the filesystem holding a path, in bytes.
// Avail is what an unprivileged process can still write, so Used plus
// Avail can be less than the size of the filesystem.
type DiskUsage struct {
	Used  uint64
	Avail uint64
}

// Percent is the used share of the writable space, as df reports it.
func (u DiskUsage) Percent() float64 {
	if u.Used+u.Avail == 0 {
		return 0
	}
	return float64(u.Used) / float64(u.Used+u.Avail) * 100
}

// StatDisk returns the usage of the filesystem holding path.
func StatDisk(path string) (DiskUsage, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return DiskUsage{}, fmt.Errorf("monitor: statfs %q: %w", path, err)
	}
	size := uint64(st.Bsize)
	return DiskUsage{
		Used:  (uint64(st.Blocks) - uint64(st.Bfree)) * size,
		Avail: uint64(st.Bavail) * size,
	}, nil
}

// Disk checks the usage of the filesystems holding Paths.
type Disk struct {
	Paths []string // absolute
	// WarnPercent and CritPercent are the thresholds; 0 means the default.
	WarnPercent int
	CritPercent int
}

func (d Disk) thresholds() (warn, crit int, err error) {
	warn, crit = d.WarnPercent, d.CritPercent
	if warn == 0 {
		warn = DefaultDiskWarnPercent
	}
	if crit == 0 {
		crit = DefaultDiskCritPercent
	}
	if warn < 0 || crit > 100 || warn >= crit {
		return 0, 0, fmt.Errorf("monitor: disk thresholds must satisfy 0 < warn < crit <= 100, got warn %d, crit %d", warn, crit)
	}
	return warn, crit, nil
}

// Validate checks the configuration.
func (d Disk) Validate() error {
	for _, p := range d.Paths {
		if !filepath.IsAbs(p) {
			return fmt.Errorf("monitor: disk path %q is not absolute", p)
		}
	}
	_, _, err := d.thresholds()
	return err
}

// Run implements Check. A path that cannot be read, such as one that no
// longer exists, is a warning.
func (d Disk) Run(context.Context) ([]Result, error) {
	if err := d.Validate(); err != nil {
		return nil, err
	}
	warn, crit, _ := d.thresholds()
	var results []Result
	for _, p := range d.Paths {
		p = filepath.Clean(p)
		r := Result{Key: "disk:" + p, Name: "Disk " + p}
		usage, err := StatDisk(p)
		if err != nil {
			r.Level, r.Message = Warn, "The disk usage cannot be read. Check that the path exists and is mounted."
		} else {
			percent := usage.Percent()
			switch {
			case percent >= float64(crit):
				r.Level = Crit
			case percent >= float64(warn):
				r.Level = Warn
			default:
				r.Level = OK
			}
			r.Message = fmt.Sprintf("%.1f%% used (warning at %d%%, critical at %d%%).", percent, warn, crit)
		}
		results = append(results, r)
	}
	return results, nil
}
