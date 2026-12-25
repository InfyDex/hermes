package backup

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/hermes-scheduler/hermes/internal/database"
	"github.com/hermes-scheduler/hermes/internal/models"
)

// Destination types accepted by the service.
const (
	DestinationTypeLocal = "local"
	DestinationTypeS3    = "s3"
	DestinationTypeFleet = "fleet"
)

// ErrBackupsDisabled is returned by the operations that seal or open
// destination secrets (Create, Update, Test, Init) when no backup key
// is configured. Get, List and Delete keep working without a key.
var ErrBackupsDisabled = errors.New("backup: backups are disabled (set HERMES_BACKUP_KEY)")

// ErrDestinationNotFound is returned when a destination ID does not
// exist.
var ErrDestinationNotFound = errors.New("backup: destination not found")

// ErrInvalidDestination marks a validation failure: the input is
// malformed, which callers map to a client error rather than a server
// fault.
var ErrInvalidDestination = errors.New("backup: invalid destination")

// ErrDuplicateName marks a destination name that collides with an
// existing destination.
var ErrDuplicateName = errors.New("backup: destination name already exists")

// DefaultTestTimeout bounds Test and Init when the caller's context
// has no deadline: restic retries unreachable backends for a long
// time, so a deadline-less call would otherwise hang.
const DefaultTestTimeout = 60 * time.Second

// DestinationInput carries the plaintext fields of a backup
// destination. On Update an empty secret field keeps the stored value;
// plaintext secrets are never stored or returned.
type DestinationInput struct {
	Name      string `json:"name"`
	Type      string `json:"type"`
	Location  string `json:"location"`
	Password  string `json:"password"`
	AccessKey string `json:"access_key"`
	SecretKey string `json:"secret_key"`
	Region    string `json:"region"`
	// PeerID and SharePassword apply to fleet destinations, whose
	// location and keys come from the peer and are ignored here.
	PeerID        int64 `json:"peer_id"`
	SharePassword bool  `json:"share_password"`
	// Prune lets the plans of this destination run "restic forget
	// --prune". Nil means true on create and "keep" on update. Fleet
	// repositories are append-only, so it is always false there.
	Prune *bool `json:"prune,omitempty"`
}

// Service manages backup destinations: validation, secret sealing and
// repository connectivity. A nil Sealer means backups are disabled:
// Create, Update, Test and Init return ErrBackupsDisabled while Get,
// List and Delete keep working. RunPlan additionally needs the run
// directories and pre-step executor set (see NewServiceWithRuns);
// without them it returns ErrRunNotConfigured.
type Service struct {
	db     *database.DB
	sealer *Sealer
	restic Restic
	// TestTimeout bounds Test and Init when the caller's context has
	// no deadline. Zero or negative means DefaultTestTimeout.
	TestTimeout time.Duration
	// RestoreRoot confines API restores; empty falls back to
	// HERMES_RESTORE_DIR.
	RestoreRoot string
	// Fleet provisions repositories on paired peers; nil rejects fleet
	// destinations.
	Fleet FleetProvisioner

	// Backup-run support (RunPlan). stagingBase is the base directory
	// for the per-run staging directories and logsDir is where run log
	// files are written; both live under the data directory. preSteps
	// runs a plan's pre-steps. runMu guards runLocks, which marks the
	// plans that currently have a run in progress.
	stagingBase string
	logsDir     string
	preSteps    PreStepExecutor
	runMu       sync.Mutex
	runLocks    map[int64]bool
	progress    *Tracker
	// probeTimeout overrides defaultProbeTimeout when set.
	probeTimeout time.Duration
	testing      map[int64]bool          // plans with a restore test in flight
	repoLocks    map[int64]*sync.RWMutex // by destination, see repoLock
	// onRestoreTest is the OnRestoreTestFinished hook.
	onRestoreTest func(*models.BackupPlan, *models.BackupRestoreTest, error)
	// onRun is the OnRunFinished hook.
	onRun func(*models.BackupPlan, *models.BackupRun, error)
}

// Progress returns the live progress of the runs in flight.
func (s *Service) Progress() *Tracker {
	return s.progress
}

// NewService returns a Service. sealer may be nil (backups disabled);
// restic.Bin defaults to "restic" when empty.
func NewService(db *database.DB, sealer *Sealer, restic Restic) *Service {
	return &Service{db: db, sealer: sealer, restic: restic, runLocks: make(map[int64]bool), progress: NewTracker()}
}

// Enabled reports whether a backup key is configured. When it is
// false, Create, Update, Test and Init fail with ErrBackupsDisabled
// while Get, List and Delete keep working.
func (s *Service) Enabled() bool {
	return s.sealer != nil
}

// Create validates in, seals its secrets and stores a new destination.
func (s *Service) Create(in DestinationInput) (*models.BackupDestination, error) {
	if s.sealer == nil {
		return nil, ErrBackupsDisabled
	}
	if err := validateDestination(in, in.Password != "", in.AccessKey != "", in.SecretKey != ""); err != nil {
		return nil, err
	}
	d := models.BackupDestination{
		Name:     strings.TrimSpace(in.Name),
		Type:     in.Type,
		Location: in.Location,
		Region:   in.Region,
	}
	var err error
	if d.SealedPassword, err = s.sealer.Seal(in.Password); err != nil {
		return nil, fmt.Errorf("backup: seal password: %w", err)
	}
	// Local repositories have no key material: keys given with a local
	// destination are dropped rather than stored.
	if in.Type == DestinationTypeS3 {
		if in.AccessKey != "" {
			if d.SealedAccessKey, err = s.sealer.Seal(in.AccessKey); err != nil {
				return nil, fmt.Errorf("backup: seal access key: %w", err)
			}
		}
		if in.SecretKey != "" {
			if d.SealedSecretKey, err = s.sealer.Seal(in.SecretKey); err != nil {
				return nil, fmt.Errorf("backup: seal secret key: %w", err)
			}
		}
	}
	if in.Type == DestinationTypeFleet {
		if err := s.provisionFleet(&d, in, in.Password, nil); err != nil {
			return nil, err
		}
	}
	if err := s.db.CreateBackupDestination(&d); err != nil {
		if isUniqueConstraintViolation(err) {
			return nil, fmt.Errorf("%w: %q", ErrDuplicateName, d.Name)
		}
		return nil, fmt.Errorf("backup: create destination: %w", err)
	}
	if d.Type == DestinationTypeFleet || (in.Prune != nil && !*in.Prune) {
		if err := s.setPrune(&d, false); err != nil {
			return nil, err
		}
	}
	return &d, nil
}

// Update validates in, keeps the stored secret for every secret field
// left empty in in, and stores the result. Region is not a secret and
// is always taken from in.
func (s *Service) Update(id int64, in DestinationInput) (*models.BackupDestination, error) {
	if s.sealer == nil {
		return nil, ErrBackupsDisabled
	}
	stored, err := s.Get(id)
	if err != nil {
		return nil, err
	}
	// The keys of a fleet destination are the peer's rest-server
	// credentials: they never carry over to or from another type.
	keep := *stored
	if (stored.Type == DestinationTypeFleet) != (in.Type == DestinationTypeFleet) {
		keep.SealedAccessKey, keep.SealedSecretKey = "", ""
	}
	err = validateDestination(in,
		in.Password != "" || stored.SealedPassword != "",
		in.AccessKey != "" || keep.SealedAccessKey != "",
		in.SecretKey != "" || keep.SealedSecretKey != "")
	if err != nil {
		return nil, err
	}
	d := models.BackupDestination{
		ID:              stored.ID,
		Name:            strings.TrimSpace(in.Name),
		Type:            in.Type,
		Location:        in.Location,
		Region:          in.Region,
		SealedPassword:  stored.SealedPassword,
		SealedAccessKey: keep.SealedAccessKey,
		SealedSecretKey: keep.SealedSecretKey,
	}
	if in.Password != "" {
		if d.SealedPassword, err = s.sealer.Seal(in.Password); err != nil {
			return nil, fmt.Errorf("backup: seal password: %w", err)
		}
	}
	if d.Type == DestinationTypeS3 {
		if in.AccessKey != "" {
			if d.SealedAccessKey, err = s.sealer.Seal(in.AccessKey); err != nil {
				return nil, fmt.Errorf("backup: seal access key: %w", err)
			}
		}
		if in.SecretKey != "" {
			if d.SealedSecretKey, err = s.sealer.Seal(in.SecretKey); err != nil {
				return nil, fmt.Errorf("backup: seal secret key: %w", err)
			}
		}
	} else if d.Type == DestinationTypeLocal {
		// A local repository has no key material: drop any keys kept
		// from an s3 destination.
		d.SealedAccessKey = ""
		d.SealedSecretKey = ""
	}
	if d.Type == DestinationTypeFleet {
		// An edit that changes nothing the peer cares about does not
		// need the peer to be online; entering the password again
		// fetches fresh credentials.
		if stored.Type == d.Type && stored.PeerID == in.PeerID &&
			stored.SharePassword == in.SharePassword && in.Password == "" {
			d.Location, d.PeerID, d.SharePassword = stored.Location, stored.PeerID, stored.SharePassword
		} else {
			password := in.Password
			if password == "" {
				if password, err = s.sealer.Open(stored.SealedPassword); err != nil {
					return nil, fmt.Errorf("backup: open password for destination %d: %w", id, err)
				}
			}
			if err := s.provisionFleet(&d, in, password, stored); err != nil {
				return nil, err
			}
		}
	}
	if err := s.db.UpdateBackupDestination(&d); err != nil {
		if isUniqueConstraintViolation(err) {
			return nil, fmt.Errorf("%w: %q", ErrDuplicateName, d.Name)
		}
		return nil, fmt.Errorf("backup: update destination: %w", err)
	}
	switch {
	case d.Type == DestinationTypeFleet:
		err = s.setPrune(&d, false)
	case in.Prune != nil:
		err = s.setPrune(&d, *in.Prune)
	case stored.Type == DestinationTypeFleet:
		// The false was forced by the old type.
		err = s.setPrune(&d, true)
	}
	if err != nil {
		return nil, err
	}
	// The stored test result describes the old repository: clear it
	// whenever type, location, region or credentials changed so a
	// changed destination never shows "ok". Name-only and identical
	// updates keep it.
	if testResultStale(stored, &d) {
		if err := s.db.ClearBackupDestinationTestResult(id); err != nil {
			return nil, fmt.Errorf("backup: clear test result: %w", err)
		}
	}
	// The previous peer no longer needs the repository password.
	if stored.SharePassword && (d.Type != DestinationTypeFleet || d.PeerID != stored.PeerID) {
		s.withdrawRepoPassword(stored.PeerID)
	}
	return s.Get(id)
}

// setPrune stores the prune flag of a saved destination.
func (s *Service) setPrune(d *models.BackupDestination, prune bool) error {
	if err := s.db.SetBackupDestinationPrune(d.ID, prune); err != nil {
		return fmt.Errorf("backup: set prune: %w", err)
	}
	d.Prune = prune
	return nil
}

// Get returns the destination with the given ID, or
// ErrDestinationNotFound.
func (s *Service) Get(id int64) (*models.BackupDestination, error) {
	d, err := s.db.GetBackupDestination(id)
	if err != nil {
		return nil, fmt.Errorf("backup: get destination: %w", err)
	}
	if d == nil {
		return nil, ErrDestinationNotFound
	}
	return d, nil
}

// List returns all destinations ordered by name.
func (s *Service) List() ([]models.BackupDestination, error) {
	destinations, err := s.db.ListBackupDestinations()
	if err != nil {
		return nil, fmt.Errorf("backup: list destinations: %w", err)
	}
	return destinations, nil
}

// Delete removes a destination. It works even when backups are
// disabled because it touches no secrets.
func (s *Service) Delete(id int64) error {
	d, err := s.Get(id)
	if err != nil {
		return err
	}
	if err := s.db.DeleteBackupDestination(id); err != nil {
		return fmt.Errorf("backup: delete destination: %w", err)
	}
	if d.SharePassword {
		s.withdrawRepoPassword(d.PeerID)
	}
	return nil
}

// Test checks the destination repository with `restic cat config` and
// records the outcome in last_test_*. The error is non-nil only when
// the stored secrets cannot be opened or the outcome cannot be
// recorded; the TestResult itself describes the repository. When the
// caller's context carries no deadline, TestTimeout, or else
// defaultConnectTimeout, is applied (the call then ends as
// unreachable), and the outcome is recorded even when the deadline
// fired. The output of a failed test goes to the server log.
func (s *Service) Test(ctx context.Context, id int64) (TestResult, error) {
	if s.sealer == nil {
		return TestResult{}, ErrBackupsDisabled
	}
	d, err := s.Get(id)
	if err != nil {
		return TestResult{}, err
	}
	repo, err := s.repoFor(d)
	if err != nil {
		return TestResult{}, err
	}
	if _, ok := ctx.Deadline(); !ok {
		timeout := s.TestTimeout
		if timeout <= 0 {
			timeout = defaultConnectTimeout
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	result := s.restic.Test(ctx, repo)
	if result.Outcome != OutcomeOK {
		log.Printf("backup: test of destination %d: %s: %q", id, result.Outcome, result.Detail)
	}
	if err := s.db.SetBackupDestinationTestResult(id, result.Outcome == OutcomeOK, result.Message); err != nil {
		return result, fmt.Errorf("backup: record test result: %w", err)
	}
	return result, nil
}

// Init initialises the destination repository with `restic init`.
// When the caller's context carries no deadline, TestTimeout is
// applied.
func (s *Service) Init(ctx context.Context, id int64) error {
	if s.sealer == nil {
		return ErrBackupsDisabled
	}
	d, err := s.Get(id)
	if err != nil {
		return err
	}
	repo, err := s.repoFor(d)
	if err != nil {
		return err
	}
	ctx, cancel := s.withTestTimeout(ctx)
	defer cancel()
	return s.restic.Init(ctx, repo)
}

// withTestTimeout returns ctx with the service TestTimeout applied
// when ctx itself carries no deadline; an explicit caller deadline is
// left untouched. The returned cancel function must be called.
func (s *Service) withTestTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	timeout := s.TestTimeout
	if timeout <= 0 {
		timeout = DefaultTestTimeout
	}
	return context.WithTimeout(ctx, timeout)
}

// repoFor opens the stored secrets of a destination into a restic Repo.
func (s *Service) repoFor(d *models.BackupDestination) (Repo, error) {
	if s.sealer == nil {
		return Repo{}, ErrBackupsDisabled
	}
	password, err := s.sealer.Open(d.SealedPassword)
	if err != nil {
		return Repo{}, fmt.Errorf("backup: open password for destination %d: %w", d.ID, err)
	}
	repo := Repo{
		Type:     d.Type,
		Location: d.Location,
		Password: password,
		Region:   d.Region,
	}
	if d.SealedAccessKey != "" {
		if repo.AccessKey, err = s.sealer.Open(d.SealedAccessKey); err != nil {
			return Repo{}, fmt.Errorf("backup: open access key for destination %d: %w", d.ID, err)
		}
	}
	if d.SealedSecretKey != "" {
		if repo.SecretKey, err = s.sealer.Open(d.SealedSecretKey); err != nil {
			return Repo{}, fmt.Errorf("backup: open secret key for destination %d: %w", d.ID, err)
		}
	}
	return repo, nil
}

// validateDestination checks the non-secret fields always, and the
// secret rules against the presence flags: a flag is true when the
// secret is present in the input or, on update, kept from storage.
func validateDestination(in DestinationInput, hasPassword, hasAccessKey, hasSecretKey bool) error {
	if strings.TrimSpace(in.Name) == "" {
		return fmt.Errorf("%w: name is required", ErrInvalidDestination)
	}
	switch in.Type {
	case DestinationTypeLocal:
		if !filepath.IsAbs(in.Location) {
			return fmt.Errorf("%w: local location must be an absolute path, got %q", ErrInvalidDestination, in.Location)
		}
		if in.Location != filepath.Clean(in.Location) {
			return fmt.Errorf("%w: local location must be a clean path, got %q", ErrInvalidDestination, in.Location)
		}
	case DestinationTypeS3:
		if !strings.HasPrefix(in.Location, "s3:") {
			return fmt.Errorf("%w: s3 location must start with \"s3:\", got %q", ErrInvalidDestination, in.Location)
		}
	case DestinationTypeFleet:
		if in.PeerID <= 0 {
			return fmt.Errorf("%w: a fleet destination needs a peer", ErrInvalidDestination)
		}
		if in.Prune != nil && *in.Prune {
			return fmt.Errorf("%w: prune is not possible on a fleet destination: its repository is append-only and the peer prunes it", ErrInvalidDestination)
		}
	default:
		return fmt.Errorf("%w: type must be %q, %q or %q, got %q", ErrInvalidDestination,
			DestinationTypeLocal, DestinationTypeS3, DestinationTypeFleet, in.Type)
	}
	if !hasPassword {
		return fmt.Errorf("%w: repository password is required", ErrInvalidDestination)
	}
	if in.Type == DestinationTypeS3 && (!hasAccessKey || !hasSecretKey) {
		return fmt.Errorf("%w: s3 destinations require both access key and secret key", ErrInvalidDestination)
	}
	return nil
}

// testResultStale reports whether an update changed anything the
// stored test result describes: type, location, region or any sealed
// secret. Name-only and identical updates are not stale.
func testResultStale(stored, updated *models.BackupDestination) bool {
	return stored.Type != updated.Type ||
		stored.Location != updated.Location ||
		stored.Region != updated.Region ||
		stored.SealedPassword != updated.SealedPassword ||
		stored.SealedAccessKey != updated.SealedAccessKey ||
		stored.SealedSecretKey != updated.SealedSecretKey
}

// isUniqueConstraintViolation reports whether err is SQLite's UNIQUE
// constraint failure. backup_destinations.name is the only unique key
// besides the row id, so this means a duplicate destination name.
func isUniqueConstraintViolation(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}
