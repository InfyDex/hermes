package fleet_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hermes-scheduler/hermes/internal/config"
	"github.com/hermes-scheduler/hermes/internal/fleet"
	"github.com/hermes-scheduler/hermes/internal/models"
	"github.com/hermes-scheduler/hermes/internal/testutil"
)

func TestProvisionReceiveRepo(t *testing.T) {
	db := testutil.TestDB(t)
	m, err := fleet.New(db, nil, config.ServerConfig{}, config.FleetConfig{NodeID: "sender"})
	if err != nil {
		t.Fatal(err)
	}
	secret, err := m.PeerSecret()
	if err != nil {
		t.Fatal(err)
	}
	status, reply := http.StatusOK, `{"url":"http://p/u/main","username":"u","password":"pw"}`
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/fleet/backup/repo" || r.Header.Get("Authorization") != "Bearer pair-key" {
			t.Errorf("request %s %q", r.URL.Path, r.Header.Get("Authorization"))
		}
		data, _ := io.ReadAll(r.Body)
		body = string(data)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, reply)
	}))
	defer srv.Close()
	peer := &models.Peer{NodeID: "b", Name: "Bee", Address: srv.URL, PeerSecret: "remote"}
	if err := db.UpsertPeer(peer); err != nil {
		t.Fatal(err)
	}
	if err := db.SetPeerPairKey(peer.ID, "pair-key"); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	grant, err := m.ProvisionReceiveRepo(ctx, peer.ID, nil)
	if err != nil || grant.Username != "u" || grant.Password != "pw" {
		t.Fatalf("grant = %+v, %v", grant, err)
	}
	var sent map[string]interface{}
	if err := json.Unmarshal([]byte(body), &sent); err != nil || sent["node_id"] != "sender" {
		t.Fatalf("body = %s", body)
	}
	if _, ok := sent["repo_password"]; ok {
		t.Fatalf("password sent without opt-in: %s", body)
	}
	empty := ""
	if _, err := m.ProvisionReceiveRepo(ctx, peer.ID, &empty); err != nil || !strings.Contains(body, `"repo_password":""`) {
		t.Fatalf("withdrawal body = %s, %v", body, err)
	}

	pw := "repo-secret"
	// Whatever the peer answers is not repeated, even if it echoes.
	reply = `{"error":"echo repo-secret"}`
	for code, want := range map[int]string{
		401: "pair it again",
		412: "upgrade peer and secure pairing",
		403: "turned off",
		409: "secret changed",
		503: "not configured",
		500: "status 500",
		200: "", // checked below
	} {
		status = code
		_, err := m.ProvisionReceiveRepo(ctx, peer.ID, &pw)
		if code == 200 {
			continue
		}
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), pw) {
			t.Errorf("%d: %v", code, err)
		}
	}
	status, reply = 200, "not json "+pw
	if _, err := m.ProvisionReceiveRepo(ctx, peer.ID, &pw); err == nil || strings.Contains(err.Error(), pw) {
		t.Fatalf("bad reply: %v", err)
	}

	srv.Close()
	_, err = m.ProvisionReceiveRepo(ctx, peer.ID, &pw)
	if err == nil || !strings.Contains(err.Error(), "unreachable") || strings.Contains(err.Error(), pw) ||
		strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "pair-key") {
		t.Fatalf("unreachable: %v", err)
	}
	if _, err := m.ProvisionReceiveRepo(ctx, 999, nil); err == nil {
		t.Fatal("unknown peer accepted")
	}
}

func TestReceiveStatus(t *testing.T) {
	db := testutil.TestDB(t)
	m, err := fleet.New(db, nil, config.ServerConfig{}, config.FleetConfig{NodeID: "sender"})
	if err != nil {
		t.Fatal(err)
	}
	secret, err := m.PeerSecret()
	if err != nil {
		t.Fatal(err)
	}
	status, reply := http.StatusOK, `{"provisioned":true,"used_bytes":7,"check":{"status":"ok"}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/fleet/backup/status" ||
			r.Header.Get("Authorization") != "Bearer pair-key" {
			t.Errorf("request %s %s %q", r.Method, r.URL.Path, r.Header.Get("Authorization"))
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, reply)
	}))
	defer srv.Close()
	peer := &models.Peer{NodeID: "b", Name: "Bee", Address: srv.URL, PeerSecret: "remote"}
	if err := db.UpsertPeer(peer); err != nil {
		t.Fatal(err)
	}
	if err := db.SetPeerPairKey(peer.ID, "pair-key"); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	got, err := m.ReceiveStatus(ctx, peer.ID)
	if err != nil || !got.Provisioned || got.UsedBytes != 7 || got.Check.Status != "ok" {
		t.Fatalf("status = %+v, %v", got, err)
	}
	reply = `{"check":{"status":"<script>"}}`
	if _, err := m.ReceiveStatus(ctx, peer.ID); err == nil || strings.Contains(err.Error(), "script") {
		t.Fatalf("unknown check status: %v", err)
	}
	status = http.StatusForbidden
	if _, err := m.ReceiveStatus(ctx, peer.ID); err == nil || !strings.Contains(err.Error(), "turned off") {
		t.Fatalf("receiving off: %v", err)
	}
	srv.Close()
	if _, err := m.ReceiveStatus(ctx, peer.ID); err == nil || !strings.Contains(err.Error(), "unreachable") ||
		strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "pair-key") {
		t.Fatalf("unreachable: %v", err)
	}
}

func TestReceiveClientRefusesUnsecuredPeer(t *testing.T) {
	db := testutil.TestDB(t)
	m, err := fleet.New(db, nil, config.ServerConfig{}, config.FleetConfig{NodeID: "sender"})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("an unsecured peer was contacted")
	}))
	defer srv.Close()
	peer := &models.Peer{NodeID: "b", Name: "Bee", Address: srv.URL, PeerSecret: "remote"}
	if err := db.UpsertPeer(peer); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	_, provisionErr := m.ProvisionReceiveRepo(ctx, peer.ID, nil)
	_, statusErr := m.ReceiveStatus(ctx, peer.ID)
	for _, err := range []error{provisionErr, statusErr} {
		if !errors.Is(err, fleet.ErrPeerNotSecured) || !strings.Contains(err.Error(), "upgrade peer and secure pairing") {
			t.Errorf("error = %v", err)
		}
	}
}
