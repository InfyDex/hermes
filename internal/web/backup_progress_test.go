package web_test

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/mux"

	"github.com/hermes-scheduler/hermes/internal/auth"
	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/models"
)

type livePlan struct {
	PlanID int64 `json:"plan_id"`
	State  string
	Run    *struct {
		RunID      int64 `json:"run_id"`
		Label      string
		Copying    bool
		Percent    *float64
		ETA, Speed string
		Files      []string
	}
}

func getLive(t *testing.T, router *mux.Router, store *auth.SessionStore) []livePlan {
	t.Helper()
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, authenticatedRequest(t, store, http.MethodGet, "/backup-plans/progress", ""))
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	var out []livePlan
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatalf("progress = %s: %v", rr.Body.String(), err)
	}
	return out
}

func getPage(t *testing.T, router *mux.Router, store *auth.SessionStore, path string) string {
	t.Helper()
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, authenticatedRequest(t, store, http.MethodGet, path, ""))
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	return rr.Body.String()
}

// A run is followed from its start to its end.
func TestBackupProgressFollowsRun(t *testing.T) {
	router, store, db, _, svc := newBackupPlansWebService(t, "restic")
	dest := &models.BackupDestination{
		Name:           "primary",
		Type:           backup.DestinationTypeLocal,
		Location:       filepath.Join(t.TempDir(), "repo"),
		SealedPassword: "sealed",
	}
	if err := db.CreateBackupDestination(dest); err != nil {
		t.Fatal(err)
	}
	plan := seedBackupPlan(t, db, dest.ID, "nightly", true)
	planPath := "/backup-plans/" + strconv.FormatInt(plan.ID, 10) + "/runs"
	pages := []string{"/backup-plans", planPath}

	idle := getLive(t, router, store)
	if len(idle) != 1 || idle[0].PlanID != plan.ID || idle[0].Run != nil {
		t.Fatalf("idle = %+v", idle)
	}
	for _, path := range pages {
		body := getPage(t, router, store, path)
		if !strings.Contains(body, `data-state="`+idle[0].State+`"`) || !strings.Contains(body, "/backup-plans/progress") {
			t.Fatalf("%s lacks the idle state or the poller", path)
		}
	}

	run := &models.BackupRun{PlanID: plan.ID, StartedAt: time.Now(), Status: models.BackupRunStatusRunning}
	if err := db.CreateBackupRun(run); err != nil {
		t.Fatal(err)
	}
	// Recorded as running but not tracked: no figures.
	got := getLive(t, router, store)[0]
	if got.State == idle[0].State || got.Run == nil || got.Run.Label != "running" || got.Run.Percent != nil {
		t.Fatalf("untracked = %+v", got)
	}

	tracker := svc.Progress()
	tracker.Start(run.ID, plan.ID, backup.PhasePreSteps)
	tracker.SetPhase(run.ID, backup.PhasePreSteps, "dumping postgres")
	got = getLive(t, router, store)[0]
	if got.Run == nil || got.Run.Label != "dumping postgres" || got.Run.Copying || got.Run.Percent != nil {
		t.Fatalf("pre-step = %+v", got.Run)
	}

	tracker.SetPhase(run.ID, backup.PhaseBackup, "backing up files")
	eta := int64(2*86400 + 3*3600)
	tracker.Update(run.ID, backup.ResticStatus{
		PercentDone: 0.25, TotalBytes: 400, BytesDone: 100, SecondsRemaining: &eta,
		CurrentFiles: []string{"/a/<script>alert(1)</script>", "/b", "/c", "/d"},
	})
	got = getLive(t, router, store)[0]
	if got.Run == nil || !got.Run.Copying || got.Run.Percent == nil || *got.Run.Percent != 25 ||
		got.Run.ETA != "2d 3h" || len(got.Run.Files) != 3 {
		t.Fatalf("backup = %+v", got.Run)
	}
	for _, path := range pages {
		body := getPage(t, router, store, path)
		if !strings.Contains(body, `data-state="`+got.State+`"`) || !strings.Contains(body, "<div data-progress></div>") {
			t.Fatalf("%s lacks the running state or the progress box", path)
		}
		if strings.Contains(body, "alert(1)") {
			t.Fatalf("%s renders a file path", path)
		}
	}

	// A newer skipped run must not hide the one still running.
	skipped := &models.BackupRun{PlanID: plan.ID, StartedAt: time.Now(), Status: models.BackupRunStatusSkipped}
	if err := db.CreateBackupRun(skipped); err != nil {
		t.Fatal(err)
	}
	if p := getLive(t, router, store)[0]; p.Run == nil || p.Run.RunID != run.ID {
		t.Fatalf("after a skipped run = %+v", p)
	}

	run.Status = models.BackupRunStatusOK
	run.FinishedAt = sql.NullTime{Time: time.Now(), Valid: true}
	if err := db.UpdateBackupRun(run); err != nil {
		t.Fatal(err)
	}
	tracker.Finish(run.ID)
	done := getLive(t, router, store)[0]
	if done.Run != nil || done.State == got.State {
		t.Fatalf("finished = %+v", done)
	}
	if strings.Contains(getPage(t, router, store, planPath), "<div data-progress></div>") {
		t.Fatal("history keeps a progress box after the run")
	}
}

func TestBackupProgressRequiresSession(t *testing.T) {
	router, _, _, _ := newBackupPlansWeb(t, "restic")
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/backup-plans/progress", nil))
	if rr.Code == http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
}
