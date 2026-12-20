package backup

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/hermes-scheduler/hermes/internal/database"
	"github.com/hermes-scheduler/hermes/internal/models"
)

// ErrRunNotConfigured is returned by RunPlan when the service was built
// without a backup.NewService constructor that carries the run
// directories, i.e. stagingBase or logsDir is empty.
var ErrRunNotConfigured = errors.New("backup: backup runs are not configured (staging or log directory missing)")

// ErrPlanNotFound is returned by RunPlan when the plan ID does not
// exist.
var ErrPlanNotFound = errors.New("backup: backup plan not found")

// ErrRunAlreadyRunning is returned by RunPlan when a run of the same
// plan is already in progress. The API layer maps it to 409 Conflict.
var ErrRunAlreadyRunning = errors.New("backup: a run of this plan is already in progress")

// BackupStats holds the snapshot statistics restic reports at the end
// of a successful backup.
type BackupStats struct {
	SnapshotID   string
	FilesNew     int64
	FilesChanged int64
	BytesAdded   int64
	BytesTotal   int64
}

// NewServiceWithRuns returns a Service that can also run backup plans:
// stagingBase is the base directory for the per-run staging
// directories, logsDir is where run log files are written and preSteps
// executes a plan's pre-steps. All three live under the data directory
// (see config.BackupConfig and config.LogsConfig). Without them
// RunPlan returns ErrRunNotConfigured.
func NewServiceWithRuns(db *database.DB, sealer *Sealer, restic Restic, stagingBase, logsDir string, preSteps PreStepExecutor) *Service {
	s := NewService(db, sealer, restic)
	s.stagingBase = stagingBase
	s.logsDir = logsDir
	s.preSteps = preSteps
	return s
}

// RunPlan executes a backup plan once and records the outcome:
//
//  1. the plan's pre-steps run into a fresh staging directory under
//     stagingBase, and that directory is added to the sources;
//  2. `restic backup` runs with the resolved exclude patterns and the
//     plan's bandwidth limits, with --json so the summary can be
//     parsed;
//  3. the staging directory is removed whatever the outcome;
//  4. a backup_runs row is written (created before the work starts, so
//     a crash still leaves a row, and updated when the run ends) with
//     the statistics, the duration, the scrubbed error and the log
//     path;
//  5. everything that happens is appended to a log file under logsDir.
//
// Repository secrets are handed to restic through the environment only
// and are scrubbed from every error and log line.
//
// Only one run of a plan may be in flight at a time; a second call
// while the first is running returns ErrRunAlreadyRunning without
// writing a run row. The guard is in-process, matching the job
// executor: hermes is a single binary with one scheduler.
//
// The returned run is non-nil whenever a run row was created,
// including failed runs; it is nil together with an error for the
// pre-flight failures (not configured, disabled, unknown plan).
func (s *Service) RunPlan(ctx context.Context, planID int64) (*models.BackupRun, error) {
	if s.stagingBase == "" || s.logsDir == "" {
		return nil, ErrRunNotConfigured
	}
	if s.sealer == nil {
		return nil, ErrBackupsDisabled
	}
	if !s.acquireRun(planID) {
		return nil, ErrRunAlreadyRunning
	}
	defer s.releaseRun(planID)

	plan, err := s.db.GetBackupPlan(planID)
	if err != nil {
		return nil, fmt.Errorf("backup: get plan: %w", err)
	}
	if plan == nil {
		return nil, ErrPlanNotFound
	}
	destination, err := s.Get(plan.DestinationID)
	if err != nil {
		return nil, err
	}
	repo, err := s.repoFor(destination)
	if err != nil {
		return nil, err
	}

	run, logFile, err := s.startRun(planID)
	if err != nil {
		return nil, err
	}
	defer logFile.Close()
	logRunLine(logFile, "plan %q started (destination %q, sources %d, pre-steps %d)",
		plan.Name, destination.Location, len(plan.Sources), len(plan.PreSteps))

	stats, runErr := s.executePlan(ctx, plan, repo, logFile)
	errMessage := ""
	if runErr != nil {
		// The error may quote restic or pre-step output, which can
		// carry repository secrets: scrub before it is stored or
		// logged. The caller still gets the original, wrapped error.
		errMessage = strings.TrimSpace(scrubSecrets(runErr.Error(), repo))
	}
	if err := s.finishRun(run, logFile, errMessage, stats); err != nil {
		return run, fmt.Errorf("backup: record run: %w", err)
	}
	return run, runErr
}

// executePlan runs the pre-steps and the restic backup of a plan and
// returns the parsed statistics. The staging directory is always
// removed. Failures are returned unwrapped by secrets so the caller can
// scrub them once, for both the log and the run record.
func (s *Service) executePlan(ctx context.Context, plan *models.BackupPlan, repo Repo, logFile *os.File) (BackupStats, error) {
	if err := ctx.Err(); err != nil {
		return BackupStats{}, err
	}
	stagingDir, err := s.preSteps.Run(ctx, plan.ID, plan.PreSteps)
	if err != nil {
		return BackupStats{}, err
	}
	if stagingDir != "" {
		// The dumps are only needed for this backup: remove them
		// whatever the outcome, so a failed run does not leave
		// database dumps on disk.
		defer func() {
			if err := Cleanup(stagingDir); err != nil {
				logRunLine(logFile, "warning: remove staging directory: %v", err)
			}
		}()
	}

	sources, warnings, err := ValidateSources(plan.Sources)
	if err != nil {
		return BackupStats{}, err
	}
	for _, warning := range warnings {
		logRunLine(logFile, "warning: %s", warning)
	}
	excludes, err := ResolveExcludes(plan.ExcludePresets, plan.Excludes)
	if err != nil {
		return BackupStats{}, err
	}

	args := buildBackupArgs(SourcesWithStaging(sources, stagingDir), excludes,
		plan.BandwidthUpKbps, plan.BandwidthDownKbps)
	logRunLine(logFile, "restic %s", strings.Join(args, " "))

	stdout, stderr, err := s.restic.Backup(ctx, repo, args...)
	writeResticOutput(logFile, stderr, repo)
	if err != nil {
		return BackupStats{}, err
	}
	stats, ok := parseResticSummary(stdout)
	if !ok {
		logRunLine(logFile, "warning: restic reported no summary; recording no statistics")
	}
	return stats, nil
}

// startRun creates the run's log file and its "running" row, returning
// both. The row is written before any work happens, so a run that
// crashes the process still leaves a record pointing at its log.
func (s *Service) startRun(planID int64) (*models.BackupRun, *os.File, error) {
	now := time.Now().UTC()
	if err := os.MkdirAll(s.logsDir, 0o750); err != nil {
		return nil, nil, fmt.Errorf("backup: create log directory: %w", err)
	}
	logPath, logFile, err := s.openRunLog(planID, now)
	if err != nil {
		return nil, nil, err
	}
	run := &models.BackupRun{
		PlanID:    planID,
		StartedAt: now,
		Status:    models.BackupRunStatusRunning,
		LogPath:   logPath,
	}
	if err := s.db.CreateBackupRun(run); err != nil {
		_ = logFile.Close()
		return nil, nil, fmt.Errorf("backup: create run record: %w", err)
	}
	return run, logFile, nil
}

// openRunLog creates a run's log file, backup_<planID>_<timestamp>.log,
// with mode 0600. The name follows the executor's job log convention;
// the log retention sweep only matches job_* files, so backup logs are
// kept until they are removed by hand. The file is created exclusively,
// and a second run of the same plan inside the same second — a retry
// after a fast failure, say — gets a numbered suffix instead of
// overwriting or sharing the first run's log.
func (s *Service) openRunLog(planID int64, now time.Time) (string, *os.File, error) {
	stamp := now.Format("20060102_150405")
	for attempt := 1; attempt <= openRunLogAttempts; attempt++ {
		name := fmt.Sprintf("backup_%d_%s.log", planID, stamp)
		if attempt > 1 {
			name = fmt.Sprintf("backup_%d_%s_%d.log", planID, stamp, attempt)
		}
		path := filepath.Join(s.logsDir, name)
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
		if err == nil {
			return path, f, nil
		}
		if !os.IsExist(err) {
			return "", nil, fmt.Errorf("backup: create run log: %w", err)
		}
	}
	return "", nil, fmt.Errorf("backup: create run log: %d log files for plan %d in the same second", openRunLogAttempts, planID)
}

// openRunLogAttempts bounds how many log file names of one run are
// tried before giving up: two runs of the same plan in the same
// second collide on the timestamp, and the guard against concurrent
// runs means a collision can only come from runs that ended within the
// same second.
const openRunLogAttempts = 100

// finishRun writes the final state of a run: status, statistics,
// duration, scrubbed error and log path. errMsg is already scrubbed by
// the caller and empty for a successful run.
func (s *Service) finishRun(run *models.BackupRun, logFile *os.File, errMsg string, stats BackupStats) error {
	finished := time.Now().UTC()
	run.FinishedAt = sql.NullTime{Time: finished, Valid: true}
	run.DurationS = finished.Sub(run.StartedAt).Seconds()
	if errMsg != "" {
		run.Status = models.BackupRunStatusFailed
		run.Error = errMsg
		logRunLine(logFile, "run failed: %s", errMsg)
		return s.db.UpdateBackupRun(run)
	}
	run.Status = models.BackupRunStatusOK
	run.SnapshotID = stats.SnapshotID
	run.FilesNew = stats.FilesNew
	run.FilesChanged = stats.FilesChanged
	run.BytesAdded = stats.BytesAdded
	run.BytesTotal = stats.BytesTotal
	logRunLine(logFile, "run ok: snapshot %s, %d new / %d changed files, %d bytes added of %d total, %.1fs",
		run.SnapshotID, run.FilesNew, run.FilesChanged, run.BytesAdded, run.BytesTotal, run.DurationS)
	return s.db.UpdateBackupRun(run)
}

// acquireRun marks a plan as running, reporting whether the caller may
// start the run. The guard is per plan and in-process only.
func (s *Service) acquireRun(planID int64) bool {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	if s.runLocks == nil {
		s.runLocks = make(map[int64]bool)
	}
	if s.runLocks[planID] {
		return false
	}
	s.runLocks[planID] = true
	return true
}

// releaseRun clears the running mark of a plan.
func (s *Service) releaseRun(planID int64) {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	delete(s.runLocks, planID)
}

// buildBackupArgs builds the argv of `restic backup` (without the
// binary) as a pure function: the --json flag so the summary can be
// parsed, one --exclude per pattern, the plan's bandwidth limits and
// finally the sources. The limits are kilobytes per second, the unit
// restic expects, so the plan values are passed through unchanged.
// Zero or negative limits are left out, which lets restic use its own
// default (unlimited).
func buildBackupArgs(sources, excludes []string, upKbps, downKbps int64) []string {
	args := []string{"backup", "--json"}
	for _, pattern := range excludes {
		args = append(args, "--exclude", pattern)
	}
	if upKbps > 0 {
		args = append(args, "--limit-upload", strconv.FormatInt(upKbps, 10))
	}
	if downKbps > 0 {
		args = append(args, "--limit-download", strconv.FormatInt(downKbps, 10))
	}
	return append(args, sources...)
}

// resticSummaryMessage is the shape of the restic --json line with
// message_type "summary", the only one carrying the statistics.
type resticSummaryMessage struct {
	MessageType  string `json:"message_type"`
	SnapshotID   string `json:"snapshot_id"`
	FilesNew     int64  `json:"files_new"`
	FilesChanged int64  `json:"files_changed"`
	DataAdded    int64  `json:"data_added"`
	DataSize     int64  `json:"data_size"`
}

// summaryScanBuffer bounds one --json line: a summary line is short,
// but restic may emit long error messages on the same stream.
const summaryScanBuffer = 1 << 20

// parseResticSummary reads restic's --json output and returns the
// statistics of its summary message. Lines that are not JSON and
// messages of other types are skipped, so a run whose summary is
// missing still parses (ok is then false). The last summary wins, which
// matters only if restic ever emits more than one.
func parseResticSummary(stdout []byte) (BackupStats, bool) {
	var stats BackupStats
	var found bool
	scanner := bufio.NewScanner(bytes.NewReader(stdout))
	scanner.Buffer(make([]byte, 0, 64*1024), summaryScanBuffer)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var msg resticSummaryMessage
		if err := json.Unmarshal(line, &msg); err != nil {
			continue
		}
		if msg.MessageType != "summary" {
			continue
		}
		found = true
		stats = BackupStats{
			SnapshotID:   msg.SnapshotID,
			FilesNew:     msg.FilesNew,
			FilesChanged: msg.FilesChanged,
			BytesAdded:   msg.DataAdded,
			BytesTotal:   msg.DataSize,
		}
	}
	return stats, found
}

// writeResticOutput appends restic's stderr to the run log with the
// repository secrets scrubbed. restic writes its progress there; the
// message may quote paths and, in rare failures, backend responses.
func writeResticOutput(logFile *os.File, stderr []byte, repo Repo) {
	text := strings.TrimSpace(scrubSecrets(string(stderr), repo))
	if text == "" {
		return
	}
	logRunLine(logFile, "restic output:\n%s", text)
}

// logRunLine appends one timestamped line to a run log. Log write
// errors are ignored: the run itself must not fail because its log
// could not be written, and the run record is the authoritative
// outcome.
func logRunLine(logFile *os.File, format string, args ...interface{}) {
	if logFile == nil {
		return
	}
	fmt.Fprintf(logFile, "%s %s\n", time.Now().UTC().Format(time.RFC3339), fmt.Sprintf(format, args...))
}

// SweepStaleStaging removes the per-run staging directories left behind
// by a crash: every plan-* directory directly under base. It is meant
// to run once at startup, before any backup run can be in progress, so
// a directory a live run still needs cannot be removed. Directories
// that do not follow the plan-<id>-<timestamp> naming and anything else
// in base are left alone, and a missing base is not an error. It
// returns how many directories were removed.
func SweepStaleStaging(base string) (int, error) {
	entries, err := os.ReadDir(base)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("backup: read staging directory: %w", err)
	}
	removed := 0
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), stagingDirPrefix) {
			continue
		}
		if err := Cleanup(filepath.Join(base, entry.Name())); err != nil {
			return removed, fmt.Errorf("backup: remove stale staging directory %q: %w", entry.Name(), err)
		}
		removed++
	}
	return removed, nil
}
