package fleet

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/hermes-scheduler/hermes/internal/auth"
	"github.com/hermes-scheduler/hermes/internal/config"
	"github.com/hermes-scheduler/hermes/internal/database"
	"github.com/hermes-scheduler/hermes/internal/models"
	"github.com/hermes-scheduler/hermes/internal/notifier"
)

const (
	heartbeatInterval = 30 * time.Second
	offlineThreshold  = 3
	httpTimeout       = 10 * time.Second
	notifyCooldown    = 60 * time.Second
)

// ErrPeerConflict is returned when pairing would take over a registered
// peer: any change to a secured one, its node ID or address without its
// secret, its secret from another record, or, on an inbound handshake, a
// new node ID or address for it.
var ErrPeerConflict = errors.New("pairing conflicts with a registered peer (node ID, address or secret); remove that peer on this node (on both nodes if the pairing is secured), then pair again")

// ErrPeerNotSecured refuses backups between peers without a pair key.
var ErrPeerNotSecured = errors.New("upgrade peer and secure pairing")

type Manager struct {
	db       *database.DB
	notifier *notifier.Notifier
	server   config.ServerConfig
	fleet    config.FleetConfig
	client   *http.Client

	mu                sync.Mutex
	missCounts        map[int64]int
	lastOfflineNotify map[int64]time.Time
	lastOnlineNotify  map[int64]time.Time
	stopCh            chan struct{}

	pairMu  sync.Mutex
	pairing map[int64]pairDirection // pair-key offers in progress, by peer ID
}

func New(db *database.DB, notif *notifier.Notifier, server config.ServerConfig, fleet config.FleetConfig) (*Manager, error) {
	m := &Manager{
		db:       db,
		notifier: notif,
		server:   server,
		fleet:    fleet,
		client: &http.Client{
			Timeout: httpTimeout,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return fmt.Errorf("redirect not allowed")
			},
		},
		missCounts:        make(map[int64]int),
		lastOfflineNotify: make(map[int64]time.Time),
		lastOnlineNotify:  make(map[int64]time.Time),
		stopCh:            make(chan struct{}),
		pairing:           make(map[int64]pairDirection),
	}
	if err := m.ensureNodeSettings(); err != nil {
		return nil, err
	}
	return m, nil
}

func (m *Manager) ensureNodeSettings() error {
	settings, err := m.db.GetNodeSettings()
	if err != nil {
		return err
	}
	if settings != nil {
		return nil
	}

	nodeID := m.defaultNodeID()
	name := m.defaultName(nodeID)
	secret, err := generateSecret()
	if err != nil {
		return err
	}
	return m.db.SaveNodeSettings(&models.NodeSettings{
		NodeID:     nodeID,
		Name:       name,
		PeerSecret: secret,
	})
}

func (m *Manager) defaultNodeID() string {
	if m.fleet.NodeID != "" {
		return m.fleet.NodeID
	}
	var base string
	if m.server.ServerName != "" {
		base = sanitizeID(m.server.ServerName)
	} else {
		host, err := os.Hostname()
		if err != nil || host == "" {
			base = "hermes-node"
		} else {
			base = sanitizeID(host)
		}
	}
	suffix, err := generateSecret()
	if err != nil {
		return base
	}
	return base + "-" + suffix[:8]
}

func (m *Manager) defaultName(nodeID string) string {
	if m.server.ServerName != "" {
		return m.server.ServerName
	}
	return nodeID
}

func sanitizeID(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.ReplaceAll(s, " ", "-")
	return s
}

func (m *Manager) LocalSettings() (*models.NodeSettings, error) {
	return m.db.GetNodeSettings()
}

func (m *Manager) LocalAddress() string {
	if m.server.DomainURL != "" {
		return NormalizeAddress(m.server.DomainURL)
	}
	return ""
}

func (m *Manager) LocalNodeInfo() (models.FleetNodeInfo, error) {
	settings, err := m.db.GetNodeSettings()
	if err != nil {
		return models.FleetNodeInfo{}, err
	}
	if settings == nil {
		return models.FleetNodeInfo{}, fmt.Errorf("node settings not initialized")
	}
	return models.FleetNodeInfo{
		NodeID:  settings.NodeID,
		Name:    settings.Name,
		Address: m.LocalAddress(),
	}, nil
}

func (m *Manager) PeerSecret() (string, error) {
	settings, err := m.db.GetNodeSettings()
	if err != nil {
		return "", err
	}
	if settings == nil {
		return "", fmt.Errorf("node settings not initialized")
	}
	return settings.PeerSecret, nil
}

func (m *Manager) ListPeersResponse() (*models.FleetPeersResponse, error) {
	local, err := m.LocalNodeInfo()
	if err != nil {
		return nil, err
	}
	peers, err := m.db.ListPeers()
	if err != nil {
		return nil, err
	}
	if peers == nil {
		peers = []models.Peer{}
	}
	for i := range peers {
		peers[i].PeerSecret = ""
	}
	return &models.FleetPeersResponse{
		Local:  local,
		Peers:  peers,
		Domain: m.server.DomainURL,
	}, nil
}

func (m *Manager) AddPeer(name, address, peerSecret string) (*models.Peer, error) {
	name = strings.TrimSpace(name)
	address = NormalizeAddress(address)
	peerSecret = strings.TrimSpace(peerSecret)
	if name == "" || address == "" || peerSecret == "" {
		return nil, fmt.Errorf("display name, peer URL, and remote secret are required")
	}
	if err := validatePeerURL(address); err != nil {
		return nil, err
	}

	local, err := m.LocalSettings()
	if err != nil {
		return nil, err
	}
	if local == nil {
		return nil, fmt.Errorf("node settings not initialized")
	}

	callback := m.callbackAddress()
	if callback == "" {
		return nil, fmt.Errorf("set HERMES_DOMAIN_URL to this node's public URL before adding peers")
	}

	payload := models.FleetPeerPayload{
		NodeID:     local.NodeID,
		Name:       local.Name,
		Address:    callback,
		PeerSecret: local.PeerSecret,
	}
	respInfo, err := m.postPeerJSON(address+"/api/fleet/handshake", peerSecret, payload)
	if err != nil {
		return nil, fmt.Errorf("handshake failed: %w", err)
	}
	if respInfo.NodeID == local.NodeID {
		return nil, fmt.Errorf("cannot add this node as a peer of itself")
	}

	// Outbound callbacks use the admin-entered URL, not the remote handshake response.
	peerAddress := address

	peer := &models.Peer{
		NodeID:     respInfo.NodeID,
		Name:       respInfo.Name,
		Address:    peerAddress,
		PeerSecret: peerSecret,
		Status:     models.PeerStatusOnline,
	}
	now := time.Now().UTC()
	peer.LastSeenAt = &now
	// The node ID comes from the remote, which may claim another peer's.
	if err := m.registerPeer(peer, true); err != nil {
		if errors.Is(err, ErrPeerConflict) {
			return nil, err
		}
		return nil, fmt.Errorf("handshake ok but failed to save peer locally (retry add peer): %w", err)
	}
	// The peer is paired either way: if setup fails, say because the peer
	// is too old, the record stays unsecured and setup can be run again.
	if err := m.SecurePeer(context.Background(), peer.ID); err != nil {
		log.Printf("fleet: peer %d paired but not secured: %v", peer.ID, err)
	}
	return peer, nil
}

func (m *Manager) callbackAddress() string {
	if m.server.DomainURL != "" {
		return NormalizeAddress(m.server.DomainURL)
	}
	return ""
}

func (m *Manager) RemovePeer(id int64) error {
	m.mu.Lock()
	delete(m.missCounts, id)
	delete(m.lastOfflineNotify, id)
	delete(m.lastOnlineNotify, id)
	m.mu.Unlock()
	return m.db.DeletePeer(id)
}

func (m *Manager) HandleHandshake(payload models.FleetPeerPayload) (models.FleetNodeInfo, error) {
	payload.NodeID = strings.TrimSpace(payload.NodeID)
	payload.Name = strings.TrimSpace(payload.Name)
	payload.Address = NormalizeAddress(payload.Address)
	payload.PeerSecret = strings.TrimSpace(payload.PeerSecret)

	if payload.NodeID == "" || payload.Name == "" || payload.Address == "" || payload.PeerSecret == "" {
		return models.FleetNodeInfo{}, fmt.Errorf("node_id, name, address, and peer_secret are required")
	}
	if err := validatePeerCallbackURL(payload.Address); err != nil {
		return models.FleetNodeInfo{}, err
	}

	local, err := m.LocalSettings()
	if err != nil {
		return models.FleetNodeInfo{}, err
	}
	if local == nil {
		return models.FleetNodeInfo{}, fmt.Errorf("node settings not initialized")
	}
	if payload.NodeID == local.NodeID {
		return models.FleetNodeInfo{}, fmt.Errorf("cannot register this node as its own peer")
	}

	now := time.Now().UTC()
	peer := &models.Peer{
		NodeID:     payload.NodeID,
		Name:       payload.Name,
		Address:    payload.Address,
		PeerSecret: payload.PeerSecret,
		Status:     models.PeerStatusOnline,
		LastSeenAt: &now,
	}
	if err := m.registerPeer(peer, false); err != nil {
		return models.FleetNodeInfo{}, err
	}

	return m.LocalNodeInfo()
}

// registerPeer saves a peer from either side of a handshake. Every paired
// peer knows this node's secret, so an inbound handshake does not say who
// is calling, and an outbound one only has the remote's word for its node
// ID. A secured record is never replaced; it has to be removed first. Any
// other is only replaced along with the secret it is registered with, and no two records may hold one secret. That secret is also known
// to the peer's other peers, so only adminURL, set when this node's admin
// typed the address, may change a record's node ID or address. UpsertPeer
// matches on node ID and on address, so both are checked.
func (m *Manager) registerPeer(peer *models.Peer, adminURL bool) error {
	// Held across check and save so concurrent handshakes cannot both pass.
	m.mu.Lock()
	defer m.mu.Unlock()

	peers, err := m.db.ListPeers()
	if err != nil {
		return err
	}
	for _, p := range peers {
		sameID, sameAddr := p.NodeID == peer.NodeID, p.Address == peer.Address
		known := sameID || sameAddr
		moved := known && !adminURL && !(sameID && sameAddr)
		secured := known && p.PairKey != ""
		if secured || known != auth.SafeSecretEqual(p.PeerSecret, peer.PeerSecret) || moved {
			log.Printf("fleet: rejected pairing that conflicts with peer %d", p.ID)
			return ErrPeerConflict
		}
	}
	if err := m.db.UpsertPeer(peer); err != nil {
		return err
	}
	m.missCounts[peer.ID] = 0
	return nil
}

func (m *Manager) HandleHeartbeat(token string, payload models.FleetPeerPayload) error {
	peer, err := m.peerBySecret(token)
	if err != nil {
		return err
	}
	if peer == nil {
		return fmt.Errorf("unknown peer")
	}

	payload.NodeID = strings.TrimSpace(payload.NodeID)
	if payload.NodeID != "" && payload.NodeID != peer.NodeID {
		return fmt.Errorf("node_id mismatch")
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	current, err := m.db.GetPeer(peer.ID)
	if err != nil || current == nil {
		return fmt.Errorf("unknown peer")
	}
	prevStatus := current.Status

	now := time.Now().UTC()
	if payload.Name != "" {
		current.Name = strings.TrimSpace(payload.Name)
	}
	// payload.Address is ignored: the secret that authenticates a heartbeat
	// is also known to the peer's other peers, so it must not move the URL
	// this node sends its own secret to.
	current.Status = models.PeerStatusOnline
	current.LastSeenAt = &now
	if err := m.db.UpsertPeer(current); err != nil {
		return err
	}
	m.missCounts[current.ID] = 0
	m.maybeNotifyTransitionLocked(current.ID, current.Name, prevStatus, models.PeerStatusOnline)
	return nil
}

func (m *Manager) AuthenticatePeerSecret(token string) bool {
	peer, err := m.peerBySecret(token)
	return err == nil && peer != nil
}

// PeerByToken returns the peer whose pair key, current or pending, is
// token, or nil when no peer, or more than one, holds it. Use it where
// the caller's identity matters and not just membership: a node secret is
// known to all of a node's peers, so it never identifies one. The node
// secret of a peer that is not secured yields ErrPeerNotSecured.
func (m *Manager) PeerByToken(token string) (*models.Peer, error) {
	if token == "" {
		return nil, nil
	}
	peers, err := m.db.ListPeers()
	if err != nil {
		return nil, err
	}
	var matched []models.Peer
	legacy := false
	for _, p := range peers {
		switch {
		case p.PairKey != "" && auth.SafeSecretEqual(token, p.PairKey),
			p.PairKeyPending != "" && auth.SafeSecretEqual(token, p.PairKeyPending):
			matched = append(matched, p)
		case p.PairKey == "" && auth.SafeSecretEqual(token, p.PeerSecret):
			legacy = true
		}
	}
	switch {
	case len(matched) == 0 && legacy:
		return nil, ErrPeerNotSecured
	case len(matched) != 1:
		return nil, nil
	case matched[0].PairKey != token:
		return m.promotePending(matched[0].ID, token)
	}
	return &matched[0], nil
}

// peerBySecret returns the peer that may authenticate with token: by its
// pair key once secured, by its node secret before. A pending key is also
// accepted and made current, which recovers from a lost reply to our offer.
func (m *Manager) peerBySecret(token string) (*models.Peer, error) {
	if token == "" {
		return nil, nil
	}
	peers, err := m.db.ListPeers()
	if err != nil {
		return nil, err
	}
	var matched *models.Peer
	for i := range peers {
		p := peers[i]
		if p.PairKeyPending != "" && auth.SafeSecretEqual(token, p.PairKeyPending) {
			return m.promotePending(p.ID, token)
		}
		current := p.PairKey
		if current == "" {
			current = p.PeerSecret
		}
		if auth.SafeSecretEqual(token, current) {
			matched = &p
		}
	}
	return matched, nil
}

// promotePending makes key, the peer's pending key, current.
func (m *Manager) promotePending(id int64, key string) (*models.Peer, error) {
	promoteErr := m.db.PromotePeerPairKey(id, key)
	peer, err := m.db.GetPeer(id)
	if err != nil {
		return nil, err
	}
	// Another request may have promoted it first.
	if peer == nil || peer.PairKey != key {
		return nil, promoteErr
	}
	return peer, nil
}

func (m *Manager) UpdateLocal(name string, regenerateSecret bool) (*models.NodeSettings, error) {
	settings, err := m.db.GetNodeSettings()
	if err != nil {
		return nil, err
	}
	if settings == nil {
		return nil, fmt.Errorf("node settings not initialized")
	}
	if name = strings.TrimSpace(name); name != "" {
		settings.Name = name
	}
	if regenerateSecret {
		secret, err := generateSecret()
		if err != nil {
			return nil, err
		}
		settings.PeerSecret = secret
	}
	if err := m.db.SaveNodeSettings(settings); err != nil {
		return nil, err
	}
	return settings, nil
}

func (m *Manager) Start() {
	go m.loop()
}

func (m *Manager) Stop() {
	select {
	case <-m.stopCh:
	default:
		close(m.stopCh)
	}
}

func (m *Manager) loop() {
	ticker := time.NewTicker(heartbeatInterval)
	defer ticker.Stop()

	m.checkPeers()

	for {
		select {
		case <-m.stopCh:
			return
		case <-ticker.C:
			m.checkPeers()
		}
	}
}

func (m *Manager) checkPeers() {
	peers, err := m.db.ListPeers()
	if err != nil {
		log.Printf("fleet: list peers: %v", err)
		return
	}
	if len(peers) == 0 {
		return
	}

	local, err := m.LocalSettings()
	if err != nil || local == nil {
		log.Printf("fleet: local settings: %v", err)
		return
	}

	payload := models.FleetPeerPayload{
		NodeID:  local.NodeID,
		Name:    local.Name,
		Address: m.callbackAddress(),
	}

	var wg sync.WaitGroup
	for _, peer := range peers {
		wg.Add(1)
		go func(p models.Peer) {
			defer wg.Done()
			m.pingPeer(p, local, payload)
		}(peer)
	}
	wg.Wait()
}

func (m *Manager) pingPeer(peer models.Peer, local *models.NodeSettings, payload models.FleetPeerPayload) {
	// A secured peer only ever gets the pair key, never the node secret.
	secret := peer.PairKey
	if secret == "" {
		secret = local.PeerSecret
	}
	err := m.postPeer(addressJoin(peer.Address, "/api/fleet/heartbeat"), secret, payload)
	now := time.Now().UTC()

	m.mu.Lock()
	defer m.mu.Unlock()

	if err != nil {
		current, loadErr := m.db.GetPeer(peer.ID)
		if loadErr == nil && current != nil && current.LastSeenAt != nil {
			grace := heartbeatInterval * time.Duration(offlineThreshold)
			if time.Since(*current.LastSeenAt) < grace {
				return
			}
		}
		m.missCounts[peer.ID]++
		if m.missCounts[peer.ID] >= offlineThreshold {
			var lastSeen *time.Time
			if current != nil {
				lastSeen = current.LastSeenAt
			}
			m.setPeerStatusLocked(peer, models.PeerStatusOffline, lastSeen)
		}
		return
	}

	m.missCounts[peer.ID] = 0
	m.setPeerStatusLocked(peer, models.PeerStatusOnline, &now)
}

func (m *Manager) setPeerStatusLocked(peer models.Peer, status models.PeerStatus, lastSeen *time.Time) {
	current, err := m.db.GetPeer(peer.ID)
	if err != nil || current == nil {
		log.Printf("fleet: load peer %d status: %v", peer.ID, err)
		return
	}
	prev := current.Status
	if prev == status {
		if status == models.PeerStatusOnline && lastSeen != nil {
			if err := m.db.UpdatePeerStatus(peer.ID, status, lastSeen); err != nil {
				log.Printf("fleet: refresh peer %d last_seen: %v", peer.ID, err)
			}
		}
		return
	}
	if status == models.PeerStatusOffline && current.LastSeenAt != nil {
		grace := heartbeatInterval * time.Duration(offlineThreshold)
		if time.Since(*current.LastSeenAt) < grace {
			return
		}
	}
	if err := m.db.UpdatePeerStatus(peer.ID, status, lastSeen); err != nil {
		log.Printf("fleet: update peer %d status: %v", peer.ID, err)
		return
	}
	m.maybeNotifyTransitionLocked(peer.ID, current.Name, prev, status)
}

func (m *Manager) maybeNotifyTransitionLocked(peerID int64, name string, prev, next models.PeerStatus) {
	if prev == next {
		return
	}
	var title, body string
	switch next {
	case models.PeerStatusOffline:
		title = "Peer Offline: " + name
		body = name + " is unreachable."
	case models.PeerStatusOnline:
		if prev != models.PeerStatusOffline && prev != models.PeerStatusUnknown {
			return
		}
		title = "Peer Online: " + name
		body = name + " is back online."
	default:
		return
	}
	var last map[int64]time.Time
	switch next {
	case models.PeerStatusOffline:
		last = m.lastOfflineNotify
	case models.PeerStatusOnline:
		last = m.lastOnlineNotify
	}
	if t, ok := last[peerID]; ok && time.Since(t) < notifyCooldown {
		return
	}
	last[peerID] = time.Now()
	m.notifier.SystemNotify(title, body)
}

func (m *Manager) postPeer(target, secret string, payload models.FleetPeerPayload) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+secret)

	resp, err := m.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("remote returned %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	return nil
}

func (m *Manager) postPeerJSON(target, secret string, payload models.FleetPeerPayload) (models.FleetNodeInfo, error) {
	var info models.FleetNodeInfo
	body, err := json.Marshal(payload)
	if err != nil {
		return info, err
	}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return info, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+secret)

	resp, err := m.client.Do(req)
	if err != nil {
		return info, err
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return info, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return info, fmt.Errorf("remote returned %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	if len(respBody) > 0 {
		if err := json.Unmarshal(respBody, &info); err != nil {
			return info, err
		}
	}
	return info, nil
}

func NormalizeAddress(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return strings.TrimRight(raw, "/")
	}
	u.Path = strings.TrimRight(u.Path, "/")
	if u.Path == "/" {
		u.Path = ""
	}
	return strings.TrimRight(u.String(), "/")
}

func addressJoin(base, path string) string {
	return strings.TrimRight(base, "/") + path
}

func validatePeerURL(address string) error {
	u, err := url.Parse(address)
	if err != nil || u.Host == "" {
		return fmt.Errorf("invalid peer URL")
	}
	switch u.Scheme {
	case "http", "https":
		return nil
	default:
		return fmt.Errorf("peer URL must use http or https")
	}
}

func validatePeerCallbackURL(address string) error {
	if err := validatePeerURL(address); err != nil {
		return err
	}
	if isBlockedPeerHost(peerHost(address)) {
		return fmt.Errorf("peer callback URL is not allowed")
	}
	return nil
}

func peerHost(address string) string {
	u, err := url.Parse(address)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

func isBlockedPeerHost(host string) bool {
	switch host {
	case "localhost", "169.254.169.254", "metadata.google.internal", "metadata":
		return true
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	return ip.IsLoopback() || ip.IsLinkLocalUnicast()
}

func generateSecret() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
