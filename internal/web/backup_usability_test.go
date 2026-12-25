package web_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/mux"

	"github.com/hermes-scheduler/hermes/internal/auth"
	"github.com/hermes-scheduler/hermes/internal/models"
)

func backupWebPage(t *testing.T, root *mux.Router, store *auth.SessionStore, path string) string {
	t.Helper()
	rr := httptest.NewRecorder()
	root.ServeHTTP(rr, authenticatedRequest(t, store, http.MethodGet, path, ""))
	if rr.Code != http.StatusOK {
		t.Fatalf("GET %s status=%d", path, rr.Code)
	}
	return rr.Body.String()
}

func TestBackupWebDestinationPrune(t *testing.T) {
	root, store, db := newBackupWeb(t, newBackupWebSealer(t), "")
	csrf, get := backupWebCSRF(t, root, store, "/backups")
	if body := backupWebPage(t, root, store, "/backups"); !strings.Contains(body, `name="prune" value="1" data-prune checked>`) {
		t.Fatal("add form lacks a checked prune box")
	}

	save := func(path string, extra map[string]string) bool {
		t.Helper()
		fields := map[string]string{"name": "local", "type": "local", "location": "/srv/repo", "password": backupWebPassword}
		for k, v := range extra {
			fields[k] = v
		}
		rr := backupWebPost(t, root, get, path, backupWebForm(csrf, fields))
		if loc := rr.Header().Get("Location"); rr.Code != http.StatusSeeOther || !strings.Contains(loc, "notice=") {
			t.Fatalf("POST %s status=%d location=%q", path, rr.Code, loc)
		}
		list, err := db.ListBackupDestinations()
		if err != nil || len(list) != 1 {
			t.Fatalf("destinations: %v %v", list, err)
		}
		return list[0].Prune
	}

	if save("/backups", map[string]string{"prune_field": "1"}) {
		t.Fatal("unchecked box on create left prune on")
	}
	list, err := db.ListBackupDestinations()
	if err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("/backups/%d", list[0].ID)
	if body := backupWebPage(t, root, store, path+"/edit"); !strings.Contains(body, `name="prune" value="1" data-prune>`) {
		t.Fatal("edit form does not show prune off")
	}
	if save(path, nil) {
		t.Fatal("a form without the box changed prune")
	}
	if !save(path, map[string]string{"prune_field": "1", "prune": "1"}) {
		t.Fatal("checked box did not turn prune on")
	}
	if body := backupWebPage(t, root, store, path+"/edit"); !strings.Contains(body, `name="prune" value="1" data-prune checked>`) {
		t.Fatal("edit form does not show prune on")
	}

	// A fleet row, even an old one still flagged prunable, is disabled.
	fleetDest := &models.BackupDestination{Name: "peer", Type: "fleet", Location: "rest:http://peer/x/", PeerID: 1}
	if err := db.CreateBackupDestination(fleetDest); err != nil {
		t.Fatal(err)
	}
	body := backupWebPage(t, root, store, fmt.Sprintf("/backups/%d/edit", fleetDest.ID))
	if !strings.Contains(body, `name="prune" value="1" data-prune disabled data-checked="1">`) {
		t.Fatal("fleet edit form does not disable prune")
	}
}

func TestBackupPlanWebRestoreTestNow(t *testing.T) {
	release := filepath.Join(t.TempDir(), "release")
	// restic blocks until released, then reports an empty snapshot.
	bin := writeBackupWebRestic(t, "while [ ! -f "+release+" ]; do sleep 0.02; done")
	root, store, db, _ := newBackupPlansWeb(t, bin)
	destID := seedBackupWebDestination(t, db, newBackupWebSealer(t), bin, "primary", t.TempDir())
	plan := seedBackupPlan(t, db, destID, "nightly", true)
	seedBackupRun(t, db, plan.ID)
	runs := fmt.Sprintf("/backup-plans/%d/runs", plan.ID)
	action := fmt.Sprintf("/backup-plans/%d/restore-test", plan.ID)

	csrf, get := backupWebCSRF(t, root, store, runs)
	if rr := backupWebPost(t, root, get, action, backupWebForm("wrong", nil)); rr.Code != http.StatusForbidden {
		t.Fatalf("bad csrf status=%d", rr.Code)
	}
	if rr := backupWebPost(t, root, get, "/backup-plans/999/restore-test", backupWebForm(csrf, nil)); rr.Code != http.StatusNotFound {
		t.Fatalf("unknown plan status=%d", rr.Code)
	}
	post := func() string {
		t.Helper()
		rr := backupWebPost(t, root, get, action, backupWebForm(csrf, nil))
		if rr.Code != http.StatusSeeOther {
			t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
		}
		return rr.Header().Get("Location")
	}
	if loc := post(); !strings.Contains(loc, "notice=Restore+test+started") {
		t.Fatalf("location=%q", loc)
	}
	body := backupWebPage(t, root, store, runs)
	for _, want := range []string{`badge-running">running`, "location.reload", "disabled>Run restore test now"} {
		if !strings.Contains(body, want) {
			t.Fatalf("running page lacks %q", want)
		}
	}
	if loc := post(); !strings.Contains(loc, "already+in+progress") {
		t.Fatalf("second start location=%q", loc)
	}

	if err := os.WriteFile(release, nil, 0600); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		body = backupWebPage(t, root, store, runs)
		if !strings.Contains(body, "location.reload") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("restore test did not finish")
		}
		time.Sleep(25 * time.Millisecond)
	}
	for _, want := range []string{"Restore test (off)", "skipped", ">Run restore test now"} {
		if !strings.Contains(body, want) {
			t.Fatalf("result page lacks %q", want)
		}
	}
}
