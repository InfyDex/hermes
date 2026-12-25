package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/gorilla/mux"

	"github.com/hermes-scheduler/hermes/internal/auth"
	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/models"
	"github.com/hermes-scheduler/hermes/internal/testutil"
)

func getJSON(t *testing.T, root *mux.Router, path string, out any) {
	t.Helper()
	rr := httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodGet, path, nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("GET %s status=%d body=%s", path, rr.Code, rr.Body.String())
	}
	if err := json.Unmarshal(rr.Body.Bytes(), out); err != nil {
		t.Fatalf("GET %s decode: %v", path, err)
	}
}

func TestBackupRunProgress(t *testing.T) {
	root, db, svc, _ := newBackupPlansTestStack(t, writeBackupFakeRestic(t, "exit 0"))
	planID := planIDOf(t, createBackupPlan(t, root, db, mustSealer(t)))

	var running []map[string]any
	getJSON(t, root, "/backups/running", &running)
	if running == nil || len(running) != 0 {
		t.Fatalf("idle running=%v, want []", running)
	}

	newRun := func(status models.BackupRunStatus) int64 {
		run := &models.BackupRun{PlanID: planID, StartedAt: time.Now().UTC(), Status: status}
		if err := db.CreateBackupRun(run); err != nil {
			t.Fatal(err)
		}
		// A leftover snapshot must not show up on a finished run.
		if err := db.SetBackupRunProgress(run.ID, `{"phase":"retention","percent":100}`); err != nil {
			t.Fatal(err)
		}
		return run.ID
	}
	finished := newRun(models.BackupRunStatusOK)
	saved := newRun(models.BackupRunStatusRunning)
	live := newRun(models.BackupRunStatusRunning)
	eta := int64(90)
	svc.Progress().Start(live, planID, backup.PhaseBackup)
	svc.Progress().Update(live, backup.ResticStatus{
		PercentDone: 0.25, BytesDone: 25, TotalBytes: 100,
		FilesDone: 1, TotalFiles: 4, SecondsRemaining: &eta,
	})

	check := func(where string, id int64, progress any) {
		t.Helper()
		p, _ := progress.(map[string]any)
		switch id {
		case finished:
			if progress != nil {
				t.Errorf("%s: finished run has progress %v", where, progress)
			}
		case saved:
			if p["phase"] != "retention" || p["percent"] != 100.0 {
				t.Errorf("%s: saved progress=%v", where, progress)
			}
		case live:
			want := map[string]any{"phase": "backup", "percent": 25.0, "bytes_done": 25.0,
				"bytes_total": 100.0, "files_done": 1.0, "files_total": 4.0, "eta_seconds": 90.0}
			for k, v := range want {
				if p[k] != v {
					t.Errorf("%s: %s=%v, want %v", where, k, p[k], v)
				}
			}
			for _, k := range []string{"step", "speed_bytes_per_sec", "started_at"} {
				if _, ok := p[k]; !ok {
					t.Errorf("%s: missing %s", where, k)
				}
			}
		}
	}

	for _, id := range []int64{finished, saved, live} {
		var run map[string]any
		getJSON(t, root, "/backups/runs/"+strconv.FormatInt(id, 10), &run)
		check("run", id, run["progress"])
	}

	var list []map[string]any
	getJSON(t, root, "/backups/plans/"+strconv.FormatInt(planID, 10)+"/runs", &list)
	if len(list) != 3 {
		t.Fatalf("runs=%v", list)
	}
	for _, run := range list {
		check("list", int64(run["id"].(float64)), run["progress"])
	}

	getJSON(t, root, "/backups/running", &running)
	if len(running) != 2 {
		t.Fatalf("running=%v", running)
	}
	for i, id := range []int64{saved, live} {
		entry := running[i]
		if entry["run_id"] != float64(id) || entry["plan_id"] != float64(planID) ||
			entry["plan_name"] == "" || entry["started_at"] == nil {
			t.Errorf("running[%d]=%v", i, entry)
		}
		check("running", id, entry["progress"])
	}

	// A broken snapshot drops the progress, not the request.
	if err := db.SetBackupRunProgress(saved, "{"); err != nil {
		t.Fatal(err)
	}
	var broken map[string]any
	getJSON(t, root, "/backups/runs/"+strconv.FormatInt(saved, 10), &broken)
	if broken["progress"] != nil {
		t.Errorf("broken snapshot progress=%v", broken["progress"])
	}
}

func TestBackupRunningErrorsAndAuth(t *testing.T) {
	root, db, _, _ := newBackupPlansTestStack(t, writeBackupFakeRestic(t, "exit 0"))

	rr := httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodGet, "/backups/runs/999", nil))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("unknown run status=%d", rr.Code)
	}

	rr = httptest.NewRecorder()
	auth.BasicAuthMiddleware(testutil.TestAuthConfig())(root).
		ServeHTTP(rr, backupRequest(t, http.MethodGet, "/backups/running", nil))
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("no credentials status=%d", rr.Code)
	}

	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	rr = httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodGet, "/backups/running", nil))
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("closed db status=%d", rr.Code)
	}
}
