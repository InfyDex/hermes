package backup

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"github.com/hermes-scheduler/hermes/internal/database"
	"github.com/hermes-scheduler/hermes/internal/models"
)

var (
	// ErrReceiveOff means this node does not accept backups.
	ErrReceiveOff = errors.New("receiving backups is turned off")
	// ErrReceiveUnavailable means receiving is on but not usable.
	ErrReceiveUnavailable = errors.New("receiving backups is not configured")
	// ErrPeerSecretChanged means the caller's pairing has no key a
	// repository can be bound to.
	ErrPeerSecretChanged = errors.New("the pairing is not secured; secure it, then edit the Fleet peer destination, re-enter the repository password, then save")
	// ErrBadRepoPassword rejects an unusable repository password.
	ErrBadRepoPassword = errors.New("invalid repository password")
)

const (
	receiveRepoName    = "main"
	maxRepoPasswordLen = 1024
)

// ProvisionStore is what provisioning reads and writes.
type ProvisionStore interface {
	GetReceiveSettings() (models.ReceiveSettings, error)
	GetReceiveRepoByPeer(peerID int64) (*models.ReceiveRepo, error)
	CreateReceiveRepo(r *models.ReceiveRepo) error
	UpdateReceiveRepo(r *models.ReceiveRepo) error
	GetReceiveCheck(repoID int64) (*models.ReceiveCheck, error)
}

// ReceiveGrant tells a peer where and how to back up.
type ReceiveGrant struct {
	// URL is the repository URL without credentials.
	URL      string `json:"url"`
	Username string `json:"username"`
	Password string `json:"password"`
}

// Provisioner gives Fleet peers their receive repository.
type Provisioner struct {
	Store  ProvisionStore
	Sealer *Sealer // nil when no backup key is set
	// BaseURL is the receive server's public URL; see ReceiveBaseURL.
	BaseURL string
	// Sync, if set, makes a new repository reachable at once.
	Sync func() error
	// RepoDir locates a repository on disk for Status; see
	// ReceiveServer.RepoDir.
	RepoDir func(*models.ReceiveRepo) string

	mu sync.Mutex
}

// Provision returns the peer's repository, creating it on the first
// call. A non-nil repoPassword replaces the shared restic password, and
// an empty one withdraws it; nil leaves it alone. The caller must have
// authenticated peer by its pair key. A repository issued under an
// earlier pair key keeps its data but gets a new rest-server password.
func (p *Provisioner) Provision(peer models.Peer, repoPassword *string) (*ReceiveGrant, error) {
	settings, err := p.Store.GetReceiveSettings()
	if err != nil {
		return nil, err
	}
	if !settings.Enabled {
		return nil, ErrReceiveOff
	}
	if p.Sealer == nil || p.BaseURL == "" {
		return nil, ErrReceiveUnavailable
	}
	if repoPassword != nil && (len(*repoPassword) > maxRepoPasswordLen ||
		strings.ContainsAny(*repoPassword, "\r\n\x00")) {
		return nil, ErrBadRepoPassword
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if peer.PairKey == "" {
		return nil, ErrPeerSecretChanged
	}
	fingerprint := database.ReceiveFingerprint(peer.PairKey)
	repo, err := p.Store.GetReceiveRepoByPeer(peer.ID)
	if err != nil {
		return nil, err
	}
	created := repo == nil
	if created {
		if repo, err = p.newRepo(peer.ID, fingerprint); err != nil {
			return nil, err
		}
	}
	rotated := !created && repo.SecretFingerprint != fingerprint
	if rotated {
		if repo.SealedRestPassword, err = p.newRestPassword(); err != nil {
			return nil, err
		}
		repo.SecretFingerprint = fingerprint
	}
	password, err := p.Sealer.Open(repo.SealedRestPassword)
	if err != nil {
		return nil, fmt.Errorf("open rest-server password: %w", err)
	}

	changed := rotated
	if repoPassword != nil {
		sealed := ""
		if *repoPassword != "" {
			if sealed, err = p.Sealer.Seal(*repoPassword); err != nil {
				return nil, err
			}
		}
		repo.SealedRepoPassword, changed = sealed, true
	}
	switch {
	case created:
		err = p.Store.CreateReceiveRepo(repo)
	case changed:
		err = p.Store.UpdateReceiveRepo(repo)
	}
	if err != nil {
		return nil, err
	}
	if (created || rotated) && p.Sync != nil {
		// The periodic sync retries and logs failures.
		_ = p.Sync()
	}
	return &ReceiveGrant{
		URL:      p.BaseURL + "/" + repo.RepoPath(),
		Username: repo.Username,
		Password: password,
	}, nil
}

// newRepo builds a repository under a random user name, so that a new
// peer never inherits the data a removed one left on disk.
func (p *Provisioner) newRepo(peerID int64, fingerprint string) (*models.ReceiveRepo, error) {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return nil, err
	}
	sealed, err := p.newRestPassword()
	if err != nil {
		return nil, err
	}
	return &models.ReceiveRepo{
		PeerID:             peerID,
		Username:           "peer-" + hex.EncodeToString(buf),
		RepoName:           receiveRepoName,
		SealedRestPassword: sealed,
		SecretFingerprint:  fingerprint,
	}, nil
}

func (p *Provisioner) newRestPassword() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return p.Sealer.Seal(base64.RawURLEncoding.EncodeToString(buf))
}

var _ ProvisionStore = (*database.DB)(nil)

// ReceiveBaseURL is the URL peers use to reach the receive server:
// publicURL if set, else the host of domainURL with the listen port,
// over HTTPS when the receive server itself serves TLS. It returns ""
// when neither gives an address.
func ReceiveBaseURL(publicURL, domainURL, listen string, tls bool) string {
	if publicURL != "" {
		return strings.TrimRight(publicURL, "/")
	}
	u, err := url.Parse(domainURL)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	_, port, err := net.SplitHostPort(listen)
	if n, convErr := strconv.Atoi(port); err != nil || convErr != nil || n <= 0 {
		return ""
	}
	scheme := "http"
	if tls {
		scheme = "https"
	}
	return scheme + "://" + net.JoinHostPort(u.Hostname(), port)
}
