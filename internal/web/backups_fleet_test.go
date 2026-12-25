package web_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gorilla/mux"

	"github.com/hermes-scheduler/hermes/internal/auth"
	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/config"
	"github.com/hermes-scheduler/hermes/internal/fleet"
	"github.com/hermes-scheduler/hermes/internal/models"
	"github.com/hermes-scheduler/hermes/internal/testutil"
	"github.com/hermes-scheduler/hermes/internal/web"
)

func TestBackupWebFleetDestination(t *testing.T) {
	db := testutil.TestDB(t)
	store := testutil.TestSessionStore(t)
	sealer := newBackupWebSealer(t)
	manager, err := fleet.New(db, nil, testutil.TestServerConfig(), config.FleetConfig{NodeID: "sender"})
	if err != nil {
		t.Fatal(err)
	}
	// A peer that answers like one with receiving turned off.
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer remote.Close()
	peer := &models.Peer{NodeID: "b", Name: "vault-node", Address: remote.URL, PeerSecret: "remote-secret"}
	if err := db.UpsertPeer(peer); err != nil {
		t.Fatal(err)
	}
	if err := db.SetPeerPairKey(peer.ID, "pair-key"); err != nil {
		t.Fatal(err)
	}
	svc := backup.NewService(db, sealer, backup.Restic{})
	svc.Fleet = manager
	w := web.New(db, nil, nil, manager, store, auth.NewLoginRateLimiter(), testutil.TestAuthConfig(),
		testutil.TestServerConfig(), false, t.TempDir(), svc)
	root := mux.NewRouter()
	router := root.NewRoute().Subrouter()
	router.Use(auth.SessionMiddleware(store))
	w.RegisterRoutes(router)

	csrf, get := backupWebCSRF(t, root, store, "/backups")
	page := httptest.NewRecorder()
	root.ServeHTTP(page, get)
	for _, want := range []string{"vault-node", `value="fleet"`, `name="share_password" value="1">`} {
		if !strings.Contains(page.Body.String(), want) {
			t.Fatalf("page lacks %q", want)
		}
	}
	if strings.Contains(page.Body.String(), "remote-secret") {
		t.Fatal("peer secret on the page")
	}

	rr := backupWebPost(t, root, get, "/backups", backupWebForm(csrf, map[string]string{
		"name": "offsite", "type": "fleet", "peer_id": "1", "password": backupWebPassword,
	}))
	location, err := url.QueryUnescape(rr.Header().Get("Location"))
	if err != nil || rr.Code != http.StatusSeeOther || !strings.Contains(location, "turned off") {
		t.Fatalf("status %d, location %q", rr.Code, location)
	}
	assertNoBackupWebSecrets(t, location)
}
