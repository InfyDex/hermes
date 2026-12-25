package backup

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"strings"
	"time"

	"github.com/hermes-scheduler/hermes/internal/models"
)

// ErrFleetProvision marks a peer that did not hand out a repository.
// Its message never carries secrets or text sent by the peer.
var ErrFleetProvision = errors.New("backup: fleet peer")

const fleetProvisionTimeout = 15 * time.Second

// FleetProvisioner asks a paired peer for this node's receive
// repository. A nil repoPassword leaves the shared password alone, an
// empty one withdraws it. Errors must not carry secrets.
type FleetProvisioner interface {
	ProvisionReceiveRepo(ctx context.Context, peerID int64, repoPassword *string) (*ReceiveGrant, error)
}

// provisionFleet fetches the repository on in.PeerID and fills d's
// location and sealed credentials. stored is nil on create.
func (s *Service) provisionFleet(d *models.BackupDestination, in DestinationInput, password string, stored *models.BackupDestination) error {
	if s.Fleet == nil {
		return fmt.Errorf("%w: fleet destinations are not available", ErrInvalidDestination)
	}
	// A peer holds one repository per node, so two destinations on it
	// would share it. This and the name are checked before the peer is
	// asked, because asking already replaces the shared password.
	all, err := s.List()
	if err != nil {
		return err
	}
	for _, o := range all {
		if o.ID == d.ID {
			continue
		}
		if o.Name == d.Name {
			return fmt.Errorf("%w: %q", ErrDuplicateName, d.Name)
		}
		if o.Type == DestinationTypeFleet && o.PeerID == in.PeerID {
			return fmt.Errorf("%w: destination %q already uses this peer", ErrInvalidDestination, o.Name)
		}
	}

	// "" withdraws an earlier share; there is none on create.
	var shared *string
	switch {
	case in.SharePassword:
		shared = &password
	case stored != nil && stored.SharePassword && stored.PeerID == in.PeerID:
		shared = new(string)
	}
	ctx, cancel := context.WithTimeout(context.Background(), fleetProvisionTimeout)
	defer cancel()
	grant, err := s.Fleet.ProvisionReceiveRepo(ctx, in.PeerID, shared)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrFleetProvision, err)
	}
	u, err := url.Parse(grant.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil ||
		grant.Username == "" || grant.Password == "" {
		return fmt.Errorf("%w: the peer sent an unusable repository", ErrFleetProvision)
	}

	d.PeerID, d.SharePassword, d.Region = in.PeerID, in.SharePassword, ""
	d.Location = "rest:" + strings.TrimRight(grant.URL, "/") + "/"
	var oldUser, oldKey string
	if stored != nil && stored.Type == DestinationTypeFleet {
		oldUser, oldKey = stored.SealedAccessKey, stored.SealedSecretKey
	}
	if d.SealedAccessKey, err = s.reseal(oldUser, grant.Username); err != nil {
		return fmt.Errorf("backup: seal rest user: %w", err)
	}
	if d.SealedSecretKey, err = s.reseal(oldKey, grant.Password); err != nil {
		return fmt.Errorf("backup: seal rest password: %w", err)
	}
	return nil
}

// reseal keeps the sealed value of an unchanged credential: sealing it
// again would look like a change and discard the last test result.
func (s *Service) reseal(old, value string) (string, error) {
	if old != "" {
		if plain, err := s.sealer.Open(old); err == nil && plain == value {
			return old, nil
		}
	}
	return s.sealer.Seal(value)
}

// withdrawRepoPassword asks the peer to forget the shared repository
// password. It is best effort: an unreachable peer must not block
// removing or moving a destination.
func (s *Service) withdrawRepoPassword(peerID int64) {
	if s.Fleet == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), fleetProvisionTimeout)
	defer cancel()
	if _, err := s.Fleet.ProvisionReceiveRepo(ctx, peerID, new(string)); err != nil {
		log.Printf("Warning: backup: peer %d may still hold the repository password: %v", peerID, err)
	}
}
