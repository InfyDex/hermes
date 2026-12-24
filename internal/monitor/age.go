package monitor

import (
	"context"
	"fmt"
	"time"

	"github.com/hermes-scheduler/hermes/internal/models"
)

// DefaultBackupMaxAge suits nightly plans with room for one missed run.
const DefaultBackupMaxAge = 48 * time.Hour

// AgeStore is the data BackupAge reads.
type AgeStore interface {
	ListBackupPlans() ([]models.BackupPlan, error)
	ListBackupRuns(planID int64, limit int) ([]models.BackupRun, error)
}

// BackupAge checks that every enabled plan had a successful run lately.
// A plan that never succeeded is measured from its creation, so a new
// plan is not reported as stale before its first run is due.
type BackupAge struct {
	Store AgeStore
	// MaxAge applies to plans without their own entry in PlanMaxAge;
	// 0 means DefaultBackupMaxAge.
	MaxAge     time.Duration
	PlanMaxAge map[int64]time.Duration
	Now        func() time.Time // nil means time.Now
}

// Run implements Check.
func (c BackupAge) Run(context.Context) ([]Result, error) {
	plans, err := c.Store.ListBackupPlans()
	if err != nil {
		return nil, fmt.Errorf("monitor: list backup plans: %w", err)
	}
	now := time.Now()
	if c.Now != nil {
		now = c.Now()
	}
	var results []Result
	for _, p := range plans {
		if !p.Enabled {
			continue
		}
		maxAge := c.PlanMaxAge[p.ID]
		if maxAge <= 0 {
			maxAge = c.MaxAge
		}
		if maxAge <= 0 {
			maxAge = DefaultBackupMaxAge
		}
		runs, err := c.Store.ListBackupRuns(p.ID, 0)
		if err != nil {
			return results, fmt.Errorf("monitor: list backup runs: %w", err)
		}
		since, succeeded := p.CreatedAt, false
		for _, run := range runs { // newest first
			if run.Status == models.BackupRunStatusOK {
				since, succeeded = run.StartedAt, true
				if run.FinishedAt.Valid {
					since = run.FinishedAt.Time
				}
				break
			}
		}
		r := Result{
			Key:  fmt.Sprintf("backup-plan:%d:age", p.ID),
			Name: fmt.Sprintf("Backup age of %q", p.Name),
		}
		switch {
		case now.Sub(since) <= maxAge:
			r.Level, r.Message = OK, "No backup is overdue."
		case succeeded:
			r.Level = Crit
			r.Message = fmt.Sprintf("The last successful run was on %s, more than %s ago.", since.UTC().Format(time.RFC3339), maxAge)
		default:
			r.Level = Crit
			r.Message = fmt.Sprintf("The plan has had no successful run in more than %s.", maxAge)
		}
		results = append(results, r)
	}
	return results, nil
}
