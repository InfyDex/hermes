package backup

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/hermes-scheduler/hermes/internal/models"
)

// Bounds of a restore test: it checks a small sample, not the whole
// snapshot.
const (
	restoreTestMaxFiles     = 5
	restoreTestMaxFileBytes = 10 << 20
	restoreTestMaxBytes     = 20 << 20
	restoreTestMaxListings  = 50
	restoreTestTimeout      = 5 * time.Minute
)

// ErrRestoreTestFailed is returned by RunRestoreTest, with the record,
// when the sample could not be read back or had the wrong size.
var ErrRestoreTestFailed = errors.New("backup: restore test failed")

// RunRestoreTest reads a sample of files from the snapshot of the
// plan's latest successful run, verifies their sizes, discards the
// data and records the outcome. A plan with no snapshot or no file
// within the sample bounds is recorded as skipped.
//
// A test may overlap backup runs, but not the retention step of any
// plan sharing the destination: each waits for the other. A second test
// of the same plan returns ErrRunAlreadyRunning, and a cancelled ctx
// returns its error; neither records anything.
func (s *Service) RunRestoreTest(ctx context.Context, planID int64) (*models.BackupRestoreTest, error) {
	if s.sealer == nil {
		return nil, ErrBackupsDisabled
	}
	if !s.acquireRestoreTest(planID) {
		return nil, ErrRunAlreadyRunning
	}
	defer s.releaseRestoreTest(planID)
	return s.runRestoreTest(ctx, planID)
}

// StartRestoreTest is RunRestoreTest in the background; done, when not
// nil, receives the outcome. Unlike a scheduled test it is refused with
// ErrRunAlreadyRunning not only while a test of the plan is in flight
// but also while a backup run of it is. That is checked before
// StartRestoreTest returns.
func (s *Service) StartRestoreTest(ctx context.Context, planID int64, done func(*models.BackupRestoreTest, error)) error {
	if s.sealer == nil {
		return ErrBackupsDisabled
	}
	if !s.acquireManualRestoreTest(planID) {
		return ErrRunAlreadyRunning
	}
	go func() {
		res, err := s.runRestoreTest(ctx, planID)
		s.releaseRestoreTest(planID)
		if done != nil {
			done(res, err)
		}
	}()
	return nil
}

// RestoreTestRunning reports whether a restore test of the plan is in
// flight in this process.
func (s *Service) RestoreTestRunning(planID int64) bool {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	return s.testing[planID]
}

// runRestoreTest is RunRestoreTest with the plan marked as under test.
func (s *Service) runRestoreTest(ctx context.Context, planID int64) (*models.BackupRestoreTest, error) {
	plan, err := s.db.GetBackupPlan(planID)
	if err != nil {
		return nil, fmt.Errorf("backup: get plan: %w", err)
	}
	if plan == nil {
		return nil, ErrPlanNotFound
	}
	res, err := s.restoreTest(ctx, plan)
	if s.onRestoreTest != nil && ctx.Err() == nil {
		s.onRestoreTest(plan, res, err)
	}
	return res, err
}

// OnRestoreTestFinished registers a hook that is called after every
// restore test of an existing plan that was not cancelled, including one
// that failed before a result was recorded (the result is nil). It must
// be set before tests start and should not block.
func (s *Service) OnRestoreTestFinished(hook func(*models.BackupPlan, *models.BackupRestoreTest, error)) {
	s.onRestoreTest = hook
}

// restoreTest is RunRestoreTest for a loaded plan.
func (s *Service) restoreTest(ctx context.Context, plan *models.BackupPlan) (*models.BackupRestoreTest, error) {
	repo, err := s.repoForID(plan.DestinationID)
	if err != nil {
		return nil, err
	}
	// Held from before the snapshot is picked, so retention cannot
	// remove it during the test.
	lock := s.repoLock(plan.DestinationID)
	lock.RLock()
	defer lock.RUnlock()
	runs, err := s.db.ListBackupRuns(plan.ID, 0)
	if err != nil {
		return nil, fmt.Errorf("backup: list runs: %w", err)
	}

	res := &models.BackupRestoreTest{PlanID: plan.ID, TestedAt: time.Now().UTC()}
	for _, run := range runs {
		if run.Status == models.BackupRunStatusOK && run.SnapshotID != "" {
			res.SnapshotID = run.SnapshotID
			break
		}
	}

	var testErr error
	if res.SnapshotID == "" {
		res.Status, res.Error = models.RestoreTestSkipped, "no snapshot to test"
	} else {
		sampleCtx, cancel := context.WithTimeout(ctx, restoreTestTimeout)
		defer cancel()
		testErr = s.verifySample(sampleCtx, repo, res)
		// An interrupted test says nothing about the backup.
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		switch {
		case testErr != nil:
			res.Status = models.RestoreTestFailed
			res.Error = strings.TrimSpace(scrubSecrets(testErr.Error(), repo))
			testErr = fmt.Errorf("%w: %s", ErrRestoreTestFailed, res.Error)
		case res.Files == 0:
			res.Status, res.Error = models.RestoreTestSkipped, "no file within the sample limits"
		default:
			res.Status = models.RestoreTestOK
		}
	}
	if err := s.db.CreateBackupRestoreTest(res); err != nil {
		return nil, fmt.Errorf("backup: record restore test: %w", err)
	}
	return res, testErr
}

// verifySample walks the snapshot breadth first and dumps the first
// files that fit the bounds, counting what was verified into res.
func (s *Service) verifySample(ctx context.Context, repo Repo, res *models.BackupRestoreTest) error {
	dirs := []string{"/"}
	for listed := 0; len(dirs) > 0 && listed < restoreTestMaxListings; listed++ {
		entries, err := s.restic.ListFiles(ctx, repo, res.SnapshotID, dirs[0])
		if err != nil {
			return err
		}
		dirs = dirs[1:]
		for _, e := range entries {
			switch {
			case e.Type == "dir":
				dirs = append(dirs, e.Path)
			case e.Type == "file" && e.Size <= restoreTestMaxFileBytes && res.Bytes+e.Size <= restoreTestMaxBytes:
				var n byteCounter
				if err := s.restic.Dump(ctx, repo, res.SnapshotID, e.Path, false, &n); err != nil {
					return err
				}
				if int64(n) != e.Size {
					return fmt.Errorf("size mismatch for %q: got %d bytes, want %d", e.Path, n, e.Size)
				}
				res.Files++
				res.Bytes += e.Size
				if res.Files >= restoreTestMaxFiles {
					return nil
				}
			}
		}
	}
	return nil
}

// byteCounter discards what is written to it and counts the bytes.
type byteCounter int64

func (c *byteCounter) Write(p []byte) (int, error) {
	*c += byteCounter(len(p))
	return len(p), nil
}

// acquireRestoreTest marks a restore test of the plan as in flight.
func (s *Service) acquireRestoreTest(planID int64) bool {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	return s.markTestingLocked(planID)
}

// acquireManualRestoreTest is acquireRestoreTest, refused while a
// backup run of the plan is in flight.
func (s *Service) acquireManualRestoreTest(planID int64) bool {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	return !s.runLocks[planID] && s.markTestingLocked(planID)
}

// markTestingLocked is acquireRestoreTest with runMu held.
func (s *Service) markTestingLocked(planID int64) bool {
	if s.testing == nil {
		s.testing = make(map[int64]bool)
	}
	if s.testing[planID] {
		return false
	}
	s.testing[planID] = true
	return true
}

func (s *Service) releaseRestoreTest(planID int64) {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	delete(s.testing, planID)
}

// repoLock returns the lock of a destination's repository: restore
// tests share it, retention holds it exclusively.
func (s *Service) repoLock(destinationID int64) *sync.RWMutex {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	if s.repoLocks == nil {
		s.repoLocks = make(map[int64]*sync.RWMutex)
	}
	if s.repoLocks[destinationID] == nil {
		s.repoLocks[destinationID] = &sync.RWMutex{}
	}
	return s.repoLocks[destinationID]
}
