package executor

import (
	"log"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

// retentionFilePattern matches the log files the executor creates:
// job_<id>_<YYYYMMDD_HHMMSS>.log directly inside the logs directory.
var retentionFilePattern = regexp.MustCompile(`^job_\d+_\d{8}_\d{6}\.log$`)

// maxRetentionDays clamps the retention window so that absurd values
// (which would overflow a Duration-based cutoff) cannot flip the cutoff
// into the future and delete everything. 100 years is effectively
// "delete everything old" for any real deployment.
const maxRetentionDays = 36500

// RunLogRetention deletes execution log files older than days days,
// measured by modification time. days <= 0 is a no-op (keep forever).
//
// Only regular files directly in the logs directory whose names match
// the executor's job_<id>_<timestamp>.log pattern are considered;
// subdirectories and foreign files are never touched. Log files that
// belong to executions still marked running in the database are kept,
// even when they look old (for example after a crash left the row
// behind). Execution rows themselves are kept; the log view already
// copes with a missing file.
func (e *Executor) RunLogRetention(days int) {
	if days <= 0 {
		return
	}
	if days > maxRetentionDays {
		days = maxRetentionDays
	}
	// AddDate avoids the int64-nanosecond overflow of
	// time.Duration(days) * 24 * time.Hour for large day counts.
	cutoff := time.Now().AddDate(0, 0, -days)

	running, err := e.db.ListRunningExecutions()
	if err != nil {
		log.Printf("Retention: failed to list running executions, skipping sweep: %v", err)
		return
	}
	protected := make(map[string]bool, len(running))
	for _, ex := range running {
		protected[ex.LogPath] = true
	}

	entries, err := os.ReadDir(e.logsDir)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("Retention: failed to read logs directory: %v", err)
		}
		return
	}

	for _, entry := range entries {
		if entry.IsDir() || !retentionFilePattern.MatchString(entry.Name()) {
			continue
		}
		path := filepath.Join(e.logsDir, entry.Name())
		if protected[path] {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			log.Printf("Retention: failed to stat %s: %v", entry.Name(), err)
			continue
		}
		if info.ModTime().After(cutoff) {
			continue
		}
		if err := os.Remove(path); err != nil {
			log.Printf("Retention: failed to remove %s: %v", path, err)
			continue
		}
		log.Printf("Retention: removed old execution log %s", entry.Name())
	}
}
