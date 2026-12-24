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
// It returns ErrRunAlreadyRunning, recording nothing, while a run or
// another restore test of the plan is in progress. A run that starts
// during a test waits for it, so no scheduled backup is lost.
func (s *Service) RunRestoreTest(ctx context.Context, planID int64) (*models.BackupRestoreTest, error) {
	if s.sealer == nil {
		return nil, ErrBackupsDisabled
	}
	lock := s.restoreTestLock(planID)
	if !lock.TryLock() {
		return nil, ErrRunAlreadyRunning
	}
	defer lock.Unlock()
	if s.runInProgress(planID) {
		return nil, ErrRunAlreadyRunning
	}

	plan, err := s.db.GetBackupPlan(planID)
	if err != nil {
		return nil, fmt.Errorf("backup: get plan: %w", err)
	}
	if plan == nil {
		return nil, ErrPlanNotFound
	}
	repo, err := s.repoForID(plan.DestinationID)
	if err != nil {
		return nil, err
	}
	runs, err := s.db.ListBackupRuns(planID, 0)
	if err != nil {
		return nil, fmt.Errorf("backup: list runs: %w", err)
	}

	res := &models.BackupRestoreTest{PlanID: planID, TestedAt: time.Now().UTC()}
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
		ctx, cancel := context.WithTimeout(ctx, restoreTestTimeout)
		defer cancel()
		testErr = s.verifySample(ctx, repo, res)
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

// restoreTestLock returns the lock a restore test of the plan holds.
func (s *Service) restoreTestLock(planID int64) *sync.Mutex {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	if s.testLocks == nil {
		s.testLocks = make(map[int64]*sync.Mutex)
	}
	if s.testLocks[planID] == nil {
		s.testLocks[planID] = &sync.Mutex{}
	}
	return s.testLocks[planID]
}

func (s *Service) runInProgress(planID int64) bool {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	return s.runLocks[planID]
}

// waitRestoreTest blocks until no restore test of the plan is running.
// The caller has already marked the plan as running, so no new test
// starts afterwards.
func (s *Service) waitRestoreTest(planID int64) {
	lock := s.restoreTestLock(planID)
	lock.Lock()
	lock.Unlock() //nolint:staticcheck // empty critical section: only wait
}
