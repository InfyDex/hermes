package backup

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/hermes-scheduler/hermes/internal/database"
	"github.com/hermes-scheduler/hermes/internal/models"
)

const (
	resticExitLocked = 11
	// receiveCheckTimeout bounds the work on one repository, so that a
	// hung one does not block the following runs for ever.
	receiveCheckTimeout = 12 * time.Hour
)

var (
	errRepoLocked         = errors.New("the repository is locked")
	errRepoNotInitialised = errors.New("the repository is not initialised")
)

// lockWait is how long restic waits for a running backup to finish.
var lockWait = "10m"

// maintain runs a restic command that needs the repository lock. A lock
// left behind by a dead process is removed and the command retried:
// `restic unlock` only removes stale locks, never those of a running
// backup.
func (r Restic) maintain(ctx context.Context, repo Repo, args ...string) error {
	args = append(args, "--retry-lock", lockWait)
	for attempt := 0; ; attempt++ {
		_, stderr, err := r.run(ctx, repo, args...)
		if err == nil {
			return nil
		}
		var exit *exec.ExitError
		if ctx.Err() == nil && errors.As(err, &exit) {
			switch exit.ExitCode() {
			case resticExitNotInitialised:
				return errRepoNotInitialised
			case resticExitLocked:
				if attempt > 0 {
					return errRepoLocked
				}
				if _, stderr, err := r.run(ctx, repo, "unlock"); err != nil {
					return runErr(ctx, "unlock", stderr, err, repo)
				}
				continue
			}
		}
		// The end of the output names the problem.
		if tail := scrubbedTail(stderr, repo); tail != "" {
			err = errors.New(tail)
		}
		return runErr(ctx, args[0], nil, err, repo)
	}
}

// ReceiveCheckStore is what the checker reads and writes.
type ReceiveCheckStore interface {
	GetReceiveSettings() (models.ReceiveSettings, error)
	ListReceiveRepos() ([]models.ReceiveRepo, error)
	GetReceiveRepo(id int64) (*models.ReceiveRepo, error)
	GetReceiveCheck(repoID int64) (*models.ReceiveCheck, error)
	SaveReceiveCheck(models.ReceiveCheck) error
}

var _ ReceiveCheckStore = (*database.DB)(nil)

// ReceiveChecker checks the repositories received from peers and applies
// their retention. It works on the files directly, because the server
// the peers write to is append-only. Both need the repository password;
// if the peer does not share it, only the files' checksums are verified.
type ReceiveChecker struct {
	Store  ReceiveCheckStore
	Sealer *Sealer // nil when no backup key is set
	Restic Restic
	// RepoDir locates a repository on disk; see ReceiveServer.RepoDir.
	RepoDir func(*models.ReceiveRepo) string
	// Pruned, if set, is called after a prune, so that the quota sees
	// the freed space; see ReceiveServer.Restart.
	Pruned func(username string) error
	// OnFinished, if set, is told the result of each repository.
	OnFinished func(models.ReceiveRepo, models.ReceiveCheck)
}

// Run checks every repository, one after the other, unless receiving is
// off. A failing repository does not hold back the others. Nothing is
// recorded for a check cut short by ctx.
func (c *ReceiveChecker) Run(ctx context.Context) error {
	settings, err := c.Store.GetReceiveSettings()
	if err != nil {
		return fmt.Errorf("read receive settings: %w", err)
	}
	if !settings.Enabled {
		return nil
	}
	repos, err := c.Store.ListReceiveRepos()
	if err != nil {
		return fmt.Errorf("list receive repositories: %w", err)
	}
	var errs []error
	for _, repo := range repos {
		previous, err := c.Store.GetReceiveCheck(repo.ID)
		if err != nil {
			errs = append(errs, fmt.Errorf("read check of %q: %w", repo.Username, err))
			continue
		}
		check := models.ReceiveCheck{RepoID: repo.ID, PeerID: repo.PeerID}
		if previous != nil {
			check.LastOKAt, check.PrunedAt = previous.LastOKAt, previous.PrunedAt
		}
		repoCtx, cancel := context.WithTimeout(ctx, receiveCheckTimeout)
		c.checkRepo(repoCtx, repo, &check)
		cancel()
		if ctx.Err() != nil {
			return errors.Join(append(errs, ctx.Err())...)
		}
		check.CheckedAt = time.Now().UTC()
		if check.Status == models.ReceiveCheckOK {
			check.LastOKAt = check.CheckedAt
		} else {
			log.Printf("Receive check of %q: %s: %s", repo.Username, check.Status, check.Message)
		}
		if err := c.Store.SaveReceiveCheck(check); err != nil {
			errs = append(errs, fmt.Errorf("save check of %q: %w", repo.Username, err))
		}
		if c.OnFinished != nil {
			c.OnFinished(repo, check)
		}
	}
	return errors.Join(errs...)
}

// checkRepo runs `restic check` and, if the repository is sound and has
// a retention, `restic forget --prune`. Without a shared password it
// runs verifyFiles instead. It sets Status, Message, IntegrityOnly and
// PrunedAt.
func (c *ReceiveChecker) checkRepo(ctx context.Context, r models.ReceiveRepo, check *models.ReceiveCheck) {
	set := func(status, message string) { check.Status, check.Message = status, message }
	if r.SealedRepoPassword == "" {
		dir := c.RepoDir(&r)
		if _, err := os.Stat(filepath.Join(dir, "config")); errors.Is(err, fs.ErrNotExist) && check.LastOKAt.IsZero() {
			set(models.ReceiveCheckSkipped, "The repository is not initialised yet.")
			return
		}
		check.IntegrityOnly = true
		set(verifyFiles(ctx, dir))
		return
	}
	if c.Sealer == nil {
		set(models.ReceiveCheckFailed, "HERMES_BACKUP_KEY is not set.")
		return
	}
	password, err := c.Sealer.Open(r.SealedRepoPassword)
	if err != nil {
		set(models.ReceiveCheckFailed, "The shared repository password cannot be decrypted.")
		return
	}
	repo := Repo{Type: DestinationTypeLocal, Location: c.RepoDir(&r), Password: password}
	fail := func(err error) {
		switch {
		case errors.Is(err, errRepoLocked):
			set(models.ReceiveCheckLocked, "The repository is in use.")
		case errors.Is(err, errRepoNotInitialised) && check.LastOKAt.IsZero():
			set(models.ReceiveCheckSkipped, "The repository is not initialised yet.")
		default:
			set(models.ReceiveCheckFailed, strings.TrimSpace(scrubSecrets(err.Error(), repo)))
		}
	}
	if err := c.Restic.maintain(ctx, repo, "check"); err != nil {
		fail(err)
		return
	}
	set(models.ReceiveCheckOK, "")

	// The check can take hours: the peer may have withdrawn the
	// password or the retention may have changed meanwhile.
	current, err := c.Store.GetReceiveRepo(r.ID)
	if err != nil {
		fail(err)
		return
	}
	if current == nil || current.SealedRepoPassword != r.SealedRepoPassword {
		return
	}
	args := forgetArgs(current.Retention, true)
	if args == nil {
		return
	}
	// Only snapshots with a plan tag are forgotten, each plan on its
	// own: untagged ones cannot be told apart by plan.
	snapshots, err := c.Restic.Snapshots(ctx, repo, SnapshotFilter{})
	if err != nil {
		fail(err)
		return
	}
	tags := planTags(snapshots)
	if len(tags) == 0 {
		return
	}
	err = c.Restic.maintain(ctx, repo, scopeForget(args, tags)...)
	if err != nil {
		fail(err)
	} else {
		check.PrunedAt = time.Now().UTC()
	}
	// Even a failed prune may have freed space.
	if c.Pruned != nil && !errors.Is(err, errRepoLocked) {
		if err := c.Pruned(r.Username); err != nil {
			log.Printf("Warning: restart receive server of %q: %v", r.Username, err)
		}
	}
}
