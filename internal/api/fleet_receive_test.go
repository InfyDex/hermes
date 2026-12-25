package api_test

import (
	"bytes"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/hermes-scheduler/hermes/internal/api"
	"github.com/hermes-scheduler/hermes/internal/auth"
	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/config"
	"github.com/hermes-scheduler/hermes/internal/database"
	"github.com/hermes-scheduler/hermes/internal/fleet"
	"github.com/hermes-scheduler/hermes/internal/models"
	"github.com/hermes-scheduler/hermes/internal/notifier"
	"github.com/hermes-scheduler/hermes/internal/testutil"
)

type receiveFixture struct {
	t       *testing.T
	db      *database.DB
	mgr     *fleet.Manager
	prov    *backup.Provisioner
	handler http.Handler
	syncs   int
}

func newReceiveFixture(t *testing.T) *receiveFixture {
	t.Helper()
	db := testutil.TestDB(t)
	notif := notifier.New(db, &config.NotifyConfig{}, "http://recv.test", "recv")
	mgr, err := fleet.New(db, notif, config.ServerConfig{DomainURL: "http://recv.test"}, config.FleetConfig{NodeID: "recv"})
	if err != nil {
		t.Fatalf("fleet.New: %v", err)
	}
	sealer, err := backup.NewSealer(strings.Repeat("k", 32))
	if err != nil {
		t.Fatal(err)
	}
	f := &receiveFixture{t: t, db: db, mgr: mgr}
	f.prov = &backup.Provisioner{Store: db, Sealer: sealer, BaseURL: "https://recv.test:8000",
		Sync: func() error { f.syncs++; return nil }}
	f.handler = auth.PeerHeartbeatMiddleware(mgr.AuthenticatePeerSecret)(api.FleetReceiveRepo(mgr, f.prov))
	if err := db.SetReceiveEnabled(true); err != nil {
		t.Fatal(err)
	}
	f.pair("alpha", "alpha-secret")
	f.secure("alpha", "alpha-key")
	f.pair("beta", "beta-secret")
	f.secure("beta", "beta-key")
	return f
}

func (f *receiveFixture) pair(node, secret string) {
	f.t.Helper()
	_, err := f.mgr.HandleHandshake(models.FleetPeerPayload{
		NodeID: node, Name: node, Address: "http://" + node + ".test:4376", PeerSecret: secret,
	})
	if err != nil {
		f.t.Fatalf("handshake: %v", err)
	}
}

func (f *receiveFixture) secure(node, key string) {
	f.t.Helper()
	peers, err := f.db.ListPeers()
	if err != nil {
		f.t.Fatal(err)
	}
	for _, p := range peers {
		if p.NodeID == node {
			if err := f.db.SetPeerPairKey(p.ID, key); err != nil {
				f.t.Fatal(err)
			}
			return
		}
	}
	f.t.Fatalf("no peer %q", node)
}

func (f *receiveFixture) post(secret, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/fleet/backup/repo", strings.NewReader(body))
	if secret != "" {
		req.Header.Set("Authorization", "Bearer "+secret)
	}
	rr := httptest.NewRecorder()
	f.handler.ServeHTTP(rr, req)
	return rr
}

func (f *receiveFixture) grant(secret, body string) backup.ReceiveGrant {
	f.t.Helper()
	rr := f.post(secret, body)
	if rr.Code != http.StatusOK {
		f.t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	var g backup.ReceiveGrant
	if err := json.Unmarshal(rr.Body.Bytes(), &g); err != nil {
		f.t.Fatal(err)
	}
	return g
}

func (f *receiveFixture) repos() []models.ReceiveRepo {
	f.t.Helper()
	repos, err := f.db.ListReceiveRepos()
	if err != nil {
		f.t.Fatal(err)
	}
	return repos
}

func TestReceiveProvisionOKAndIdempotent(t *testing.T) {
	f := newReceiveFixture(t)
	first := f.grant("alpha-key", `{"node_id":"alpha"}`)
	if !models.ValidReceiveName(first.Username) || len(first.Password) < 32 ||
		first.URL != "https://recv.test:8000/"+first.Username+"/main" {
		t.Fatalf("grant = url %q user %q", first.URL, first.Username)
	}
	if second := f.grant("alpha-key", `{}`); second != first {
		t.Fatal("second request returned a different grant")
	}
	if n := len(f.repos()); n != 1 || f.syncs != 1 {
		t.Fatalf("repos=%d syncs=%d", n, f.syncs)
	}
}

func TestReceiveProvisionRefused(t *testing.T) {
	f := newReceiveFixture(t)
	for name, tc := range map[string]struct {
		secret, body string
		want         int
	}{
		"no token":      {"", `{}`, http.StatusUnauthorized},
		"wrong token":   {"nope", `{}`, http.StatusUnauthorized},
		"other peer":    {"beta-key", `{"node_id":"alpha"}`, http.StatusForbidden},
		"unknown field": {"alpha-key", `{"peer_id":2}`, http.StatusBadRequest},
		"bad password":  {"alpha-key", `{"repo_password":"a\nb"}`, http.StatusBadRequest},
	} {
		if rr := f.post(tc.secret, tc.body); rr.Code != tc.want {
			t.Errorf("%s: status=%d want %d", name, rr.Code, tc.want)
		}
	}
	if err := f.db.SetReceiveEnabled(false); err != nil {
		t.Fatal(err)
	}
	if rr := f.post("alpha-key", `{}`); rr.Code != http.StatusForbidden {
		t.Errorf("receiving off: status=%d", rr.Code)
	}
	if n := len(f.repos()); n != 0 {
		t.Fatalf("refused requests created %d repos", n)
	}
}

func TestReceiveProvisionUnavailable(t *testing.T) {
	f := newReceiveFixture(t)
	f.prov.BaseURL = ""
	if rr := f.post("alpha-key", `{}`); rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("no URL: status=%d", rr.Code)
	}
	f.prov.BaseURL, f.prov.Sealer = "http://x:1", nil
	if rr := f.post("alpha-key", `{}`); rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("no key: status=%d", rr.Code)
	}
}

func TestReceiveProvisionPeersAreSeparate(t *testing.T) {
	f := newReceiveFixture(t)
	a, b := f.grant("alpha-key", `{}`), f.grant("beta-key", `{}`)
	if a.Username == b.Username || a.Password == b.Password || a.URL == b.URL {
		t.Fatal("peers share a repository or credentials")
	}
	// Two peers with one key cannot be told apart.
	if err := f.db.UpsertPeer(&models.Peer{NodeID: "gamma", Name: "gamma",
		Address: "http://gamma.test:4376", PeerSecret: "gamma-secret"}); err != nil {
		t.Fatal(err)
	}
	f.secure("gamma", "beta-key")
	if rr := f.post("beta-key", `{}`); rr.Code != http.StatusUnauthorized {
		t.Fatalf("ambiguous key: status=%d", rr.Code)
	}
}

// A third node paired with alpha holds alpha's node secret; it must not
// get alpha's repository with it.
func TestReceiveNodeSecretDoesNotIdentifyPeer(t *testing.T) {
	f := newReceiveFixture(t)
	victim := f.grant("alpha-key", `{"repo_password":"victim-repo-password"}`)
	before := f.repos()[0].SealedRepoPassword

	refused := func(want int, message string) {
		t.Helper()
		rr := f.post("alpha-secret", `{"node_id":"alpha","repo_password":"attacker"}`)
		if rr.Code != want || !strings.Contains(rr.Body.String(), message) ||
			strings.Contains(rr.Body.String(), victim.Password) {
			t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
		}
	}
	refused(http.StatusUnauthorized, "unauthorized")
	f.secure("alpha", "") // the same record before it is secured
	refused(http.StatusPreconditionFailed, "upgrade peer and secure pairing")

	if len(f.repos()) != 1 || f.repos()[0].SealedRepoPassword != before {
		t.Fatal("refused requests changed the repository")
	}
}

func TestReceiveAcceptsPendingPairKey(t *testing.T) {
	f := newReceiveFixture(t)
	peer, err := f.mgr.PeerByToken("alpha-key")
	if err != nil || peer == nil {
		t.Fatalf("peer = %v, %v", peer, err)
	}
	if err := f.db.SetPeerPairKeyPending(peer.ID, "alpha-next"); err != nil {
		t.Fatal(err)
	}
	got, err := f.mgr.PeerByToken("alpha-next")
	if err != nil || got == nil || got.ID != peer.ID || got.PairKey != "alpha-next" {
		t.Fatalf("pending key: %v, %v", got, err)
	}
}

// The handshake refuses to replace a peer's secret; should a record
// change anyway, that must still not yield the peer's repository.
func TestReceiveProvisionRefusesTakenOverPeer(t *testing.T) {
	f := newReceiveFixture(t)
	victim := f.grant("alpha-key", `{"repo_password":"victim-repo-password"}`)
	before := f.repos()[0].SealedRepoPassword

	if err := f.db.UpsertPeer(&models.Peer{NodeID: "alpha", Name: "alpha",
		Address: "http://alpha.test:4376", PeerSecret: "attacker-secret"}); err != nil {
		t.Fatal(err)
	}
	rr := f.post("alpha-key", `{"repo_password":"attacker"}`)
	if rr.Code != http.StatusConflict || strings.Contains(rr.Body.String(), victim.Password) {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	if f.repos()[0].SealedRepoPassword != before {
		t.Fatal("repository password was overwritten")
	}
}

func TestReceiveProvisionRepoPasswordAndRedaction(t *testing.T) {
	f := newReceiveFixture(t)
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	const secret = "super-secret-repo-password"
	shared := func() string {
		t.Helper()
		sealed := f.repos()[0].SealedRepoPassword
		if sealed == "" {
			return ""
		}
		plain, err := f.prov.Sealer.Open(sealed)
		if err != nil {
			t.Fatal(err)
		}
		return plain
	}

	rr := f.post("alpha-key", `{"repo_password":"`+secret+`"}`)
	if rr.Code != http.StatusOK || strings.Contains(rr.Body.String(), secret) ||
		strings.Contains(rr.Body.String(), "v1:") {
		t.Fatal("response failed or leaked the repository password")
	}
	if shared() != secret {
		t.Fatal("password not stored sealed")
	}
	if rr.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("credentials may be cached")
	}
	password := f.grant("alpha-key", `{}`).Password // omitted: kept
	if shared() != secret {
		t.Fatal("omitting the password withdrew it")
	}
	f.grant("alpha-key", `{"repo_password":"rotated"}`)
	if shared() != "rotated" {
		t.Fatal("password not replaced")
	}
	f.grant("alpha-key", `{"repo_password":""}`)
	if shared() != "" {
		t.Fatal("password not withdrawn")
	}

	out, err := json.Marshal(f.repos())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "v1:") {
		t.Fatal("repo JSON exposes sealed values")
	}
	_ = f.db.Close() // force the logged internal-error path
	if rr := f.post("alpha-key", `{"repo_password":"`+secret+`"}`); rr.Code == http.StatusOK {
		t.Fatal("expected failure on closed database")
	}
	for _, leak := range []string{secret, password, "alpha-key"} {
		if strings.Contains(logs.String(), leak) {
			t.Fatal("a secret was logged")
		}
	}
}
