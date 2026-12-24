package monitor

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"strings"
)

// DefaultMdstatPath is where Linux reports the state of software RAID.
// In a container it can be pointed at a bind mount of the host's file.
const DefaultMdstatPath = "/proc/mdstat"

var (
	mdArrayLine = regexp.MustCompile(`^(md\S*) : (.*)$`)
	// mdMembers matches "[2/1] [U_]": wanted and working member count.
	mdMembers = regexp.MustCompile(`\[(\d+)/(\d+)\] \[([U_]+)\]`)
	// mdSync matches a running or queued rebuild: "recovery =  8.1%" or
	// "resync=PENDING". A scrub ("check") is routine and not matched.
	mdSync = regexp.MustCompile(`\b(resync|recovery|reshape) *=`)
)

type mdArray struct {
	name                               string
	inactive, faulty, degraded, extern bool
	broken                             bool
	sync                               string // resync, recovery, reshape or ""
}

// Mdstat checks the software RAID arrays listed in an mdstat file.
type Mdstat struct {
	Path string // "" means DefaultMdstatPath
}

// Run implements Check. Without the file or without arrays there is
// nothing to check, and no results are returned.
func (c Mdstat) Run(context.Context) ([]Result, error) {
	path := c.Path
	if path == "" {
		path = DefaultMdstatPath
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("monitor: read mdstat: %w", err)
	}
	var results []Result
	for _, a := range parseMdstat(string(data)) {
		// An inactive array with external metadata is only the
		// container of the real arrays.
		if a.inactive && a.extern {
			continue
		}
		r := Result{Key: "mdstat:" + a.name, Name: "RAID " + a.name}
		switch {
		case a.inactive:
			r.Level, r.Message = Crit, "The array is inactive."
		case a.broken:
			r.Level, r.Message = Crit, "The array is broken."
		case a.faulty:
			r.Level, r.Message = Crit, "The array has a failed device."
		case a.degraded && a.sync == "":
			r.Level, r.Message = Crit, "The array is degraded."
		case a.degraded:
			r.Level, r.Message = Warn, fmt.Sprintf("The array is degraded, %s is in progress or pending.", a.sync)
		case a.sync != "":
			r.Level, r.Message = Warn, fmt.Sprintf("A %s is in progress or pending.", a.sync)
		default:
			r.Level, r.Message = OK, "The array is healthy."
		}
		results = append(results, r)
	}
	return results, nil
}

// parseMdstat returns the arrays of an mdstat file. An array is a
// "mdX : ..." line followed by indented detail lines.
func parseMdstat(data string) []mdArray {
	var arrays []mdArray
	current := -1
	for _, line := range strings.Split(data, "\n") {
		if m := mdArrayLine.FindStringSubmatch(line); m != nil {
			fields := strings.Fields(m[2])
			arrays = append(arrays, mdArray{
				name:     m[1],
				inactive: len(fields) > 0 && fields[0] == "inactive",
				broken:   len(fields) > 0 && fields[0] == "broken",
				faulty:   strings.Contains(m[2], "(F)"),
			})
			current = len(arrays) - 1
			continue
		}
		if current < 0 || !strings.HasPrefix(line, " ") {
			current = -1
			continue
		}
		a := &arrays[current]
		if strings.Contains(line, "super external:") {
			a.extern = true
		}
		if m := mdMembers.FindStringSubmatch(line); m != nil && (m[1] != m[2] || strings.Contains(m[3], "_")) {
			a.degraded = true
		}
		if m := mdSync.FindStringSubmatch(line); m != nil {
			a.sync = m[1]
		}
	}
	return arrays
}
