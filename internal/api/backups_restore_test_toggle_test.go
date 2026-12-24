package api_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/models"
)

func TestBackupPlanRestoreTestToggleAndResult(t *testing.T) {
	root, db, _, _ := newBackupPlansTestStack(t, writeBackupFakeRestic(t, "exit 0"))
	sealer, err := backup.NewSealer(backupAPIKey)
	if err != nil {
		t.Fatal(err)
	}
	created := createBackupPlan(t, root, db, sealer)
	if created["restore_test"] != false {
		t.Errorf("restore_test default = %v", created["restore_test"])
	}
	id := planIDOf(t, created)
	do := func(method, path string, body interface{}) *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		root.ServeHTTP(rr, backupRequest(t, method, path, body))
		return rr
	}

	plan, err := db.GetBackupPlan(id)
	if err != nil {
		t.Fatal(err)
	}
	in := backupPlanInput(plan.DestinationID)
	in.RestoreTest = true
	rr := do(http.MethodPut, fmt.Sprintf("/backups/plans/%d", id), in)
	if rr.Code != http.StatusOK || decodeBackupMap(t, rr)["restore_test"] != true {
		t.Fatalf("toggle: %d %s", rr.Code, rr.Body.String())
	}

	path := fmt.Sprintf("/backups/plans/%d/restore-test", id)
	if rr := do(http.MethodGet, path, nil); rr.Code != http.StatusNotFound {
		t.Errorf("never tested: %d", rr.Code)
	}
	res := &models.BackupRestoreTest{PlanID: id, TestedAt: time.Now().UTC(), Status: models.RestoreTestOK, Files: 2}
	if err := db.CreateBackupRestoreTest(res); err != nil {
		t.Fatal(err)
	}
	rr = do(http.MethodGet, path, nil)
	if rr.Code != http.StatusOK || decodeBackupMap(t, rr)["status"] != models.RestoreTestOK {
		t.Errorf("latest: %d %s", rr.Code, rr.Body.String())
	}
	for url, want := range map[string]int{
		"/backups/plans/999/restore-test": http.StatusNotFound,
		"/backups/plans/x/restore-test":   http.StatusBadRequest,
	} {
		if rr := do(http.MethodGet, url, nil); rr.Code != want {
			t.Errorf("%s: %d, want %d", url, rr.Code, want)
		}
	}
}
