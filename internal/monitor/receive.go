package monitor

import (
	"fmt"
	"time"

	"github.com/hermes-scheduler/hermes/internal/models"
)

// receiveLockedMaxAge is how long a received repository may go without a
// successful check because it is always locked, before that is alerted.
const receiveLockedMaxAge = 7 * 24 * time.Hour

// ReceiveCheckResult is the result of the check of the repository held
// for the named peer. A skipped check, or one postponed by a lock for a
// short while, proves nothing either way, so report is false.
func ReceiveCheckResult(peer string, repo models.ReceiveRepo, check models.ReceiveCheck) (r Result, report bool) {
	r = Result{
		Key:  fmt.Sprintf("receive-repo:%d:check", repo.PeerID),
		Name: fmt.Sprintf("Backup repository of peer %q", peer),
	}
	since := check.LastOKAt
	if since.IsZero() {
		since = repo.CreatedAt
	}
	switch {
	case check.Status == models.ReceiveCheckOK:
		r.Level, r.Message = OK, "The repository check succeeded."
		if check.IntegrityOnly {
			r.Message = "The repository files match their checksums. Missing files are not detected."
		}
	case check.Status == models.ReceiveCheckFailed:
		r.Level, r.Message = Crit, "The repository check or prune failed. See the server log."
		if check.IntegrityOnly {
			r.Message = "The repository integrity verification failed. See the server log."
		}
	case check.Status == models.ReceiveCheckLocked && check.CheckedAt.Sub(since) > receiveLockedMaxAge:
		r.Level, r.Message = Warn, "The repository has been locked at every check for over a week."
	default:
		return r, false
	}
	return r, true
}
