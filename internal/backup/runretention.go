package backup

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"time"
)

// backupRunLogPattern matches the log files backup runs create:
// backup-<planID>-<runID>.log directly inside the logs directory. The
// capture groups carry the two ids.
var backupRunLogPattern = regexp.MustCompile(`^backup-(\d+)-(\d+)\.log$`)

// maxRunRetentionDays clamps the retention window so that absurd values
// (which would overflow a Duration-based cutoff) cannot flip the cutoff
// into the future and delete everything. 100 years is effectively
// "delete everything old" for any real deployment. Same reason as the
// executor's maxRetentionDays.
const maxRunRetentionDays = 36500

// PruneRuns deletes backup run records and their log files that are
// older than days days, returning how many run records were removed.
// days <= 0 is a no-op (keep forever).
//
// A run is old when it started before the cutoff and is no longer
// marked "running": a run that may still be writing its record or log
// is never touched. The newest successful run of each plan is kept
// too, with its log, so the backup-age monitor still knows when the
// plan last succeeded. For every old run the log file
// backup-<planID>-<runID>.log under the run's log directory is removed
// and then the record is deleted.
//
// The sweep also removes orphan run logs: files matching the run-log
// pattern whose run record no longer exists and whose modification time
// is before the cutoff. Those appear when a previous sweep deleted the
// record but not the file, or when a log is left by hand. Only regular
// files directly in the log directory that match the pattern are
// considered; subdirectories and foreign files (including the
// executor's job_<id>_<timestamp>.log) are never touched.
//
// File removal errors are logged and skipped, the way the executor's
// log retention handles them: a log that cannot be removed must not
// fail the sweep or block the other runs from being pruned.
func (s *Service) PruneRuns(days int) (int, error) {
	if days <= 0 {
		return 0, nil
	}
	if days > maxRunRetentionDays {
		days = maxRunRetentionDays
	}
	// AddDate avoids the int64-nanosecond overflow of
	// time.Duration(days) * 24 * time.Hour for large day counts.
	cutoff := time.Now().AddDate(0, 0, -days)

	runs, err := s.db.ListOldBackupRuns(cutoff)
	if err != nil {
		return 0, fmt.Errorf("backup: list old backup runs: %w", err)
	}
	removed := 0
	for _, run := range runs {
		s.removeRunLog(run.PlanID, run.ID)
		if err := s.db.DeleteBackupRun(run.ID); err != nil {
			return removed, fmt.Errorf("backup: delete backup run %d: %w", run.ID, err)
		}
		removed++
	}
	s.removeOrphanRunLogs(cutoff)
	return removed, nil
}

// removeRunLog deletes the log file of the run with the given plan and
// run id from the run's log directory. The name is deterministic
// (openRunLog writes backup-<planID>-<runID>.log there), so the path is
// rebuilt from the ids instead of trusting the stored log_path: the
// sweep must only ever delete files it recognises, under its own log
// directory. A missing file is not an error.
func (s *Service) removeRunLog(planID, runID int64) {
	if s.logsDir == "" {
		return
	}
	path := filepath.Join(s.logsDir, fmt.Sprintf("backup-%d-%d.log", planID, runID))
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		log.Printf("Retention: failed to remove backup run log %s: %v", path, err)
	}
}

// removeOrphanRunLogs deletes log files in the run's log directory
// whose run record no longer exists and whose modification time is
// before the cutoff. Files whose record still exists are left alone:
// the record-based sweep above handles old ones, and recent or running
// runs keep their logs. A missing log directory is not an error.
func (s *Service) removeOrphanRunLogs(cutoff time.Time) {
	if s.logsDir == "" {
		return
	}
	entries, err := os.ReadDir(s.logsDir)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("Retention: failed to read backup logs directory: %v", err)
		}
		return
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		m := backupRunLogPattern.FindStringSubmatch(entry.Name())
		if m == nil {
			continue
		}
		// The run id can still overflow an int64 (the pattern only
		// bounds the digits, not the value); such a file cannot name a
		// real run and is left alone.
		runID, err := strconv.ParseInt(m[2], 10, 64)
		if err != nil {
			continue
		}
		run, err := s.db.GetBackupRun(runID)
		if err != nil {
			log.Printf("Retention: failed to look up backup run %d: %v", runID, err)
			continue
		}
		if run != nil {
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
		path := filepath.Join(s.logsDir, entry.Name())
		if err := os.Remove(path); err != nil {
			log.Printf("Retention: failed to remove %s: %v", path, err)
			continue
		}
		log.Printf("Retention: removed orphan backup run log %s", entry.Name())
	}
}
