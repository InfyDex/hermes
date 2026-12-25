package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hermes-scheduler/hermes/internal/auth"
	"github.com/hermes-scheduler/hermes/internal/config"
	"github.com/hermes-scheduler/hermes/internal/database"
	"github.com/hermes-scheduler/hermes/internal/models"
	"github.com/hermes-scheduler/hermes/internal/notifier"
)

type pairNode struct {
	id  string
	mgr *Manager
	srv *httptest.Server
	// hook, if set, answers instead of the node when it returns true.
	hook func(w http.ResponseWriter, r *http.Request) bool
}

// pairStatus is the status mapping the API routes are to use.
func pairStatus(err error) int {
	switch {
	case err == nil:
		return http.StatusOK
	case errors.Is(err, ErrPairUnauthorized):
		return http.StatusUnauthorized
	case errors.Is(err, ErrPairBusy):
		return http.StatusConflict
	case errors.Is(err, ErrPairInvalidKey):
		return http.StatusBadRequest
	default:
		return http.StatusForbidden
	}
}

func (n *pairNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if n.hook != nil && n.hook(w, r) {
		return
	}
	secret, err := n.mgr.PeerSecret()
	if err != nil || !auth.SafeSecretEqual(auth.BearerToken(r.Header.Get("Authorization")), secret) {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch r.URL.Path {
	case pairKeyPath:
		var offer PairKeyOffer
		_ = json.NewDecoder(r.Body).Decode(&offer)
		w.WriteHeader(pairStatus(n.mgr.HandlePairKeyOffer(r.Context(), offer)))
	case pairKeyConfirmPath:
		var req PairKeyConfirm
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.WriteHeader(pairStatus(n.mgr.HandlePairKeyConfirm(req)))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func newPairNode(t *testing.T, id string) *pairNode {
	t.Helper()
	db, err := database.New(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	mgr, err := New(db, notifier.New(db, &config.NotifyConfig{}, "", id),
		config.ServerConfig{}, config.FleetConfig{NodeID: id})
	if err != nil {
		t.Fatal(err)
	}
	n := &pairNode{id: id, mgr: mgr}
	n.srv = httptest.NewServer(n)
	t.Cleanup(n.srv.Close)
	return n
}

// knows registers other on n and returns the row ID.
func (n *pairNode) knows(t *testing.T, other *pairNode) int64 {
	t.Helper()
	secret, err := other.mgr.PeerSecret()
	if err != nil {
		t.Fatal(err)
	}
	p := &models.Peer{NodeID: other.id, Name: other.id, Address: other.srv.URL, PeerSecret: secret}
	if err := n.mgr.db.UpsertPeer(p); err != nil {
		t.Fatal(err)
	}
	return p.ID
}

func (n *pairNode) keys(t *testing.T, id int64) (string, string) {
	t.Helper()
	p, err := n.mgr.db.GetPeer(id)
	if err != nil || p == nil {
		t.Fatalf("GetPeer: %v, %v", p, err)
	}
	return p.PairKey, p.PairKeyPending
}

// pairedNodes returns two paired nodes and each one's row for the other.
func pairedNodes(t *testing.T) (p, q *pairNode, qOnP, pOnQ int64) {
	t.Helper()
	p, q = newPairNode(t, "node-p"), newPairNode(t, "node-q")
	return p, q, p.knows(t, q), q.knows(t, p)
}

func wantSecured(t *testing.T, p, q *pairNode, qOnP, pOnQ int64) string {
	t.Helper()
	pKey, pPending := p.keys(t, qOnP)
	qKey, _ := q.keys(t, pOnQ)
	if pKey == "" || pKey != qKey || pPending != "" {
		t.Fatalf("p = %q (pending %q), q = %q", pKey, pPending, qKey)
	}
	return pKey
}

func TestSecurePeerAndReplace(t *testing.T) {
	p, q, qOnP, pOnQ := pairedNodes(t)
	ctx := context.Background()
	if err := p.mgr.SecurePeer(ctx, qOnP); err != nil {
		t.Fatal(err)
	}
	first := wantSecured(t, p, q, qOnP, pOnQ)
	if len(first) != 2*pairKeyBytes {
		t.Fatalf("key length %d", len(first))
	}

	// Again from the same side, then from the other.
	if err := p.mgr.SecurePeer(ctx, qOnP); err != nil {
		t.Fatal(err)
	}
	second := wantSecured(t, p, q, qOnP, pOnQ)
	if err := q.mgr.SecurePeer(ctx, pOnQ); err != nil {
		t.Fatal(err)
	}
	third := wantSecured(t, q, p, pOnQ, qOnP)
	if first == second || second == third {
		t.Fatal("key was not replaced")
	}
}

func TestPairKeyWrongOrNoPendingOffer(t *testing.T) {
	p, q, qOnP, pOnQ := pairedNodes(t)
	ctx := context.Background()
	ask := PairKeyConfirm{NodeID: q.id, KeySHA256: pairKeyHash("k")}
	if err := p.mgr.HandlePairKeyConfirm(ask); !errors.Is(err, ErrPairNotConfirmed) {
		t.Fatalf("no pending: %v", err)
	}
	if err := p.mgr.db.SetPeerPairKeyPending(qOnP, "other"); err != nil {
		t.Fatal(err)
	}
	if err := p.mgr.HandlePairKeyConfirm(ask); !errors.Is(err, ErrPairNotConfirmed) {
		t.Fatalf("wrong hash: %v", err)
	}
	ask.NodeID = "stranger"
	if err := p.mgr.HandlePairKeyConfirm(ask); !errors.Is(err, ErrPairUnknownPeer) {
		t.Fatalf("unknown node: %v", err)
	}

	// An offer P never made, as from another of Q's peers.
	forged := PairKeyOffer{NodeID: p.id, Key: strings.Repeat("ab", pairKeyBytes)}
	if err := q.mgr.HandlePairKeyOffer(ctx, forged); !errors.Is(err, ErrPairNotConfirmed) {
		t.Fatalf("forged offer: %v", err)
	}
	if key, _ := q.keys(t, pOnQ); key != "" {
		t.Fatalf("forged key saved: %q", key)
	}

	for _, key := range []string{"", "zz", "abcd"} {
		err := q.mgr.HandlePairKeyOffer(ctx, PairKeyOffer{NodeID: p.id, Key: key})
		if !errors.Is(err, ErrPairInvalidKey) {
			t.Errorf("key %q: %v", key, err)
		}
	}
	for _, id := range []string{"", "stranger"} {
		err := q.mgr.HandlePairKeyOffer(ctx, PairKeyOffer{NodeID: id, Key: forged.Key})
		if !errors.Is(err, ErrPairUnknownPeer) {
			t.Errorf("node %q: %v", id, err)
		}
	}
	if err := p.mgr.SecurePeer(ctx, 999); !errors.Is(err, ErrPairUnknownPeer) {
		t.Errorf("unknown row: %v", err)
	}
}

func TestSecurePeerLostReply(t *testing.T) {
	p, q, qOnP, pOnQ := pairedNodes(t)
	q.hook = func(w http.ResponseWriter, r *http.Request) bool {
		q.hook = nil
		q.ServeHTTP(httptest.NewRecorder(), r) // Q acts, the reply is lost
		w.WriteHeader(http.StatusBadGateway)
		return true
	}
	if err := p.mgr.SecurePeer(context.Background(), qOnP); err == nil {
		t.Fatal("want an error")
	}
	pKey, pending := p.keys(t, qOnP)
	qKey, _ := q.keys(t, pOnQ)
	if pKey != "" || pending == "" || qKey != pending {
		t.Fatalf("p = %q (pending %q), q = %q", pKey, pending, qKey)
	}

	if err := p.mgr.SecurePeer(context.Background(), qOnP); err != nil {
		t.Fatal(err)
	}
	wantSecured(t, p, q, qOnP, pOnQ)
}

func TestSecurePeerFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		want   error
	}{
		"old peer":        {http.StatusNotFound, ErrPeerLegacy},
		"old peer method": {http.StatusMethodNotAllowed, ErrPeerLegacy},
		"rotated secret":  {http.StatusUnauthorized, ErrPairUnauthorized},
		"not confirmed":   {http.StatusForbidden, ErrPairNotConfirmed},
		"busy":            {http.StatusConflict, ErrPairBusy},
		"server error":    {http.StatusInternalServerError, nil},
	} {
		p, q, qOnP, pOnQ := pairedNodes(t)
		status := tc.status
		q.hook = func(w http.ResponseWriter, _ *http.Request) bool {
			w.WriteHeader(status)
			return true
		}
		err := p.mgr.SecurePeer(context.Background(), qOnP)
		if err == nil || (tc.want != nil && !errors.Is(err, tc.want)) {
			t.Errorf("%s: err = %v, want %v", name, err, tc.want)
		}
		pKey, _ := p.keys(t, qOnP)
		qKey, _ := q.keys(t, pOnQ)
		if pKey != "" || qKey != "" {
			t.Errorf("%s: keys saved: %q, %q", name, pKey, qKey)
		}
	}

	p, q, qOnP, _ := pairedNodes(t)
	q.srv.Close()
	err := p.mgr.SecurePeer(context.Background(), qOnP)
	if err == nil || strings.Contains(err.Error(), q.srv.URL) {
		t.Fatalf("unreachable: %v", err)
	}
}

func TestSecurePeerRotatedSecret(t *testing.T) {
	// Either node's secret changing since pairing ends in the same error.
	for _, rotateQ := range []bool{true, false} {
		p, q, qOnP, pOnQ := pairedNodes(t)
		rotated := p
		if rotateQ {
			rotated = q
		}
		if _, err := rotated.mgr.UpdateLocal("", true); err != nil {
			t.Fatal(err)
		}
		if err := p.mgr.SecurePeer(context.Background(), qOnP); !errors.Is(err, ErrPairUnauthorized) {
			t.Errorf("rotateQ=%v: %v", rotateQ, err)
		}
		if key, _ := q.keys(t, pOnQ); key != "" {
			t.Errorf("rotateQ=%v: key saved", rotateQ)
		}
	}
}

// Both admins click at once: the second offer is made while the first is
// on its way. Whichever node goes first, both end up with the same key.
func TestSecurePeerSimultaneous(t *testing.T) {
	for _, lowFirst := range []bool{true, false} {
		p, q, qOnP, pOnQ := pairedNodes(t) // "node-p" < "node-q"
		first, second, firstRow, secondRow := p, q, qOnP, pOnQ
		if !lowFirst {
			first, second, firstRow, secondRow = q, p, pOnQ, qOnP
		}
		var secondErr error
		second.hook = func(_ http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path == pairKeyPath {
				second.hook = nil
				secondErr = second.mgr.SecurePeer(context.Background(), secondRow)
			}
			return false
		}
		firstErr := first.mgr.SecurePeer(context.Background(), firstRow)

		lowErr, highErr := firstErr, secondErr
		if !lowFirst {
			lowErr, highErr = secondErr, firstErr
		}
		if lowErr != nil {
			t.Fatalf("lowFirst=%v: low %v, high %v", lowFirst, lowErr, highErr)
		}
		// With the low node first, the high node's offer is refused. The
		// other way round it completes before the low node's arrives.
		if lowFirst && !errors.Is(highErr, ErrPairBusy) {
			t.Fatalf("high node: %v", highErr)
		}
		pKey, _ := p.keys(t, qOnP)
		qKey, _ := q.keys(t, pOnQ)
		if pKey == "" || pKey != qKey {
			t.Fatalf("lowFirst=%v: p = %q, q = %q", lowFirst, pKey, qKey)
		}
	}
}

func TestPairingInProgressRefusesAnother(t *testing.T) {
	p, q, qOnP, pOnQ := pairedNodes(t)
	q.mgr.pairing[pOnQ] = pairInbound
	if err := q.mgr.SecurePeer(context.Background(), pOnQ); !errors.Is(err, ErrPairBusy) {
		t.Fatalf("own offer: %v", err)
	}
	if err := p.mgr.SecurePeer(context.Background(), qOnP); !errors.Is(err, ErrPairBusy) {
		t.Fatalf("second inbound: %v", err)
	}
}
