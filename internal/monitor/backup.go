package monitor

import (
	"context"
	"fmt"
	"time"

	"github.com/hermes-scheduler/hermes/internal/models"
)

// BackupRunResult is the result of a finished backup run of plan. A nil
// run with an error means the backup failed before a run could be
// recorded. Error and warning texts are left out on purpose: they quote
// tool output, which can carry credentials.
func BackupRunResult(plan *models.BackupPlan, run *models.BackupRun, runErr error) Result {
	r := Result{
		Key:  fmt.Sprintf("backup-plan:%d:run", plan.ID),
		Name: fmt.Sprintf("Backup %q", plan.Name),
	}
	switch {
	case run == nil && runErr != nil:
		r.Level, r.Message = Crit, "The backup could not be started. See the server log."
	case run == nil:
		r.Level, r.Message = OK, "The backup succeeded."
	case run.Status == models.BackupRunStatusFailed || runErr != nil:
		r.Level, r.Message = Crit, fmt.Sprintf("Run %d failed. See the run log.", run.ID)
	case run.Warning != "":
		r.Level, r.Message = Warn, fmt.Sprintf("Run %d finished with warnings. See the run log.", run.ID)
	default:
		r.Level, r.Message = OK, fmt.Sprintf("Run %d succeeded.", run.ID)
	}
	return r
}

// RestoreTestResult is the result of a finished restore test of plan. A
// nil test with an error means it failed before a result was recorded.
// A skipped test proves nothing either way, so report is false. As in
// BackupRunResult, error texts are left out.
func RestoreTestResult(plan *models.BackupPlan, test *models.BackupRestoreTest, testErr error) (r Result, report bool) {
	r = Result{
		Key:  fmt.Sprintf("backup-plan:%d:restore-test", plan.ID),
		Name: fmt.Sprintf("Restore test of %q", plan.Name),
	}
	switch {
	case test == nil && testErr != nil:
		r.Level, r.Message = Crit, "The restore test could not be run. See the server log."
	case test == nil || test.Status == models.RestoreTestSkipped:
		return r, false
	case test.Status == models.RestoreTestFailed:
		r.Level, r.Message = Crit, "The restore test failed. See the plan history."
	default:
		r.Level, r.Message = OK, "The restore test succeeded."
	}
	return r, true
}

// BackupStore is the data BackupRuns reads.
type BackupStore interface {
	ListBackupPlans() ([]models.BackupPlan, error)
	ListBackupRuns(planID int64, limit int) ([]models.BackupRun, error)
	LatestBackupRestoreTest(planID int64) (*models.BackupRestoreTest, error)
}

// BackupRuns reports the enabled plans whose latest finished run failed
// or had warnings, such as a run interrupted by a crash, or whose latest
// restore test failed. It never reports ok: only a finished run proves a recovery, because a backup
// that could not be started leaves no run behind.
type BackupRuns struct {
	Store BackupStore
}

// Run implements Check.
func (c BackupRuns) Run(context.Context) ([]Result, error) {
	plans, err := c.Store.ListBackupPlans()
	if err != nil {
		return nil, fmt.Errorf("monitor: list backup plans: %w", err)
	}
	var results []Result
	for i := range plans {
		if !plans[i].Enabled {
			continue
		}
		runs, err := c.Store.ListBackupRuns(plans[i].ID, 0)
		if err != nil {
			return results, fmt.Errorf("monitor: list backup runs: %w", err)
		}
		for j := range runs {
			if runs[j].Status == models.BackupRunStatusRunning {
				continue
			}
			if r := BackupRunResult(&plans[i], &runs[j], nil); r.Level != OK {
				results = append(results, r)
			}
			break
		}
		if !plans[i].RestoreTest {
			continue
		}
		test, err := c.Store.LatestBackupRestoreTest(plans[i].ID)
		if err != nil {
			return results, fmt.Errorf("monitor: get restore test: %w", err)
		}
		if r, report := RestoreTestResult(&plans[i], test, nil); report && r.Level != OK {
			results = append(results, r)
		}
	}
	return results, nil
}

// receiveOverdue is how long a repository held for a peer may go
// unchecked, because it is always in use, before that is worth a warning.
const receiveOverdue = 14 * 24 * time.Hour

// ReceiveRepoResult is the result of the maintenance of the repository
// held for peer. A repository that was merely in use proves nothing
// either way, so report is false until it has gone unchecked too long.
func ReceiveRepoResult(peer string, repo models.ReceiveRepo, m models.ReceiveMaintenance) (r Result, report bool) {
	r = Result{
		Key:  fmt.Sprintf("receive-repo:%d:maintenance", repo.ID),
		Name: fmt.Sprintf("Backups received from %q", peer),
	}
	switch m.Status {
	case models.ReceiveCheckOK:
		r.Level, r.Message = OK, "The repository check succeeded."
	case models.ReceiveCheckFailed:
		r.Level, r.Message = Crit, "The repository check or prune failed. See the server log."
	default:
		since := repo.CreatedAt
		if m.LastOKAt != nil {
			since = *m.LastOKAt
		}
		if m.CheckedAt.Sub(since) < receiveOverdue {
			return r, false
		}
		r.Level, r.Message = Warn, "The repository has been in use at every check for two weeks or more."
	}
	return r, true
}
