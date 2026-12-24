package backup

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/hermes-scheduler/hermes/internal/models"
)

// ReceiveStatus is what a receiving node tells one peer about the
// repository it holds for it. Times are zero if it never happened.
type ReceiveStatus struct {
	// Provisioned is false if the peer has no repository; the other
	// fields are then empty.
	Provisioned bool `json:"provisioned"`
	// QuotaBytes is zero if there is no limit.
	QuotaBytes     int64     `json:"quota_bytes"`
	UsedBytes      int64     `json:"used_bytes"`
	LastSnapshotAt time.Time `json:"last_snapshot_at"`
	// Check is nil until the repository was first checked.
	Check *ReceiveCheckStatus `json:"check"`
}

// ReceiveCheckStatus is models.ReceiveCheck without its message, which
// may name paths on the receiving node.
type ReceiveCheckStatus struct {
	Status    string    `json:"status"`
	CheckedAt time.Time `json:"checked_at"`
	LastOKAt  time.Time `json:"last_ok_at"`
	PrunedAt  time.Time `json:"pruned_at"`
	// IntegrityOnly: see models.ReceiveCheck.
	IntegrityOnly bool `json:"integrity_only"`
}

// Status describes the peer's repository. The caller must have
// authenticated peer by its secret.
func (p *Provisioner) Status(peer models.Peer) (*ReceiveStatus, error) {
	settings, err := p.Store.GetReceiveSettings()
	if err != nil {
		return nil, err
	}
	if !settings.Enabled {
		return nil, ErrReceiveOff
	}
	if p.RepoDir == nil {
		return nil, ErrReceiveUnavailable
	}
	repo, err := p.Store.GetReceiveRepoByPeer(peer.ID)
	if err != nil {
		return nil, err
	}
	if repo == nil {
		return &ReceiveStatus{}, nil
	}
	if repo.SecretFingerprint != secretFingerprint(peer.PeerSecret) {
		return nil, ErrPeerSecretChanged
	}

	status := &ReceiveStatus{Provisioned: true, QuotaBytes: repo.QuotaBytes}
	if status.UsedBytes, status.LastSnapshotAt, err = RepoUsage(p.RepoDir(repo)); err != nil {
		return nil, err
	}
	check, err := p.Store.GetReceiveCheck(repo.ID)
	if err != nil {
		return nil, err
	}
	if check != nil {
		status.Check = &ReceiveCheckStatus{Status: check.Status, CheckedAt: check.CheckedAt,
			LastOKAt: check.LastOKAt, PrunedAt: check.PrunedAt,
			IntegrityOnly: check.IntegrityOnly}
	}
	return status, nil
}

// RepoUsage is how many bytes count against the quota of the repository
// in repoDir and when it last got a snapshot, zero if never.
func RepoUsage(repoDir string) (used int64, last time.Time, err error) {
	// The quota covers everything below the user's directory, two
	// levels above the repository; see ReceiveServer.RepoDir.
	if used, err = dirSize(filepath.Dir(filepath.Dir(repoDir))); err != nil {
		return 0, last, fmt.Errorf("measure repository: %w", err)
	}
	if last, err = lastSnapshot(repoDir); err != nil {
		return 0, last, fmt.Errorf("list snapshots: %w", err)
	}
	return used, last, nil
}

// dirSize sums the files below root. Files may vanish while it walks,
// and root does not exist before the first upload.
func dirSize(root string) (int64, error) {
	var total int64
	err := filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		var info fs.FileInfo
		if err == nil && d.Type().IsRegular() {
			info, err = d.Info()
		}
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if info != nil {
			total += info.Size()
		}
		return err
	})
	return total, err
}

// lastSnapshot is when the newest snapshot file was written. It needs no
// repository password, and unlike the time inside a snapshot the sender
// cannot choose it.
func lastSnapshot(repoDir string) (time.Time, error) {
	var last time.Time
	entries, err := os.ReadDir(filepath.Join(repoDir, "snapshots"))
	if errors.Is(err, fs.ErrNotExist) {
		return last, nil
	}
	if err != nil {
		return last, err
	}
	for _, e := range entries {
		// A snapshot is named by its SHA-256; anything else is an
		// unfinished upload.
		if len(e.Name()) != 64 || !e.Type().IsRegular() {
			continue
		}
		info, err := e.Info()
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return last, err
		}
		if info.ModTime().After(last) {
			last = info.ModTime().UTC()
		}
	}
	return last, nil
}

// FleetStatusReader asks a paired peer about the repository it holds for
// this node. Errors must not carry secrets.
type FleetStatusReader interface {
	ReceiveStatus(ctx context.Context, peerID int64) (*ReceiveStatus, error)
}

// ReceiveStatus asks the peer of a fleet destination about the
// repository behind it.
func (s *Service) ReceiveStatus(ctx context.Context, id int64) (*ReceiveStatus, error) {
	d, err := s.Get(id)
	if err != nil {
		return nil, err
	}
	reader, ok := s.Fleet.(FleetStatusReader)
	if d.Type != DestinationTypeFleet || !ok {
		return nil, fmt.Errorf("%w: only fleet destinations have a receive status", ErrInvalidDestination)
	}
	ctx, cancel := context.WithTimeout(ctx, fleetProvisionTimeout)
	defer cancel()
	status, err := reader.ReceiveStatus(ctx, d.PeerID)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrFleetProvision, err)
	}
	return status, nil
}
