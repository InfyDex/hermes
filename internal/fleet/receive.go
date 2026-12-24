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
)

// ProvisionReceiveRepo asks the peer for this node's receive
// repository; see backup.FleetProvisioner. The errors name the cause
// without echoing anything the peer sent.
func (m *Manager) ProvisionReceiveRepo(ctx context.Context, peerID int64, repoPassword *string) (*backup.ReceiveGrant, error) {
	peer, err := m.db.GetPeer(peerID)
	if err != nil {
		return nil, fmt.Errorf("load peer: %w", err)
	}
	if peer == nil {
		return nil, errors.New("unknown peer")
	}
	local, err := m.LocalSettings()
	if err != nil {
		return nil, fmt.Errorf("local settings: %w", err)
	}
	if local == nil {
		return nil, errors.New("node settings not initialized")
	}
	body, err := json.Marshal(struct {
		NodeID       string  `json:"node_id"`
		RepoPassword *string `json:"repo_password,omitempty"`
	}{local.NodeID, repoPassword})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		addressJoin(peer.Address, "/api/fleet/backup/repo"), bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("the peer address is invalid")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+local.PeerSecret)

	resp, err := m.client.Do(req)
	if err != nil {
		// The url.Error repeats the address, which may hold credentials.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return nil, fmt.Errorf("peer %q is unreachable: %w", peer.Name, err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized:
		return nil, fmt.Errorf("peer %q does not recognise this node; pair it again", peer.Name)
	case http.StatusForbidden:
		return nil, fmt.Errorf("peer %q refused: receiving backups is turned off there", peer.Name)
	case http.StatusConflict:
		return nil, fmt.Errorf("peer %q: %w", peer.Name, backup.ErrPeerSecretChanged)
	case http.StatusServiceUnavailable:
		return nil, fmt.Errorf("peer %q: %w", peer.Name, backup.ErrReceiveUnavailable)
	default:
		return nil, fmt.Errorf("peer %q returned status %d", peer.Name, resp.StatusCode)
	}
	var grant backup.ReceiveGrant
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&grant); err != nil {
		return nil, fmt.Errorf("peer %q sent an invalid reply", peer.Name)
	}
	return &grant, nil
}
