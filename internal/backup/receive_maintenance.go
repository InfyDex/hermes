package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/hermes-scheduler/hermes/internal/database"
	"github.com/hermes-scheduler/hermes/internal/models"
)

// staleLockAge is the age from which restic considers a lock abandoned;
// a live restic refreshes its lock every few minutes.
const staleLockAge = 30 * time.Minute

// MaintenanceStore is what receiver maintenance reads and writes.
type MaintenanceStore interface {
	GetReceiveSettings() (models.ReceiveSettings, error)
	ListReceiveRepos() ([]models.ReceiveRepo, error)
	GetReceiveMaintenance(repoID int64) (*models.ReceiveMaintenance, error)
	SaveReceiveMaintenance(m *models.ReceiveMaintenance) error
}

var _ MaintenanceStore = (*database.DB)(nil)

// Maintainer checks, and where allowed prunes, the repositories held
// for Fleet peers. It relies on restic's repository locks to stay out
// of the way of a peer that is backing up.
type Maintainer struct {
	Store  MaintenanceStore
	Sealer *Sealer // nil when no backup key is set
	Restic Restic
	// RepoDir locates a repository on disk; see ReceiveServer.RepoDir.
	RepoDir func(*models.ReceiveRepo) string
	// Restart, if set, is called after a prune so that the quota of the
	// user's rest-server sees the freed space.
	Restart func(username string) error
	// OnResult, if set, is called with each recorded result.
	OnResult func(models.ReceiveRepo, models.ReceiveMaintenance)

	mu sync.Mutex
}

// Run maintains every repository once. It does nothing while receiving
// is off or while a previous Run is still going. Failures of single
// repositories are recorded, not returned.
func (m *Maintainer) Run(ctx context.Context) error {
	if !m.mu.TryLock() {
		return nil
	}
	defer m.mu.Unlock()

	settings, err := m.Store.GetReceiveSettings()
	if err != nil {
		return fmt.Errorf("read receive settings: %w", err)
	}
	if !settings.Enabled {
		return nil
	}
	repos, err := m.Store.ListReceiveRepos()
	if err != nil {
		return fmt.Errorf("list receive repositories: %w", err)
	}
	var errs []error
	for _, repo := range repos {
		if ctx.Err() != nil {
			break
		}
		if err := m.maintain(ctx, repo); err != nil {
			errs = append(errs, fmt.Errorf("user %q: %w", repo.Username, err))
		}
	}
	return errors.Join(errs...)
}

func (m *Maintainer) maintain(ctx context.Context, repo models.ReceiveRepo) error {
	previous, err := m.Store.GetReceiveMaintenance(repo.ID)
	if err != nil {
		return err
	}
	dir := m.RepoDir(&repo)
	if _, err := os.Stat(filepath.Join(dir, "config")); errors.Is(err, fs.ErrNotExist) &&
		(previous == nil || previous.LastOKAt == nil) {
		return nil // the peer has not initialised it yet
	}

	result := models.ReceiveMaintenance{RepoID: repo.ID}
	if previous != nil {
		result.LastOKAt, result.PrunedAt = previous.LastOKAt, previous.PrunedAt
	}
	pruned := false
	if repo.SealedRepoPassword == "" {
		result.Status, result.Message = verifyFiles(ctx, dir)
	} else {
		result.Status, result.Message, pruned = m.checkAndPrune(ctx, repo, dir)
	}
	if ctx.Err() != nil {
		return nil // shutting down: the outcome says nothing about the repository
	}

	result.CheckedAt = time.Now().UTC()
	if result.Status == models.ReceiveCheckOK {
		result.LastOKAt = &result.CheckedAt
	}
	if pruned {
		result.PrunedAt = &result.CheckedAt
		if m.Restart != nil && repo.QuotaBytes > 0 {
			if err := m.Restart(repo.Username); err != nil {
				log.Printf("Warning: restart after prune of %q: %v", repo.Username, err)
			}
		}
	}
	if result.Status == models.ReceiveCheckFailed {
		log.Printf("Warning: maintenance of received repository %q: %s", repo.Username, result.Message)
	}
	if err := m.Store.SaveReceiveMaintenance(&result); err != nil {
		return err
	}
	if m.OnResult != nil {
		m.OnResult(repo, result)
	}
	return nil
}

// checkAndPrune runs restic with the password the peer shared: check,
// then forget with prune when the receiver has a retention for it. A
// repository that fails the check is never pruned.
func (m *Maintainer) checkAndPrune(ctx context.Context, repo models.ReceiveRepo, dir string) (status, message string, pruned bool) {
	if m.Sealer == nil {
		return models.ReceiveCheckFailed, "HERMES_BACKUP_KEY is not set", false
	}
	password, err := m.Sealer.Open(repo.SealedRepoPassword)
	if err != nil {
		return models.ReceiveCheckFailed, "the shared repository password cannot be opened", false
	}
	local := Repo{Type: "local", Location: dir, Password: password}

	if err := m.restic(ctx, local, "check"); err != nil {
		status, message = maintenanceFailure(err)
		return status, message, false
	}
	args := forgetArgs(repo.Retention, true)
	if args == nil {
		return models.ReceiveCheckOK, "check passed", false
	}
	if err := m.restic(ctx, local, args...); err != nil {
		status, message = maintenanceFailure(err)
		return status, message, false
	}
	return models.ReceiveCheckOK, "check passed, pruned", true
}

var errRepoLocked = errors.New("repository is locked")

// restic runs one command. A locked repository is retried once after
// `restic unlock`, which removes only stale locks, such as those left
// by a peer that crashed during a backup.
func (m *Maintainer) restic(ctx context.Context, repo Repo, args ...string) error {
	for attempt := 0; ; attempt++ {
		_, stderr, err := m.Restic.run(ctx, repo, args...)
		if err == nil {
			return nil
		}
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != resticExitLocked {
			// Scrubbed by runErr; the tail bounds what is stored.
			return errors.New(scrubbedTail([]byte(runErr(ctx, args[0], stderr, err, repo).Error()), repo))
		}
		if attempt > 0 {
			return errRepoLocked
		}
		if _, stderr, err := m.Restic.run(ctx, repo, "unlock"); err != nil {
			return runErr(ctx, "unlock", stderr, err, repo)
		}
	}
}

func maintenanceFailure(err error) (status, message string) {
	if errors.Is(err, errRepoLocked) {
		return models.ReceiveCheckLocked, "the repository is in use"
	}
	return models.ReceiveCheckFailed, err.Error()
}

var repoFileName = regexp.MustCompile(`^[0-9a-f]{64}$`)

// verifyFiles checks a repository without its password: restic names
// every file but config after the SHA-256 of its content, so damaged or
// altered files show up. It cannot tell that a file is missing, apart
// from the config and keys a repository cannot do without.
func verifyFiles(ctx context.Context, dir string) (status, message string) {
	locks, err := os.ReadDir(filepath.Join(dir, "locks"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return models.ReceiveCheckFailed, "the locks cannot be read"
	}
	for _, lock := range locks {
		if info, err := lock.Info(); err == nil && time.Since(info.ModTime()) < staleLockAge {
			return models.ReceiveCheckLocked, "the repository is in use"
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "config")); err != nil {
		return models.ReceiveCheckFailed, "the repository config is missing"
	}

	var damaged []string
	count, keys := 0, 0
	for _, sub := range []string{"keys", "snapshots", "index", "data"} {
		err := filepath.WalkDir(filepath.Join(dir, sub), func(path string, d fs.DirEntry, err error) error {
			if err == nil {
				err = ctx.Err()
			}
			// Other names are uploads in progress, not repository files.
			if err != nil || !d.Type().IsRegular() || !repoFileName.MatchString(d.Name()) {
				return err
			}
			sum, err := hashFile(path)
			if errors.Is(err, fs.ErrNotExist) {
				return nil // removed by the peer's restic meanwhile
			}
			if err != nil {
				return err
			}
			count++
			if sub == "keys" {
				keys++
			}
			if sum != d.Name() {
				damaged = append(damaged, sub+"/"+d.Name()[:8])
			}
			return nil
		})
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return models.ReceiveCheckFailed, "the repository files cannot be read"
		}
	}
	switch {
	case len(damaged) > 0:
		shown := damaged
		if len(shown) > 5 {
			shown = shown[:5]
		}
		return models.ReceiveCheckFailed, fmt.Sprintf("%d damaged files, such as %s", len(damaged), strings.Join(shown, ", "))
	case keys == 0:
		return models.ReceiveCheckFailed, "the repository has no key"
	}
	return models.ReceiveCheckOK, fmt.Sprintf("%d files match their checksums (no password shared)", count)
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
