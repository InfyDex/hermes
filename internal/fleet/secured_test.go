package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/hermes-scheduler/hermes/internal/auth"
	"github.com/hermes-scheduler/hermes/internal/models"
)

func nodeSecret(t *testing.T, n *pairNode) string {
	t.Helper()
	s, err := n.mgr.PeerSecret()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// securedNodes returns two nodes with a pair key set up, and that key.
func securedNodes(t *testing.T) (p, q *pairNode, qOnP, pOnQ int64, key string) {
	t.Helper()
	p, q, qOnP, pOnQ = pairedNodes(t)
	if err := p.mgr.SecurePeer(context.Background(), qOnP); err != nil {
		t.Fatal(err)
	}
	return p, q, qOnP, pOnQ, wantSecured(t, p, q, qOnP, pOnQ)
}

// heartbeats makes n record the bearer token of each heartbeat it gets.
func heartbeats(n *pairNode) <-chan string {
	got := make(chan string, 1)
	n.hook = func(w http.ResponseWriter, r *http.Request) bool {
		got <- auth.BearerToken(r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusNoContent)
		return true
	}
	return got
}

func TestSecuredPeerUsesOnlyPairKey(t *testing.T) {
	p, q, _, _, key := securedNodes(t)

	got := heartbeats(q)
	p.mgr.checkPeers()
	if token := <-got; token != key {
		t.Fatal("heartbeat to a secured peer did not use the pair key")
	}

	beat := models.FleetPeerPayload{NodeID: p.id, Name: "renamed"}
	if err := q.mgr.HandleHeartbeat(key, beat); err != nil {
		t.Fatalf("pair key: %v", err)
	}
	if !q.mgr.AuthenticatePeerSecret(key) {
		t.Fatal("pair key not authenticated")
	}
	secret := nodeSecret(t, p)
	if err := q.mgr.HandleHeartbeat(secret, beat); err == nil {
		t.Fatal("node secret accepted for a secured peer")
	}
	if q.mgr.AuthenticatePeerSecret(secret) || q.mgr.AuthenticatePeerSecret("") {
		t.Fatal("node secret or empty token authenticated")
	}
}

func TestLegacyPeerStillHeartbeats(t *testing.T) {
	p, q, _, _ := pairedNodes(t)
	got := heartbeats(q)
	p.mgr.checkPeers()
	secret := nodeSecret(t, p)
	if token := <-got; token != secret {
		t.Fatal("heartbeat to a legacy peer did not use the node secret")
	}
	if err := q.mgr.HandleHeartbeat(secret, models.FleetPeerPayload{NodeID: p.id}); err != nil {
		t.Fatal(err)
	}
}

func TestPendingKeyPromotedInbound(t *testing.T) {
	for _, secured := range []bool{false, true} {
		p, q, qOnP, pOnQ := pairedNodes(t)
		old := nodeSecret(t, q)
		if secured {
			old = "old-pair-key"
			if err := p.mgr.db.SetPeerPairKey(qOnP, old); err != nil {
				t.Fatal(err)
			}
		}
		// The reply to p's offer was lost: q holds the key, p has it pending.
		if err := p.mgr.db.SetPeerPairKeyPending(qOnP, "new-key"); err != nil {
			t.Fatal(err)
		}
		if err := q.mgr.db.SetPeerPairKey(pOnQ, "new-key"); err != nil {
			t.Fatal(err)
		}
		if !p.mgr.AuthenticatePeerSecret(old) {
			t.Fatalf("secured=%v: old credential refused before promotion", secured)
		}
		if err := p.mgr.HandleHeartbeat("new-key", models.FleetPeerPayload{NodeID: q.id}); err != nil {
			t.Fatalf("secured=%v: pending key: %v", secured, err)
		}
		wantSecured(t, p, q, qOnP, pOnQ)
		if p.mgr.AuthenticatePeerSecret(old) {
			t.Fatalf("secured=%v: old credential still accepted", secured)
		}
	}
}

func TestPromotePendingAlreadyDoneOrGone(t *testing.T) {
	p, _, qOnP, _, key := securedNodes(t)
	if peer, err := p.mgr.promotePending(qOnP, key); err != nil || peer == nil {
		t.Fatalf("already current: %v, %v", peer, err)
	}
	if peer, err := p.mgr.promotePending(qOnP, "withdrawn"); err == nil || peer != nil {
		t.Fatalf("stale key: %v, %v", peer, err)
	}
}

func TestHandshakeCannotReplaceSecuredPeer(t *testing.T) {
	_, q, _, pOnQ, key := securedNodes(t)
	before, err := q.mgr.db.GetPeer(pOnQ)
	if err != nil {
		t.Fatal(err)
	}
	// Even with the right node ID, address and secret.
	for _, admin := range []bool{false, true} {
		same := *before
		same.ID, same.PairKey = 0, ""
		if err := q.mgr.registerPeer(&same, admin); !errors.Is(err, ErrPeerConflict) {
			t.Errorf("admin=%v: %v", admin, err)
		}
	}
	_, err = q.mgr.HandleHandshake(models.FleetPeerPayload{
		NodeID: before.NodeID, Name: "x", Address: "http://elsewhere.test", PeerSecret: before.PeerSecret,
	})
	if !errors.Is(err, ErrPeerConflict) {
		t.Errorf("inbound: %v", err)
	}
	after, err := q.mgr.db.GetPeer(pOnQ)
	if err != nil {
		t.Fatal(err)
	}
	if after.PairKey != key || after.Address != before.Address || after.Name != before.Name {
		t.Fatal("secured row changed")
	}
}

// addPeerNodes returns unpaired nodes where p can run AddPeer against q.
// The handshake is faked because a real one refuses loopback callbacks.
func addPeerNodes(t *testing.T, legacy bool) (p, q *pairNode) {
	t.Helper()
	p, q = newPairNode(t, "node-p"), newPairNode(t, "node-q")
	p.mgr.server.DomainURL = p.srv.URL
	q.hook = func(w http.ResponseWriter, r *http.Request) bool {
		switch {
		case r.URL.Path == "/api/fleet/handshake":
			q.knows(t, p)
			_ = json.NewEncoder(w).Encode(models.FleetNodeInfo{NodeID: q.id, Name: q.id})
		case legacy:
			w.WriteHeader(http.StatusNotFound)
		default:
			return false
		}
		return true
	}
	return p, q
}

func TestAddPeerSecuresPairing(t *testing.T) {
	p, q := addPeerNodes(t, false)
	peer, err := p.mgr.AddPeer("q", q.srv.URL, nodeSecret(t, q))
	if err != nil {
		t.Fatal(err)
	}
	onQ, err := q.mgr.db.GetPeerByNodeID(p.id)
	if err != nil {
		t.Fatal(err)
	}
	key := wantSecured(t, p, q, peer.ID, onQ.ID)

	// Adding it again must not replace the secured row.
	q.hook = func(w http.ResponseWriter, _ *http.Request) bool {
		_ = json.NewEncoder(w).Encode(models.FleetNodeInfo{NodeID: q.id, Name: "again"})
		return true
	}
	if _, err := p.mgr.AddPeer("again", q.srv.URL, nodeSecret(t, q)); !errors.Is(err, ErrPeerConflict) {
		t.Fatalf("second AddPeer: %v", err)
	}
	if got, _ := p.keys(t, peer.ID); got != key {
		t.Fatal("key changed")
	}
}

func TestAddPeerLegacyPeerStaysUnsecured(t *testing.T) {
	p, q := addPeerNodes(t, true)
	peer, err := p.mgr.AddPeer("q", q.srv.URL, nodeSecret(t, q))
	if err != nil {
		t.Fatal(err)
	}
	if key, _ := p.keys(t, peer.ID); key != "" {
		t.Fatal("legacy peer has a current key")
	}
}
