package backup

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/hermes-scheduler/hermes/internal/database"
	"github.com/hermes-scheduler/hermes/internal/models"
)

// Destination types accepted by the service.
const (
	DestinationTypeLocal = "local"
	DestinationTypeS3    = "s3"
)

// ErrBackupsDisabled is returned by the operations that seal or open
// destination secrets (Create, Update, Test, Init) when no backup key
// is configured. Get, List and Delete keep working without a key.
var ErrBackupsDisabled = errors.New("backup: backups are disabled (set HERMES_BACKUP_KEY)")

// ErrDestinationNotFound is returned when a destination ID does not
// exist.
var ErrDestinationNotFound = errors.New("backup: destination not found")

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
}

// Service manages backup destinations: validation, secret sealing and
// repository connectivity. A nil Sealer means backups are disabled:
// Create, Update, Test and Init return ErrBackupsDisabled while Get,
// List and Delete keep working.
type Service struct {
	db     *database.DB
	sealer *Sealer
	restic Restic
}

// NewService returns a Service. sealer may be nil (backups disabled);
// restic.Bin defaults to "restic" when empty.
func NewService(db *database.DB, sealer *Sealer, restic Restic) *Service {
	return &Service{db: db, sealer: sealer, restic: restic}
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
	if err := s.db.CreateBackupDestination(&d); err != nil {
		return nil, fmt.Errorf("backup: create destination: %w", err)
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
	err = validateDestination(in,
		in.Password != "" || stored.SealedPassword != "",
		in.AccessKey != "" || stored.SealedAccessKey != "",
		in.SecretKey != "" || stored.SealedSecretKey != "")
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
		SealedAccessKey: stored.SealedAccessKey,
		SealedSecretKey: stored.SealedSecretKey,
	}
	if in.Password != "" {
		if d.SealedPassword, err = s.sealer.Seal(in.Password); err != nil {
			return nil, fmt.Errorf("backup: seal password: %w", err)
		}
	}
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
	if err := s.db.UpdateBackupDestination(&d); err != nil {
		return nil, fmt.Errorf("backup: update destination: %w", err)
	}
	return s.Get(id)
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
	if _, err := s.Get(id); err != nil {
		return err
	}
	if err := s.db.DeleteBackupDestination(id); err != nil {
		return fmt.Errorf("backup: delete destination: %w", err)
	}
	return nil
}

// Test checks the destination repository with `restic cat config` and
// records the outcome in last_test_*. The error is non-nil only when
// the stored secrets cannot be opened or the outcome cannot be
// recorded; the TestResult itself describes the repository.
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
	result := s.restic.Test(ctx, repo)
	if err := s.db.SetBackupDestinationTestResult(id, result.Outcome == OutcomeOK, result.Message); err != nil {
		return result, fmt.Errorf("backup: record test result: %w", err)
	}
	return result, nil
}

// Init initialises the destination repository with `restic init`.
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
	return s.restic.Init(ctx, repo)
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
		return errors.New("backup: name is required")
	}
	switch in.Type {
	case DestinationTypeLocal:
		if !filepath.IsAbs(in.Location) {
			return fmt.Errorf("backup: local location must be an absolute path, got %q", in.Location)
		}
		if in.Location != filepath.Clean(in.Location) {
			return fmt.Errorf("backup: local location must be a clean path, got %q", in.Location)
		}
	case DestinationTypeS3:
		if !strings.HasPrefix(in.Location, "s3:") {
			return fmt.Errorf("backup: s3 location must start with \"s3:\", got %q", in.Location)
		}
	default:
		return fmt.Errorf("backup: type must be %q or %q, got %q", DestinationTypeLocal, DestinationTypeS3, in.Type)
	}
	if !hasPassword {
		return errors.New("backup: repository password is required")
	}
	if in.Type == DestinationTypeS3 && (!hasAccessKey || !hasSecretKey) {
		return errors.New("backup: s3 destinations require both access key and secret key")
	}
	return nil
}
