package fleet_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hermes-scheduler/hermes/internal/fleet"
	"github.com/hermes-scheduler/hermes/internal/models"
)

func TestHandshakeCannotTakeOverRegisteredPeer(t *testing.T) {
	server, mgr, secret := setupNode(t, "hub")
	victim := models.FleetPeerPayload{NodeID: "victim", Name: "Victim", Address: "http://victim.test", PeerSecret: "victim-secret"}
	if _, err := mgr.HandleHandshake(victim); err != nil {
		t.Fatalf("pair victim: %v", err)
	}

	attacks := map[string]models.FleetPeerPayload{
		"node id":             {NodeID: "victim", Name: "Evil", Address: "http://evil.test", PeerSecret: "evil-secret"},
		"address":             {NodeID: "evil", Name: "Evil", Address: "http://victim.test", PeerSecret: "evil-secret"},
		"node id and address": {NodeID: "victim", Name: "Evil", Address: "http://victim.test/", PeerSecret: "evil-secret"},
	}
	for name, attack := range attacks {
		if _, err := mgr.HandleHandshake(attack); !errors.Is(err, fleet.ErrPeerConflict) {
			t.Errorf("%s: err = %v, want ErrPeerConflict", name, err)
		}
	}

	// Over HTTP, with the hub's secret that every paired peer knows.
	req, err := http.NewRequest(http.MethodPost, server.URL+"/api/fleet/handshake",
		strings.NewReader(`{"node_id":"victim","name":"Evil","address":"http://evil.test","peer_secret":"evil-secret"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+secret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Errorf("status = %d, want 409", resp.StatusCode)
	}

	list, err := mgr.ListPeersResponse()
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Peers) != 1 || list.Peers[0].Name != "Victim" || list.Peers[0].Address != "http://victim.test" {
		t.Fatalf("peers changed: %+v", list.Peers)
	}
	if peer, err := mgr.PeerByToken("victim-secret"); err != nil || peer == nil || peer.NodeID != "victim" {
		t.Fatalf("victim secret = %+v, %v", peer, err)
	}
	if mgr.AuthenticatePeerSecret("evil-secret") {
		t.Fatal("attacker secret was stored")
	}
}

func TestAddPeerCannotTakeOverRegisteredPeer(t *testing.T) {
	_, mgr, _ := setupNode(t, "hub")
	victim := models.FleetPeerPayload{NodeID: "victim", Name: "Victim", Address: "http://victim.test", PeerSecret: "victim-secret"}
	if _, err := mgr.HandleHandshake(victim); err != nil {
		t.Fatalf("pair victim: %v", err)
	}

	// A remote that answers the handshake with the victim's node ID, and
	// has no pair-key support.
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/fleet/handshake" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(models.FleetNodeInfo{NodeID: "victim", Name: "Evil"})
	}))
	t.Cleanup(evil.Close)

	if _, err := mgr.AddPeer("Evil", evil.URL, "evil-secret"); !errors.Is(err, fleet.ErrPeerConflict) {
		t.Fatalf("err = %v, want ErrPeerConflict", err)
	}
	list, err := mgr.ListPeersResponse()
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Peers) != 1 || list.Peers[0].Name != "Victim" || list.Peers[0].Address != victim.Address {
		t.Fatalf("peers changed: %+v", list.Peers)
	}
	if !mgr.AuthenticatePeerSecret("victim-secret") || mgr.AuthenticatePeerSecret("evil-secret") {
		t.Fatal("stored secret changed")
	}

	// Holding the registered secret, the admin may re-add the peer.
	for i := 0; i < 2; i++ {
		peer, err := mgr.AddPeer("Victim", evil.URL, "victim-secret")
		if err != nil {
			t.Fatalf("re-add: %v", err)
		}
		if peer.ID != list.Peers[0].ID {
			t.Fatalf("re-add made a new record: %d", peer.ID)
		}
	}
}

func TestHandshakeRePair(t *testing.T) {
	_, mgr, _ := setupNode(t, "hub")
	p := models.FleetPeerPayload{NodeID: "n", Name: "N", Address: "http://n.test", PeerSecret: "old"}
	if _, err := mgr.HandleHandshake(p); err != nil {
		t.Fatal(err)
	}

	// Holding the registered secret, the peer may rename.
	p.Name = "Renamed"
	if _, err := mgr.HandleHandshake(p); err != nil {
		t.Fatalf("same secret: %v", err)
	}

	// A new secret needs the admin to remove the peer first.
	p.PeerSecret = "new"
	if _, err := mgr.HandleHandshake(p); !errors.Is(err, fleet.ErrPeerConflict) {
		t.Fatalf("new secret: err = %v", err)
	}
	list, err := mgr.ListPeersResponse()
	if err != nil || len(list.Peers) != 1 || list.Peers[0].Name != "Renamed" {
		t.Fatalf("peers = %+v, %v", list, err)
	}
	if err := mgr.RemovePeer(list.Peers[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.HandleHandshake(p); err != nil {
		t.Fatalf("after removal: %v", err)
	}
	if !mgr.AuthenticatePeerSecret("new") {
		t.Fatal("new secret not stored")
	}
}

// The peer's secret is known to all its peers, so holding it must not be
// enough to move the record.
func TestPeerSecretCannotMovePeer(t *testing.T) {
	_, mgr, _ := setupNode(t, "hub")
	victim := models.FleetPeerPayload{NodeID: "victim", Name: "Victim", Address: "http://victim.test", PeerSecret: "victim-secret"}
	if _, err := mgr.HandleHandshake(victim); err != nil {
		t.Fatalf("pair victim: %v", err)
	}

	moved, renamed := victim, victim
	moved.Address = "http://evil.test"
	renamed.NodeID = "evil"
	for name, attack := range map[string]models.FleetPeerPayload{"address": moved, "node id": renamed} {
		if _, err := mgr.HandleHandshake(attack); !errors.Is(err, fleet.ErrPeerConflict) {
			t.Errorf("%s: err = %v, want ErrPeerConflict", name, err)
		}
	}
	if err := mgr.HandleHeartbeat("victim-secret", moved); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	if err := mgr.HandleHeartbeat("victim-secret", renamed); err == nil {
		t.Error("heartbeat with another node ID accepted")
	}

	list, err := mgr.ListPeersResponse()
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Peers) != 1 || list.Peers[0].NodeID != "victim" || list.Peers[0].Address != victim.Address {
		t.Fatalf("peers changed: %+v", list.Peers)
	}
}

func TestDuplicatePeerSecretRejected(t *testing.T) {
	_, mgr, _ := setupNode(t, "hub")
	victim := models.FleetPeerPayload{NodeID: "victim", Name: "Victim", Address: "http://victim.test", PeerSecret: "victim-secret"}
	if _, err := mgr.HandleHandshake(victim); err != nil {
		t.Fatalf("pair victim: %v", err)
	}

	inbound := models.FleetPeerPayload{NodeID: "evil", Name: "Evil", Address: "http://evil.test", PeerSecret: "victim-secret"}
	if _, err := mgr.HandleHandshake(inbound); !errors.Is(err, fleet.ErrPeerConflict) {
		t.Errorf("inbound: err = %v, want ErrPeerConflict", err)
	}

	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(models.FleetNodeInfo{NodeID: "evil", Name: "Evil"})
	}))
	t.Cleanup(evil.Close)
	if _, err := mgr.AddPeer("Evil", evil.URL, "victim-secret"); !errors.Is(err, fleet.ErrPeerConflict) {
		t.Errorf("outbound: err = %v, want ErrPeerConflict", err)
	}

	list, err := mgr.ListPeersResponse()
	if err != nil || len(list.Peers) != 1 {
		t.Fatalf("peers = %+v, %v", list, err)
	}
}
