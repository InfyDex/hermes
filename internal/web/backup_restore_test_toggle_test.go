package web_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hermes-scheduler/hermes/internal/models"
)

func TestBackupPlanWebRestoreTest(t *testing.T) {
	root, store, db, _ := newBackupPlansWeb(t, writeBackupWebRestic(t, "exit 0"))
	destID := seedBackupWebDestination(t, db, newBackupWebSealer(t), writeBackupWebRestic(t, "exit 0"), "primary", t.TempDir())
	plan := seedBackupPlan(t, db, destID, "nightly", true)
	csrf, getReq := backupWebCSRF(t, root, store, "/backup-plans")

	page := func(path string) string {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		for _, c := range getReq.Cookies() {
			req.AddCookie(c)
		}
		rr := httptest.NewRecorder()
		root.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("%s: %d", path, rr.Code)
		}
		return rr.Body.String()
	}
	runsPath := fmt.Sprintf("/backup-plans/%d/runs", plan.ID)
	if strings.Contains(page(runsPath), "Restore test") {
		t.Error("restore test shown for a plan that never had one")
	}

	fields := backupPlanFormFields(destID)
	fields["restore_test"] = "on"
	rr := backupWebPost(t, root, getReq, fmt.Sprintf("/backup-plans/%d", plan.ID), backupWebForm(csrf, fields))
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("update: %d %s", rr.Code, rr.Body.String())
	}
	saved, err := db.GetBackupPlan(plan.ID)
	if err != nil || !saved.RestoreTest {
		t.Fatalf("saved = %+v, %v", saved, err)
	}
	if body := page(fmt.Sprintf("/backup-plans/%d/edit", plan.ID)); !strings.Contains(body, `name="restore_test" checked`) {
		t.Error("edit form does not show the toggle as checked")
	}
	if !strings.Contains(page(runsPath), "no result yet") {
		t.Error("missing empty restore test state")
	}

	for status, want := range map[string]string{
		models.RestoreTestOK:      "badge-success",
		models.RestoreTestSkipped: "badge-disabled",
		models.RestoreTestFailed:  "badge-failed",
	} {
		res := &models.BackupRestoreTest{PlanID: plan.ID, TestedAt: time.Now().UTC(), Status: status, Error: "why-" + status}
		if err := db.CreateBackupRestoreTest(res); err != nil {
			t.Fatal(err)
		}
		if body := page(runsPath); !strings.Contains(body, want) || !strings.Contains(body, "why-"+status) {
			t.Errorf("%s not shown", status)
		}
	}
}
