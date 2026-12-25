package fleet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"

	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/models"
)

// ProvisionReceiveRepo asks the peer for this node's receive
// repository; see backup.FleetProvisioner. The errors name the cause
// without echoing anything the peer sent.
func (m *Manager) ProvisionReceiveRepo(ctx context.Context, peerID int64, repoPassword *string) (*backup.ReceiveGrant, error) {
	var grant backup.ReceiveGrant
	err := m.callReceiver(ctx, peerID, http.MethodPost, "/api/fleet/backup/repo", func(nodeID string) interface{} {
		return struct {
			NodeID       string  `json:"node_id"`
			RepoPassword *string `json:"repo_password,omitempty"`
		}{nodeID, repoPassword}
	}, &grant)
	if err != nil {
		return nil, err
	}
	return &grant, nil
}

// ReceiveStatus asks the peer about the repository it holds for this
// node; see backup.FleetStatusReader.
func (m *Manager) ReceiveStatus(ctx context.Context, peerID int64) (*backup.ReceiveStatus, error) {
	var status backup.ReceiveStatus
	if err := m.callReceiver(ctx, peerID, http.MethodGet, "/api/fleet/backup/status", nil, &status); err != nil {
		return nil, err
	}
	// Only known values are passed on, never free text from the peer.
	if c := status.Check; c != nil {
		switch c.Status {
		case models.ReceiveCheckOK, models.ReceiveCheckFailed, models.ReceiveCheckLocked, models.ReceiveCheckSkipped:
		default:
			return nil, errors.New("the peer sent an invalid reply")
		}
	}
	return &status, nil
}

var _ backup.FleetStatusReader = (*Manager)(nil)

// callReceiver sends a request to the peer's receive API, authenticated
// with the pair key, never the node secret, and decodes the reply into out. payload, if
// not nil, builds the request body.
func (m *Manager) callReceiver(ctx context.Context, peerID int64, method, path string,
	payload func(nodeID string) interface{}, out interface{}) error {
	peer, err := m.db.GetPeer(peerID)
	if err != nil {
		return fmt.Errorf("load peer: %w", err)
	}
	if peer == nil {
		return errors.New("unknown peer")
	}
	if peer.PairKey == "" {
		return fmt.Errorf("peer %q: %w", peer.Name, ErrPeerNotSecured)
	}
	local, err := m.LocalSettings()
	if err != nil {
		return fmt.Errorf("local settings: %w", err)
	}
	if local == nil {
		return errors.New("node settings not initialized")
	}
	var body []byte
	if payload != nil {
		if body, err = json.Marshal(payload(local.NodeID)); err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, addressJoin(peer.Address, path), bytes.NewReader(body))
	if err != nil {
		return errors.New("the peer address is invalid")
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+peer.PairKey)

	resp, err := m.client.Do(req)
	if err != nil {
		// The url.Error repeats the address, which may hold credentials.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return fmt.Errorf("peer %q is unreachable: %w", peer.Name, err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized:
		return fmt.Errorf("peer %q does not recognise this node; pair it again", peer.Name)
	case http.StatusForbidden:
		return fmt.Errorf("peer %q refused: receiving backups is turned off there", peer.Name)
	case http.StatusConflict:
		return fmt.Errorf("peer %q: %w", peer.Name, backup.ErrPeerSecretChanged)
	case http.StatusPreconditionFailed:
		return fmt.Errorf("peer %q: %w", peer.Name, ErrPeerNotSecured)
	case http.StatusServiceUnavailable:
		return fmt.Errorf("peer %q: %w", peer.Name, backup.ErrReceiveUnavailable)
	default:
		return fmt.Errorf("peer %q returned status %d", peer.Name, resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(out); err != nil {
		return fmt.Errorf("peer %q sent an invalid reply", peer.Name)
	}
	return nil
}
