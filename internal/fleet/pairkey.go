package fleet

// A pair key is a secret shared by two paired nodes alone, unlike a node
// secret, which all of a node's peers know. To set one up, P saves a new
// key as pending and offers it to Q. Q asks whoever is at the URL it has
// stored for P to confirm the offer, and only then saves the key; P makes
// it current when Q answers. A later confirmed offer replaces the key.
//
// If Q's answer is lost, Q holds the key and P has it only as pending.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"

	"github.com/hermes-scheduler/hermes/internal/auth"
	"github.com/hermes-scheduler/hermes/internal/models"
)

const (
	pairKeyPath        = "/api/fleet/pairkey"
	pairKeyConfirmPath = "/api/fleet/pairkey/confirm"
	pairKeyBytes       = 32
)

var (
	// ErrPairUnauthorized means one node no longer holds the other's
	// current node secret.
	ErrPairUnauthorized = errors.New("the node secret was changed since pairing; remove the peer on both nodes, then pair again")
	// ErrPeerLegacy means the peer has no pair-key support.
	ErrPeerLegacy = errors.New("the peer does not support secured pairing; upgrade it")
	// ErrPairBusy means an offer between the two nodes is in progress.
	ErrPairBusy = errors.New("securing this pairing is already in progress; try again shortly")
	// ErrPairUnknownPeer means an offer or confirmation names a node
	// that is not a peer.
	ErrPairUnknownPeer = errors.New("not paired with that node")
	// ErrPairNotConfirmed means the offer could not be confirmed with
	// the node at the stored URL.
	ErrPairNotConfirmed = errors.New("the offer was not confirmed at the stored peer URL; check the peer URL on both nodes")
	// ErrPairInvalidKey means an offered key has the wrong form.
	ErrPairInvalidKey = errors.New("invalid pair key")
)

// PairKeyOffer is the body of an offer.
type PairKeyOffer struct {
	NodeID string `json:"node_id"`
	Key    string `json:"key"`
}

// PairKeyConfirm asks a node whether it made the offer with this hash.
type PairKeyConfirm struct {
	NodeID    string `json:"node_id"`
	KeySHA256 string `json:"key_sha256"`
}

type pairDirection int

const (
	pairOutbound pairDirection = iota + 1
	pairInbound
)

// SecurePeer offers a new pair key to a peer and makes it current once
// the peer has accepted it.
func (m *Manager) SecurePeer(ctx context.Context, id int64) error {
	peer, err := m.db.GetPeer(id)
	if err != nil {
		return fmt.Errorf("load peer: %w", err)
	}
	if peer == nil {
		return ErrPairUnknownPeer
	}
	local, err := m.pairLocal()
	if err != nil {
		return err
	}

	m.pairMu.Lock()
	if m.pairing[id] != 0 {
		m.pairMu.Unlock()
		return ErrPairBusy
	}
	m.pairing[id] = pairOutbound
	m.pairMu.Unlock()
	defer m.endPairing(id, pairOutbound)

	key, err := generateSecret() // pairKeyBytes, hex encoded
	if err != nil {
		return err
	}
	if err := m.db.SetPeerPairKeyPending(id, key); err != nil {
		return fmt.Errorf("save pending key: %w", err)
	}

	// The peer's secret only shows membership; the peer confirms the
	// offer with this node before believing it.
	status, err := m.postPair(ctx, addressJoin(peer.Address, pairKeyPath), peer.PeerSecret,
		PairKeyOffer{NodeID: local.NodeID, Key: key})
	if err != nil {
		return fmt.Errorf("peer %q is unreachable: %w", peer.Name, err)
	}
	switch status {
	case http.StatusOK:
	case http.StatusUnauthorized:
		return ErrPairUnauthorized
	case http.StatusNotFound, http.StatusMethodNotAllowed:
		return ErrPeerLegacy
	case http.StatusForbidden:
		return ErrPairNotConfirmed
	case http.StatusConflict:
		return ErrPairBusy
	default:
		return fmt.Errorf("peer %q returned status %d", peer.Name, status)
	}

	if err := m.db.PromotePeerPairKey(id, key); err != nil {
		// The key may already have been made current elsewhere.
		current, loadErr := m.db.GetPeer(id)
		if loadErr != nil || current == nil || current.PairKey != key {
			return fmt.Errorf("save pair key: %w", err)
		}
	}
	return nil
}

// HandlePairKeyOffer saves an offered key once the node at the stored URL
// confirms it. The caller must have checked that the request carries this
// node's secret.
func (m *Manager) HandlePairKeyOffer(ctx context.Context, offer PairKeyOffer) error {
	if b, err := hex.DecodeString(offer.Key); err != nil || len(b) != pairKeyBytes {
		return ErrPairInvalidKey
	}
	peer, err := m.pairPeer(offer.NodeID)
	if err != nil {
		return err
	}
	local, err := m.pairLocal()
	if err != nil {
		return err
	}

	// When both nodes offer at once, the lower node ID's offer wins, so
	// that they cannot end up holding different keys.
	m.pairMu.Lock()
	was := m.pairing[peer.ID]
	if was == pairInbound || (was == pairOutbound && local.NodeID < peer.NodeID) {
		m.pairMu.Unlock()
		return ErrPairBusy
	}
	if was == 0 {
		// Holds off our own offer until this one is saved.
		m.pairing[peer.ID] = pairInbound
		defer m.endPairing(peer.ID, pairInbound)
	}
	m.pairMu.Unlock()

	status, err := m.postPair(ctx, addressJoin(peer.Address, pairKeyConfirmPath), peer.PeerSecret,
		PairKeyConfirm{NodeID: local.NodeID, KeySHA256: pairKeyHash(offer.Key)})
	if err != nil {
		return ErrPairNotConfirmed
	}
	switch status {
	case http.StatusOK:
	case http.StatusUnauthorized:
		return ErrPairUnauthorized
	default:
		return ErrPairNotConfirmed
	}
	if err := m.db.SetPeerPairKey(peer.ID, offer.Key); err != nil {
		return fmt.Errorf("save pair key: %w", err)
	}
	return nil
}

// HandlePairKeyConfirm succeeds only if this node has the offer pending
// for that peer. The caller must have checked that the request carries
// this node's secret.
func (m *Manager) HandlePairKeyConfirm(req PairKeyConfirm) error {
	peer, err := m.pairPeer(req.NodeID)
	if err != nil {
		return err
	}
	if peer.PairKeyPending == "" || !auth.SafeSecretEqual(req.KeySHA256, pairKeyHash(peer.PairKeyPending)) {
		return ErrPairNotConfirmed
	}
	return nil
}

func (m *Manager) pairPeer(nodeID string) (*models.Peer, error) {
	if nodeID == "" {
		return nil, ErrPairUnknownPeer
	}
	peer, err := m.db.GetPeerByNodeID(nodeID)
	if err != nil {
		return nil, fmt.Errorf("load peer: %w", err)
	}
	if peer == nil {
		return nil, ErrPairUnknownPeer
	}
	return peer, nil
}

func (m *Manager) pairLocal() (*models.NodeSettings, error) {
	local, err := m.LocalSettings()
	if err != nil {
		return nil, fmt.Errorf("local settings: %w", err)
	}
	if local == nil {
		return nil, errors.New("node settings not initialized")
	}
	return local, nil
}

func (m *Manager) endPairing(id int64, dir pairDirection) {
	m.pairMu.Lock()
	defer m.pairMu.Unlock()
	if m.pairing[id] == dir {
		delete(m.pairing, id)
	}
}

// postPair returns the reply's status. Errors leave out the address,
// which may hold credentials.
func (m *Manager) postPair(ctx context.Context, target, secret string, payload interface{}) (int, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return 0, errors.New("the peer address is invalid")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+secret)
	resp, err := m.client.Do(req)
	if err != nil {
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	return resp.StatusCode, nil
}

func pairKeyHash(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}
