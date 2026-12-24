package models

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"
	"time"
)

// ErrInvalidReceiveRepo marks a receive repository that fails
// validation.
var ErrInvalidReceiveRepo = errors.New("invalid receive repository")

// ReceiveSettings controls whether this node accepts backups from
// Fleet peers. It is off until explicitly enabled.
type ReceiveSettings struct {
	Enabled   bool      `json:"enabled"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Outcomes of the receiver's maintenance of a peer repository.
const (
	ReceiveCheckOK     = "ok"
	ReceiveCheckFailed = "failed"
	// ReceiveCheckLocked means the repository was in use, so nothing
	// was checked.
	ReceiveCheckLocked = "locked"
)

// ReceiveMaintenance is the latest maintenance result of a peer's
// repository.
type ReceiveMaintenance struct {
	RepoID int64  `json:"repo_id"`
	Status string `json:"status"`
	// Message must not contain secrets.
	Message   string     `json:"message"`
	CheckedAt time.Time  `json:"checked_at"`
	LastOKAt  *time.Time `json:"last_ok_at,omitempty"`
	PrunedAt  *time.Time `json:"pruned_at,omitempty"`
}

// ReceiveRepo is the repository this node holds for one Fleet peer.
// PeerID, Username and RepoName identify where the data lives and do
// not change after creation.
type ReceiveRepo struct {
	ID     int64 `json:"id"`
	PeerID int64 `json:"peer_id"`
	// Username is the peer's rest-server user and the first directory
	// of its repository path.
	Username string `json:"username"`
	RepoName string `json:"repo_name"`
	// QuotaBytes limits the repository size; zero means no limit.
	QuotaBytes int64 `json:"quota_bytes"`
	// SealedRestPassword is the sealed rest-server password.
	SealedRestPassword string `json:"-"`
	// SealedRepoPassword is the sealed restic repository password. It
	// is set only when the sender opts in to sharing it, so that this
	// node can prune and check the repository.
	SealedRepoPassword string `json:"-"`
	// SecretFingerprint identifies the Fleet secret the peer had when
	// the repository was provisioned; its credentials are only handed
	// out again to a caller holding that secret.
	SecretFingerprint string `json:"-"`
	// Retention drives the receiver-side forget; all zero means none.
	Retention BackupRetention `json:"retention"`
	CreatedAt time.Time       `json:"created_at"`
	UpdatedAt time.Time       `json:"updated_at"`
}

// RepoPath is the repository's slash-separated path below the receive
// data directory.
func (r *ReceiveRepo) RepoPath() string {
	return path.Join(r.Username, r.RepoName)
}

// receiveNamePattern allows a single safe path segment: no separators,
// no leading dot or hyphen, and no ':' (the htpasswd field separator).
var receiveNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)

// ValidReceiveName reports whether name can be used as a rest-server
// user name or repository name without escaping its directory.
func ValidReceiveName(name string) bool {
	return receiveNamePattern.MatchString(name) && !strings.Contains(name, "..")
}

// sealedPrefix starts every payload produced by the backup sealer.
const sealedPrefix = "v1:"

// Validate checks the repository. Passwords must already be sealed, so
// that plaintext is never stored.
func (r *ReceiveRepo) Validate() error {
	fail := func(format string, args ...interface{}) error {
		return fmt.Errorf("%w: %s", ErrInvalidReceiveRepo, fmt.Sprintf(format, args...))
	}
	if r.PeerID <= 0 {
		return fail("peer is required")
	}
	if !ValidReceiveName(r.Username) {
		return fail("user name %q is not a safe name", r.Username)
	}
	if !ValidReceiveName(r.RepoName) {
		return fail("repository name %q is not a safe name", r.RepoName)
	}
	if r.QuotaBytes < 0 {
		return fail("quota must not be negative")
	}
	if !strings.HasPrefix(r.SealedRestPassword, sealedPrefix) {
		return fail("a sealed rest-server password is required")
	}
	if r.SealedRepoPassword != "" && !strings.HasPrefix(r.SealedRepoPassword, sealedPrefix) {
		return fail("the repository password must be sealed")
	}
	k := r.Retention
	if k.KeepLast < 0 || k.KeepDaily < 0 || k.KeepWeekly < 0 || k.KeepMonthly < 0 || k.KeepYearly < 0 {
		return fail("retention counts must not be negative")
	}
	return nil
}
