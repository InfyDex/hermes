package api_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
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

func TestBackupDestinationPrune(t *testing.T) {
	router, _, svc := newBackupTestService(t, "")
	svc.Fleet = &apiFleet{}
	// send returns the response status and body of one request.
	send := func(method, path string, in backup.DestinationInput) (int, map[string]interface{}) {
		t.Helper()
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, backupRequest(t, method, path, in))
		return rr.Code, decodeBackupMap(t, rr)
	}
	// check saves in and compares prune in the response and a GET.
	check := func(method, path string, in backup.DestinationInput, want bool) string {
		t.Helper()
		code, got := send(method, path, in)
		if code != http.StatusOK && code != http.StatusCreated {
			t.Fatalf("%s %s: %d %v", method, path, code, got)
		}
		id, _ := got["id"].(float64)
		one := "/backups/destinations/" + strconv.FormatInt(int64(id), 10)
		_, stored := send(http.MethodGet, one, backup.DestinationInput{})
		if got["prune"] != want || stored["prune"] != want {
			t.Errorf("%s %s: prune = %v, stored %v, want %v", method, in.Name, got["prune"], stored["prune"], want)
		}
		return one
	}
	yes, no := true, false

	local := backupLocalInput("default", t.TempDir())
	one := check(http.MethodPost, "/backups/destinations", local, true)
	local.Prune = &no
	check(http.MethodPut, one, local, false)
	local.Prune = nil
	check(http.MethodPut, one, local, false)
	local.Prune = &yes
	check(http.MethodPut, one, local, true)

	appendOnly := backupLocalInput("append-only", t.TempDir())
	appendOnly.Prune = &no
	check(http.MethodPost, "/backups/destinations", appendOnly, false)

	fleet := backup.DestinationInput{Name: "fleet", Type: "fleet", PeerID: 3, Password: backupAPIPassword, Prune: &yes}
	if code, got := send(http.MethodPost, "/backups/destinations", fleet); code != http.StatusBadRequest {
		t.Fatalf("fleet create with prune: %d %v", code, got)
	}
	fleet.Prune = nil
	two := check(http.MethodPost, "/backups/destinations", fleet, false)
	fleet.Prune = &yes
	if code, got := send(http.MethodPut, two, fleet); code != http.StatusBadRequest {
		t.Fatalf("fleet update with prune: %d %v", code, got)
	}
	// Changing the type away from fleet restores the default, and back
	// forces false again.
	local.Name, local.Prune = "was-fleet", nil
	check(http.MethodPut, two, local, true)
	fleet.Prune = nil
	check(http.MethodPut, two, fleet, false)
}
