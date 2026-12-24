package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hermes-scheduler/hermes/internal/api"
	"github.com/hermes-scheduler/hermes/internal/auth"
	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/models"
)

func (f *receiveFixture) status(secret string) (*httptest.ResponseRecorder, backup.ReceiveStatus) {
	f.t.Helper()
	handler := auth.PeerHeartbeatMiddleware(f.mgr.AuthenticatePeerSecret)(api.FleetReceiveStatus(f.mgr, f.prov))
	req := httptest.NewRequest(http.MethodGet, "/api/fleet/backup/status", nil)
	if secret != "" {
		req.Header.Set("Authorization", "Bearer "+secret)
	}
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	var s backup.ReceiveStatus
	if rr.Code == http.StatusOK {
		if err := json.Unmarshal(rr.Body.Bytes(), &s); err != nil {
			f.t.Fatal(err)
		}
	}
	return rr, s
}

// statusFixture has a repository of alpha holding 30 bytes, 10 of them
// in a snapshot, and a failed check.
func statusFixture(t *testing.T) *receiveFixture {
	t.Helper()
	f := newReceiveFixture(t)
	root := t.TempDir()
	f.prov.RepoDir = (backup.NewReceiveServer(f.db, nil, backup.ReceiveConfig{DataDir: root})).RepoDir
	f.grant("alpha-secret", `{}`)
	repo := f.repos()[0]
	snapshots := filepath.Join(f.prov.RepoDir(&repo), "snapshots")
	if err := os.MkdirAll(snapshots, 0o700); err != nil {
		t.Fatal(err)
	}
	snapshot := filepath.Join(snapshots, strings.Repeat("a", 64))
	unfinished := snapshot + ".rest-server-temp1"
	written := time.Date(2026, 3, 1, 4, 0, 0, 0, time.UTC)
	for path, size := range map[string]int{snapshot: 10, unfinished: 20} {
		if err := os.WriteFile(path, make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chtimes(snapshot, written, written); err != nil {
		t.Fatal(err)
	}
	repo.QuotaBytes = 1000
	if err := f.db.UpdateReceiveRepo(&repo); err != nil {
		t.Fatal(err)
	}
	if err := f.db.SaveReceiveCheck(models.ReceiveCheck{RepoID: repo.ID, PeerID: repo.PeerID,
		Status: models.ReceiveCheckFailed, Message: "open /srv/private: denied",
		CheckedAt: written.Add(time.Hour), LastOKAt: written, IntegrityOnly: true}); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestReceiveStatusOK(t *testing.T) {
	f := statusFixture(t)
	rr, s := f.status("alpha-secret")
	written := time.Date(2026, 3, 1, 4, 0, 0, 0, time.UTC)
	if rr.Code != http.StatusOK || !s.Provisioned || s.QuotaBytes != 1000 || s.UsedBytes != 30 ||
		!s.LastSnapshotAt.Equal(written) || s.Check == nil || s.Check.Status != models.ReceiveCheckFailed ||
		!s.Check.LastOKAt.Equal(written) || !s.Check.CheckedAt.Equal(written.Add(time.Hour)) || !s.Check.PrunedAt.IsZero() || !s.Check.IntegrityOnly {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), "private") {
		t.Fatalf("check message exposed: %s", rr.Body.String())
	}
}

func TestReceiveStatusOtherPeer(t *testing.T) {
	f := statusFixture(t)
	rr, s := f.status("beta-secret")
	if rr.Code != http.StatusOK || s != (backup.ReceiveStatus{}) {
		t.Fatalf("beta without repository: status=%d body=%s", rr.Code, rr.Body.String())
	}
	f.grant("beta-secret", `{}`)
	if _, s = f.status("beta-secret"); !s.Provisioned || s.UsedBytes != 0 || s.QuotaBytes != 0 ||
		!s.LastSnapshotAt.IsZero() || s.Check != nil {
		t.Fatalf("beta sees %+v", s)
	}
	for _, secret := range []string{"", "nope"} {
		if rr, _ := f.status(secret); rr.Code != http.StatusUnauthorized {
			t.Errorf("secret %q: status=%d", secret, rr.Code)
		}
	}
	if err := f.db.UpsertPeer(&models.Peer{NodeID: "alpha", Name: "alpha",
		Address: "http://alpha.test:4376", PeerSecret: "attacker-secret"}); err != nil {
		t.Fatal(err)
	}
	if rr, _ := f.status("attacker-secret"); rr.Code != http.StatusConflict {
		t.Fatalf("changed secret: status=%d", rr.Code)
	}
}

func TestReceiveStatusOffOrBroken(t *testing.T) {
	f := statusFixture(t)
	if err := f.db.SetReceiveEnabled(false); err != nil {
		t.Fatal(err)
	}
	if rr, _ := f.status("alpha-secret"); rr.Code != http.StatusForbidden {
		t.Errorf("receiving off: status=%d", rr.Code)
	}
	if err := f.db.SetReceiveEnabled(true); err != nil {
		t.Fatal(err)
	}
	f.prov.RepoDir = nil
	if rr, _ := f.status("alpha-secret"); rr.Code != http.StatusServiceUnavailable {
		t.Errorf("no directory: status=%d", rr.Code)
	}
	// A path that cannot be read is an error, not an empty repository.
	f.prov.RepoDir = func(*models.ReceiveRepo) string { return "/\x00/a/b" }
	if rr, _ := f.status("alpha-secret"); rr.Code != http.StatusInternalServerError {
		t.Errorf("unreadable: status=%d", rr.Code)
	}
}

type apiStatusFleet struct {
	apiFleet
	statusErr error
}

func (f *apiStatusFleet) ReceiveStatus(context.Context, int64) (*backup.ReceiveStatus, error) {
	if f.statusErr != nil {
		return nil, f.statusErr
	}
	return &backup.ReceiveStatus{Provisioned: true, UsedBytes: 5}, nil
}

func TestBackupDestinationReceiveStatus(t *testing.T) {
	router, _, svc := newBackupTestService(t, "")
	peer := &apiStatusFleet{}
	svc.Fleet = peer
	d, err := svc.Create(backup.DestinationInput{Name: "offsite", Type: "fleet", PeerID: 3, Password: backupAPIPassword})
	if err != nil {
		t.Fatal(err)
	}
	local, err := svc.Create(backup.DestinationInput{Name: "disk", Type: "local", Location: "/srv/r", Password: backupAPIPassword})
	if err != nil {
		t.Fatal(err)
	}
	get := func(id string, want int) string {
		t.Helper()
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, backupRequest(t, http.MethodGet, "/backups/destinations/"+id+"/receive-status", nil))
		if rr.Code != want {
			t.Fatalf("id %s: status=%d want %d body=%s", id, rr.Code, want, rr.Body.String())
		}
		return rr.Body.String()
	}
	fleetID := jsonID(d.ID)
	if body := get(fleetID, http.StatusOK); !strings.Contains(body, `"used_bytes":5`) {
		t.Fatalf("body = %s", body)
	}
	get(jsonID(local.ID), http.StatusBadRequest)
	get("999", http.StatusNotFound)
	get("x", http.StatusBadRequest)
	peer.statusErr = errors.New("peer \"b\" is unreachable")
	if body := get(fleetID, http.StatusBadGateway); !strings.Contains(body, "unreachable") {
		t.Fatalf("body = %s", body)
	}
}

func jsonID(id int64) string {
	b, _ := json.Marshal(id)
	return string(b)
}
