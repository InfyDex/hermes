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
	"slices"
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
//  1. the plan's pre-steps run into a empty staging directory
//     of the plan under stagingBase, and that directory is added to the sources;
//  2. `restic backup` runs with the resolved exclude patterns and the
//     plan's bandwidth limits, with --json so the summary can be
//     parsed;
//  3. the staging directory is removed whatever the outcome;
//  4. when the backup succeeded, the plan's retention policy is applied
//     with `restic forget` (see applyRetention); a failed forget leaves
//     the run ok and records the reason as its warning. A backup that
//     saved a snapshot but could not read some source files (restic
//     exit status 3) counts as succeeded, with that as a warning;
//  5. a backup_runs row is written (created before the work starts, so
//     a crash still leaves a row, and updated when the run ends) with
//     the statistics, the duration, the scrubbed error, the warning and
//     the log path;
//  6. everything that happens is appended to a log file under logsDir.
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
	run, err := s.runPlan(ctx, plan)
	if s.onRun != nil {
		s.onRun(plan, run, err)
	}
	return run, err
}

// OnRunFinished registers a hook that is called after every backup run,
// including one that failed before a run row was written (run is nil).
// It must be set before runs start and should not block.
func (s *Service) OnRunFinished(hook func(*models.BackupPlan, *models.BackupRun, error)) {
	s.onRun = hook
}

// runPlan is RunPlan for a loaded plan whose run lock is held.
func (s *Service) runPlan(ctx context.Context, plan *models.BackupPlan) (*models.BackupRun, error) {
	destination, err := s.Get(plan.DestinationID)
	if err != nil {
		return nil, err
	}
	repo, err := s.repoFor(destination)
	if err != nil {
		return nil, err
	}

	run, logFile, err := s.startRun(plan.ID)
	if err != nil {
		return nil, err
	}
	defer logFile.Close()
	phase := PhaseBackup
	if len(plan.PreSteps) > 0 {
		phase = PhasePreSteps
	}
	s.progress.Start(run.ID, plan.ID, phase)
	defer s.progress.Finish(run.ID)
	s.saveProgress(run.ID, true, logFile)
	logRunLine(logFile, "plan %q started (destination %q, sources %d, pre-steps %d)",
		plan.Name, destination.Location, len(plan.Sources), len(plan.PreSteps))

	retries := newRetryLog(logFile, repo)
	repo.onRetry = retries.line
	// Runs before logFile is closed; see also the flush before the
	// run is recorded.
	defer retries.flush()
	stats, warning, runErr := s.executePlan(ctx, plan, run.ID, repo, logFile)
	retries.flush()
	runErr = s.explainQuota(ctx, destination, runErr)
	errMessage := ""
	if runErr != nil {
		// The error may quote restic or pre-step output, which can
		// carry repository secrets: scrub before it is stored or
		// logged. The caller still gets the original, wrapped error.
		errMessage = strings.TrimSpace(scrubSecrets(runErr.Error(), repo))
	}

	// Retention only makes sense once the new snapshot is in the
	// repository, and a failed forget does not undo the backup: the run
	// stays ok and carries the reason as a warning.
	if runErr == nil && destination.Type == DestinationTypeFleet {
		// The receiver is append-only and prunes on its own side.
		logRunLine(logFile, "retention: left to the receiving peer, skipping restic forget")
	} else if runErr == nil {
		// forget needs the repository to itself, so wait for restore
		// tests. The lock is kept until the run is recorded, so a test
		// never picks a snapshot retention has just removed.
		if forgetArgs(plan.Retention, destination.Prune) != nil {
			s.setPhase(run.ID, PhaseRetention, "applying retention", logFile)
			lock := s.repoLock(plan.DestinationID)
			lock.Lock()
			defer lock.Unlock()
		}
		if retErr := s.applyRetention(ctx, plan, destination, repo, logFile); retErr != nil {
			reason := strings.TrimSpace(scrubSecrets(retErr.Error(), repo))
			logRunLine(logFile, "warning: retention failed: %s", reason)
			if warning != "" {
				warning += "; "
			}
			warning += reason
		}
	}

	if err := s.finishRun(run, logFile, errMessage, warning, stats); err != nil {
		return run, fmt.Errorf("backup: record run: %w", err)
	}
	return run, runErr
}

// executePlan runs the pre-steps and the restic backup of a plan and
// returns the parsed statistics, plus a scrubbed warning when the
// snapshot was saved but is incomplete. The staging directory is always
// removed. Failures are returned unwrapped by secrets so the caller can
// scrub them once, for both the log and the run record.
func (s *Service) executePlan(ctx context.Context, plan *models.BackupPlan, runID int64, repo Repo, logFile *os.File) (BackupStats, string, error) {
	if err := ctx.Err(); err != nil {
		return BackupStats{}, "", err
	}
	// Fail before dumping anything when the destination is dead.
	phase := PhaseBackup
	if len(plan.PreSteps) > 0 {
		phase = PhasePreSteps
	}
	s.setPhase(runID, phase, "checking destination", logFile)
	timeout := s.probeTimeout
	if timeout == 0 {
		timeout = defaultProbeTimeout
	}
	if err := s.restic.probe(ctx, repo, timeout); err != nil {
		return BackupStats{}, "", err
	}
	preSteps := s.preSteps
	preSteps.OnStep = func(step models.BackupPreStep) {
		s.setPhase(runID, PhasePreSteps, preStepLabel(step), logFile)
	}
	stagingDir, err := preSteps.Run(ctx, plan.ID, plan.PreSteps)
	if err != nil {
		return BackupStats{}, "", err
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
		return BackupStats{}, "", err
	}
	for _, warning := range warnings {
		logRunLine(logFile, "warning: %s", warning)
	}
	excludes, err := ResolveExcludes(plan.ExcludePresets, plan.Excludes)
	if err != nil {
		return BackupStats{}, "", err
	}

	args := buildBackupArgs(SourcesWithStaging(sources, stagingDir), includeStaging(excludes, stagingDir),
		plan.BandwidthUpKbps, plan.BandwidthDownKbps)
	args = slices.Insert(args, 1, "--host", snapshotHost, "--tag", planTag(plan))
	if repo.Type == DestinationTypeFleet {
		// The receiving node locks the repository while it checks and
		// prunes: wait instead of failing, longer than the receiver may
		// work on one repository (receiveCheckTimeout).
		args = slices.Insert(args, 1, "--retry-lock", fleetRetryLock)
	}
	logRunLine(logFile, "restic %s", strings.Join(args, " "))

	s.setPhase(runID, PhaseBackup, "backing up files", logFile)
	stdout, stderr, err := s.restic.Backup(ctx, repo, func(status ResticStatus) {
		s.progress.Update(runID, status)
		s.saveProgress(runID, false, logFile)
	}, args...)
	writeResticOutput(logFile, stderr, repo)
	stats, ok := parseResticSummary(stdout)
	if err != nil {
		// An incomplete backup only counts if restic says which snapshot
		// it saved; otherwise it is a failure like any other.
		if !errors.Is(err, errIncompleteBackup) || stats.SnapshotID == "" {
			return BackupStats{}, "", err
		}
		warning := strings.TrimSpace(scrubSecrets(err.Error(), repo))
		logRunLine(logFile, "warning: %s", warning)
		return stats, warning, nil
	}
	if !ok {
		logRunLine(logFile, "warning: restic reported no summary; recording no statistics")
	}
	return stats, "", nil
}

// snapshotHost is the host name of every snapshot. restic only takes
// the parent snapshot from the same host, and the default, the
// container id, changes whenever the container is recreated.
const snapshotHost = "hermes"

// fleetRetryLock is how long a Fleet backup waits for the receiver's
// lock.
const fleetRetryLock = "13h"

// setPhase moves a run to a phase and persists the change.
func (s *Service) setPhase(runID int64, phase ProgressPhase, step string, logFile *os.File) {
	s.progress.SetPhase(runID, phase, step)
	s.saveProgress(runID, true, logFile)
}

// saveProgress stores a snapshot of the run's progress on its record,
// when one is due (see Tracker.due). A failure is logged and does not
// affect the run.
func (s *Service) saveProgress(runID int64, force bool, logFile *os.File) {
	progress, ok := s.progress.due(runID, force)
	if !ok {
		return
	}
	// The file names only matter live: leave them out of the record.
	progress.CurrentFiles = []string{}
	data, err := json.Marshal(progress)
	if err == nil {
		err = s.db.SetBackupRunProgress(runID, string(data))
	}
	if err != nil {
		logRunLine(logFile, "warning: save progress: %v", err)
	}
}

// RunProgress returns the progress of a run: the live one while it is
// in flight, otherwise the last snapshot saved on its record. It
// reports false when there is neither.
func (s *Service) RunProgress(runID int64) (Progress, bool, error) {
	if progress, ok := s.progress.Get(runID); ok {
		return progress, true, nil
	}
	data, err := s.db.GetBackupRunProgress(runID)
	if err != nil || data == "" {
		return Progress{}, false, err
	}
	var progress Progress
	if err := json.Unmarshal([]byte(data), &progress); err != nil {
		return Progress{}, false, fmt.Errorf("backup: read saved progress: %w", err)
	}
	return progress, true, nil
}

// startRun creates the run's row and its log file, returning both. The
// row is written before any work happens, so a run that crashes the
// process still leaves a record; the log is named after the row id, so
// it can only be created once the insert has returned one.
func (s *Service) startRun(planID int64) (*models.BackupRun, *os.File, error) {
	now := time.Now().UTC()
	if err := os.MkdirAll(s.logsDir, 0o750); err != nil {
		return nil, nil, fmt.Errorf("backup: create log directory: %w", err)
	}
	run := &models.BackupRun{
		PlanID:    planID,
		StartedAt: now,
		Status:    models.BackupRunStatusRunning,
	}
	if err := s.db.CreateBackupRun(run); err != nil {
		return nil, nil, fmt.Errorf("backup: create run record: %w", err)
	}
	logPath, logFile, err := s.openRunLog(run)
	if err != nil {
		return nil, nil, err
	}
	run.LogPath = logPath
	if err := s.db.SetBackupRunLogPath(run.ID, logPath); err != nil {
		_ = logFile.Close()
		return nil, nil, fmt.Errorf("backup: record run log path: %w", err)
	}
	return run, logFile, nil
}

// openRunLog creates the run's log file, backup-<planID>-<runID>.log,
// with mode 0600. The name carries the run id, so every run gets its
// own log, a run links to its log by id and the retention prune can
// find a run's log by run id. The file is created exclusively: the name
// is unique per run, so a collision means something is already wrong
// and the run fails loudly instead of writing into another run's log.
func (s *Service) openRunLog(run *models.BackupRun) (string, *os.File, error) {
	logPath := filepath.Join(s.logsDir, fmt.Sprintf("backup-%d-%d.log", run.PlanID, run.ID))
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return "", nil, fmt.Errorf("backup: create run log: %w", err)
	}
	return logPath, logFile, nil
}

// finishRun writes the final state of a run: status, statistics,
// duration, scrubbed error, warning and log path. errMsg is already
// scrubbed by the caller and empty for a successful run; warning is
// scrubbed too and non-empty only when the run succeeded with a problem:
// an incomplete snapshot or a failed retention step.
func (s *Service) finishRun(run *models.BackupRun, logFile *os.File, errMsg, warning string, stats BackupStats) error {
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
	run.Warning = warning
	run.SnapshotID = stats.SnapshotID
	run.FilesNew = stats.FilesNew
	run.FilesChanged = stats.FilesChanged
	run.BytesAdded = stats.BytesAdded
	run.BytesTotal = stats.BytesTotal
	logRunLine(logFile, "run ok: snapshot %s, %d new / %d changed files, %d bytes added of %d total, %.1fs",
		run.SnapshotID, run.FilesNew, run.FilesChanged, run.BytesAdded, run.BytesTotal, run.DurationS)
	if warning != "" {
		logRunLine(logFile, "run ok with warning: %s", warning)
	}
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
	TotalBytes   int64  `json:"total_bytes_processed"`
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
			BytesTotal:   msg.TotalBytes,
		}
	}
	return stats, found
}

// writeResticOutput appends restic's messages to the run log with the
// repository secrets scrubbed. They may quote paths and, in rare
// failures, backend responses.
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

// SweepStaleStaging removes the staging directories left behind
// by a crash: every plan-* directory directly under base. It is meant
// to run once at startup, before any backup run can be in progress, so
// a directory a live run still needs cannot be removed. Directories
// that do not follow the plan-<id> naming and anything else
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
