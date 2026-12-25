package api_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hermes-scheduler/hermes/internal/api"
	"github.com/hermes-scheduler/hermes/internal/auth"
	"github.com/hermes-scheduler/hermes/internal/config"
	"github.com/hermes-scheduler/hermes/internal/database"
	"github.com/hermes-scheduler/hermes/internal/fleet"
	"github.com/hermes-scheduler/hermes/internal/models"
	"github.com/hermes-scheduler/hermes/internal/notifier"
	"github.com/hermes-scheduler/hermes/internal/testutil"
)

type pairAPINode struct {
	db     *database.DB
	mgr    *fleet.Manager
	mux    *http.ServeMux
	url    string
	secret string
}

// newPairAPINode serves the pair-key routes as cmd/server mounts them.
func newPairAPINode(t *testing.T, id string) *pairAPINode {
	t.Helper()
	db := testutil.TestDB(t)
	mgr, err := fleet.New(db, notifier.New(db, &config.NotifyConfig{}, "", id),
		config.ServerConfig{}, config.FleetConfig{NodeID: id})
	if err != nil {
		t.Fatalf("fleet.New: %v", err)
	}
	secret, err := mgr.PeerSecret()
	if err != nil {
		t.Fatal(err)
	}
	peerAuth := auth.PeerAuthMiddleware(func() string { return secret })
	n := &pairAPINode{db: db, mgr: mgr, mux: http.NewServeMux(), secret: secret}
	n.mux.Handle("/api/fleet/pairkey", peerAuth(api.FleetPairKeyOffer(mgr)))
	n.mux.Handle("/api/fleet/pairkey/confirm", peerAuth(api.FleetPairKeyConfirm(mgr)))
	srv := httptest.NewServer(n.mux)
	t.Cleanup(srv.Close)
	n.url = srv.URL
	return n
}

// knows adds a peer row for other on n and returns its ID.
func (n *pairAPINode) knows(t *testing.T, id string, other *pairAPINode) int64 {
	t.Helper()
	p := &models.Peer{NodeID: id, Name: id, Address: other.url, PeerSecret: other.secret}
	if err := n.db.UpsertPeer(p); err != nil {
		t.Fatalf("UpsertPeer: %v", err)
	}
	return p.ID
}

func (n *pairAPINode) post(path, secret, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if secret != "" {
		req.Header.Set("Authorization", "Bearer "+secret)
	}
	rr := httptest.NewRecorder()
	n.mux.ServeHTTP(rr, req)
	return rr
}

func TestFleetPairKeySecuresBothNodes(t *testing.T) {
	p, q := newPairAPINode(t, "p"), newPairAPINode(t, "q")
	qOnP := p.knows(t, "q", q)
	pOnQ := q.knows(t, "p", p)

	if err := p.mgr.SecurePeer(context.Background(), qOnP); err != nil {
		t.Fatalf("SecurePeer: %v", err)
	}
	a, err := p.db.GetPeer(qOnP)
	if err != nil {
		t.Fatal(err)
	}
	b, err := q.db.GetPeer(pOnQ)
	if err != nil {
		t.Fatal(err)
	}
	if a.PairKey == "" || a.PairKey != b.PairKey || a.PairKeyPending != "" {
		t.Fatal("the nodes do not hold the same current key")
	}
}

func TestFleetPairKeyRejects(t *testing.T) {
	p, q := newPairAPINode(t, "p"), newPairAPINode(t, "q")
	q.knows(t, "p", p) // p has no row for q and no pending offer
	key := strings.Repeat("ab", 32)
	offer := `{"node_id":"p","key":"` + key + `"}`
	confirm := `{"node_id":"q","key_sha256":"00"}`
	const offerPath, confirmPath = "/api/fleet/pairkey", "/api/fleet/pairkey/confirm"

	tests := []struct {
		name   string
		node   *pairAPINode
		path   string
		secret string
		body   string
		want   int
	}{
		{"offer without secret", q, offerPath, "", offer, http.StatusUnauthorized},
		{"offer with the offering node's secret", q, offerPath, p.secret, offer, http.StatusUnauthorized},
		{"confirm without secret", p, confirmPath, "", confirm, http.StatusUnauthorized},
		{"confirm with the receiver's secret", p, confirmPath, q.secret, confirm, http.StatusUnauthorized},
		{"offer not JSON", q, offerPath, q.secret, "nope", http.StatusBadRequest},
		{"offer unknown field", q, offerPath, q.secret, `{"node_id":"p","extra":1}`, http.StatusBadRequest},
		{"offer trailing data", q, offerPath, q.secret, offer + "{}", http.StatusBadRequest},
		{"offer short key", q, offerPath, q.secret, `{"node_id":"p","key":"ab"}`, http.StatusBadRequest},
		{"confirm not JSON", p, confirmPath, p.secret, "nope", http.StatusBadRequest},
		{"offer from unknown node", q, offerPath, q.secret, `{"node_id":"x","key":"` + key + `"}`, http.StatusForbidden},
		{"offer the peer does not confirm", q, offerPath, q.secret, offer, http.StatusForbidden},
		{"confirm from unknown node", p, confirmPath, p.secret, confirm, http.StatusForbidden},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rr := tt.node.post(tt.path, tt.secret, tt.body)
			if rr.Code != tt.want {
				t.Fatalf("status = %d, want %d: %s", rr.Code, tt.want, rr.Body)
			}
		})
	}
	peer, err := q.db.GetPeerByNodeID("p")
	if err != nil {
		t.Fatal(err)
	}
	if peer.PairKey != "" {
		t.Fatal("a rejected offer saved a key")
	}
}

type failingPairs struct{ err error }

func (f failingPairs) HandlePairKeyOffer(context.Context, fleet.PairKeyOffer) error { return f.err }
func (f failingPairs) HandlePairKeyConfirm(fleet.PairKeyConfirm) error              { return f.err }

func TestFleetPairKeyErrorStatuses(t *testing.T) {
	for _, tt := range []struct {
		err  error
		want int
	}{
		{fleet.ErrPairBusy, http.StatusConflict},
		{fleet.ErrPairUnauthorized, http.StatusUnauthorized},
		{errors.New("disk detail"), http.StatusInternalServerError},
	} {
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("{}"))
		api.FleetPairKeyOffer(failingPairs{tt.err}).ServeHTTP(rr, req)
		if rr.Code != tt.want {
			t.Errorf("%v: status = %d, want %d", tt.err, rr.Code, tt.want)
		}
		if strings.Contains(rr.Body.String(), "disk detail") {
			t.Errorf("internal error leaked: %s", rr.Body)
		}
	}
}
