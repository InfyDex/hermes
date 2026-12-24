package api_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/hermes-scheduler/hermes/internal/backup"
)

type apiFleet struct{ err error }

func (f *apiFleet) ProvisionReceiveRepo(context.Context, int64, *string) (*backup.ReceiveGrant, error) {
	if f.err != nil {
		return nil, f.err
	}
	return &backup.ReceiveGrant{URL: "https://peer.example/u/main", Username: "u", Password: backupAPISecretKey}, nil
}

func TestBackupDestinationFleet(t *testing.T) {
	router, _, svc := newBackupTestService(t, "")
	peer := &apiFleet{err: errors.New("receiving backups is turned off there")}
	svc.Fleet = peer
	in := backup.DestinationInput{
		Name: "offsite", Type: "fleet", PeerID: 3, SharePassword: true, Password: backupAPIPassword,
	}
	post := func() *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, backupRequest(t, http.MethodPost, "/backups/destinations", in))
		assertNoBackupSecrets(t, rr.Body.String())
		return rr
	}
	if rr := post(); rr.Code != http.StatusBadGateway {
		t.Fatalf("peer refusal: %d %s", rr.Code, rr.Body.String())
	}
	peer.err = nil
	rr := post()
	if rr.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rr.Code, rr.Body.String())
	}
	got := decodeBackupMap(t, rr)
	if got["type"] != "fleet" || got["peer_id"] != float64(3) || got["share_password"] != true ||
		got["location"] != "rest:https://peer.example/u/main/" {
		t.Fatalf("response = %v", got)
	}
}
