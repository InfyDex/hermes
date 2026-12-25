package web_test

import (
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/mux"

	"github.com/hermes-scheduler/hermes/internal/auth"
	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/database"
	"github.com/hermes-scheduler/hermes/internal/models"
	"github.com/hermes-scheduler/hermes/internal/scheduler"
	"github.com/hermes-scheduler/hermes/internal/testutil"
	"github.com/hermes-scheduler/hermes/internal/web"
)

// newBackupPlansWeb builds the web stack with a scheduler and a backup
// service that can run plans (fake restic binary, staging and log dirs
// under the temp dir), like main.go wires it.
func newBackupPlansWeb(t *testing.T, bin string) (*mux.Router, *auth.SessionStore, *database.DB, *scheduler.Scheduler) {
	t.Helper()
	root, store, db, sched, _ := newBackupPlansWebService(t, bin)
	return root, store, db, sched
}

// newBackupPlansWebService also returns the backup service.
func newBackupPlansWebService(t *testing.T, bin string) (*mux.Router, *auth.SessionStore, *database.DB, *scheduler.Scheduler, *backup.Service) {
	t.Helper()
	db, exec, sched, _ := testutil.TestStack(t)
	sealer := newBackupWebSealer(t)
	base := t.TempDir()
	staging := filepath.Join(base, "staging")
	svc := backup.NewServiceWithRuns(db, sealer, backup.Restic{Bin: bin},
		staging, filepath.Join(base, "logs"),
		backup.PreStepExecutor{StagingBase: staging})
	sched.SetBackupRunner(svc)
	if err := sched.Start(); err != nil {
		t.Fatalf("scheduler Start: %v", err)
	}
	t.Cleanup(func() { sched.Stop() })
	store := testutil.TestSessionStore(t)
	w := web.New(db, sched, exec, nil, store, auth.NewLoginRateLimiter(), testutil.TestAuthConfig(), testutil.TestServerConfig(), false, t.TempDir(), svc)
	root := mux.NewRouter()
	webRouter := root.NewRoute().Subrouter()
	webRouter.Use(auth.SessionMiddleware(store))
	w.RegisterRoutes(webRouter)
	return root, store, db, sched, svc
}

func seedBackupPlan(t *testing.T, db *database.DB, destID int64, name string, enabled bool) *models.BackupPlan {
	t.Helper()
	p := &models.BackupPlan{
		Name:          name,
		DestinationID: destID,
		Sources:       []string{"/srv/data", "/var/www"},
		CronExpr:      "0 30 4 * * *",
		Enabled:       enabled,
	}
	if err := db.CreateBackupPlan(p); err != nil {
		t.Fatalf("seed plan: %v", err)
	}
	return p
}

// seedBackupRun creates a finished run row for a plan.
func seedBackupRun(t *testing.T, db *database.DB, planID int64) *models.BackupRun {
	t.Helper()
	started := time.Now().Add(-time.Hour)
	run := &models.BackupRun{
		PlanID:    planID,
		StartedAt: started,
		Status:    models.BackupRunStatusRunning,
	}
	if err := db.CreateBackupRun(run); err != nil {
		t.Fatalf("seed run: %v", err)
	}
	finished := started.Add(90 * time.Second)
	run.FinishedAt = sql.NullTime{Time: finished, Valid: true}
	run.Status = models.BackupRunStatusOK
	run.SnapshotID = "abcdef1234567890"
	run.FilesNew = 3
	run.FilesChanged = 1
	run.BytesAdded = 2048
	run.BytesTotal = 40960
	run.DurationS = 90
	if err := db.UpdateBackupRun(run); err != nil {
		t.Fatalf("update seeded run: %v", err)
	}
	return run
}

func backupPlanFormFields(destID int64) map[string]string {
	return map[string]string{
		"name":              "nightly",
		"destination_id":    strconv.FormatInt(destID, 10),
		"sources":           "/srv/data\n/var/www",
		"cron_expr":         "0 30 4 * * *",
		"enabled":           "on",
		"bandwidth_up_kbps": "1024",
		"keep_last":         "7",
	}
}

func backupPlanFormWithPresets(csrf string, destID int64, presets []string) url.Values {
	form := backupWebForm(csrf, backupPlanFormFields(destID))
	if len(presets) > 0 {
		form["exclude_presets"] = presets
	}
	return form
}

func TestBackupPlansWebList(t *testing.T) {
	root, store, db, sched := newBackupPlansWeb(t, writeBackupWebRestic(t, "exit 0"))
	destID := seedBackupWebDestination(t, db, newBackupWebSealer(t), writeBackupWebRestic(t, "exit 0"), "primary", filepath.Join(t.TempDir(), "repo"))
	plan := seedBackupPlan(t, db, destID, "nightly", true)
	if err := sched.AddBackupPlan(plan); err != nil {
		t.Fatalf("AddBackupPlan: %v", err)
	}
	seedBackupRun(t, db, plan.ID)

	rr := httptest.NewRecorder()
	root.ServeHTTP(rr, authenticatedRequest(t, store, http.MethodGet, "/backup-plans", ""))
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	assertNoBackupWebSecrets(t, body)
	for _, want := range []string{"Backup Plans", ">nightly<", "primary", "badge-enabled", "0 30 4 * * *", "badge-success", "Run now", "/backup-plans/1/runs", "/backup-plans/1/edit", "2 path(s)", "/backup-plans/new"} {
		if !strings.Contains(body, want) {
			t.Fatalf("plans page missing %q", want)
		}
	}
	// The next run must be shown for the scheduled, enabled plan.
	if strings.Contains(body, "never run</span></td>") {
		t.Fatal("seeded run not shown")
	}
}

func TestBackupPlansWebListEmpty(t *testing.T) {
	root, store, _, _ := newBackupPlansWeb(t, writeBackupWebRestic(t, "exit 0"))
	rr := httptest.NewRecorder()
	root.ServeHTTP(rr, authenticatedRequest(t, store, http.MethodGet, "/backup-plans", ""))
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "No backup plans yet") {
		t.Fatal("empty state missing")
	}
}

func TestBackupPlanWebNewPageNoDestinations(t *testing.T) {
	root, store, _, _ := newBackupPlansWeb(t, writeBackupWebRestic(t, "exit 0"))
	rr := httptest.NewRecorder()
	root.ServeHTTP(rr, authenticatedRequest(t, store, http.MethodGet, "/backup-plans/new", ""))
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	assertNoBackupWebSecrets(t, body)
	for _, want := range []string{"New Backup Plan", "No backup destinations", `name="sources"`, "prestep_type", "exclude_presets", "0 30 4 * * * = daily 04:30", `href="/backups"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("new plan form missing %q", want)
		}
	}
	if strings.Contains(body, `class="btn btn-primary"`) {
		t.Fatal("form without destinations must not offer a submit button")
	}
	// Presets render in a stable (sorted) order.
	logsIdx := strings.Index(body, `value="logs"`)
	tmpIdx := strings.Index(body, `value="tmp"`)
	if logsIdx < 0 || tmpIdx < 0 || logsIdx > tmpIdx {
		t.Fatal("preset checkboxes missing or unsorted")
	}
}

func TestBackupPlanWebCreate(t *testing.T) {
	root, store, db, sched := newBackupPlansWeb(t, writeBackupWebRestic(t, "exit 0"))
	destID := seedBackupWebDestination(t, db, newBackupWebSealer(t), writeBackupWebRestic(t, "exit 0"), "primary", filepath.Join(t.TempDir(), "repo"))

	csrf, getReq := backupWebCSRF(t, root, store, "/backup-plans")
	form := backupPlanFormWithPresets(csrf, destID, []string{"logs", "tmp"})
	form.Set("excludes", "*.pyc\n")
	form.Set("window_start", "02:00")
	form.Set("window_end", "06:00")
	rr := backupWebPost(t, root, getReq, "/backup-plans", form)
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("create status=%d body=%s", rr.Code, rr.Body.String())
	}
	if loc := rr.Header().Get("Location"); !strings.Contains(loc, "notice=Plan+created") {
		t.Fatalf("create redirect=%q", loc)
	}

	plans, err := db.ListBackupPlans()
	if err != nil || len(plans) != 1 {
		t.Fatalf("ListBackupPlans: %v %d", err, len(plans))
	}
	plan := plans[0]
	assertNoBackupWebSecrets(t, fmt.Sprint(plan))
	if plan.Name != "nightly" || plan.DestinationID != destID {
		t.Fatalf("stored plan wrong: %+v", plan)
	}
	if len(plan.Sources) != 2 || plan.Sources[0] != "/srv/data" {
		t.Fatalf("sources wrong: %v", plan.Sources)
	}
	if len(plan.ExcludePresets) != 2 || len(plan.Excludes) != 1 || plan.Excludes[0] != "*.pyc" {
		t.Fatalf("excludes wrong: presets=%v custom=%v", plan.ExcludePresets, plan.Excludes)
	}
	if !plan.Enabled || plan.BandwidthUpKbps != 1024 || plan.Retention.KeepLast != 7 {
		t.Fatalf("plan fields wrong: %+v", plan)
	}
	if plan.WindowStart != "02:00" || plan.WindowEnd != "06:00" {
		t.Fatalf("window wrong: %+v", plan)
	}
	// The plan must be scheduled: the next run is computable.
	if sched.NextBackupRun(plan.ID) == nil {
		t.Fatal("created plan was not scheduled")
	}

	// The list page shows it.
	pageRR := httptest.NewRecorder()
	root.ServeHTTP(pageRR, authenticatedRequest(t, store, http.MethodGet, "/backup-plans", ""))
	if !strings.Contains(pageRR.Body.String(), "nightly") {
		t.Fatal("created plan not listed")
	}
}

func TestBackupPlanWebCreateValidationErrorKeepsInput(t *testing.T) {
	root, store, db, _ := newBackupPlansWeb(t, writeBackupWebRestic(t, "exit 0"))
	destID := seedBackupWebDestination(t, db, newBackupWebSealer(t), writeBackupWebRestic(t, "exit 0"), "primary", filepath.Join(t.TempDir(), "repo"))

	csrf, getReq := backupWebCSRF(t, root, store, "/backup-plans")
	fields := backupPlanFormFields(destID)
	fields["cron_expr"] = "not a cron"
	fields["name"] = "keep-me-name"
	rr := backupWebPost(t, root, getReq, "/backup-plans", backupWebForm(csrf, fields))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	// The error is shown and every submitted field is kept (lesson #13).
	for _, want := range []string{"invalid cron expression", `value="keep-me-name"`, "/srv/data", "/var/www", `value="not a cron"`, `name="bandwidth_up_kbps"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("re-render missing %q", want)
		}
	}
	plans, _ := db.ListBackupPlans()
	if len(plans) != 0 {
		t.Fatal("invalid plan must not be stored")
	}
}

func TestBackupPlanWebCreateNoDestination(t *testing.T) {
	root, store, _, _ := newBackupPlansWeb(t, writeBackupWebRestic(t, "exit 0"))
	csrf, getReq := backupWebCSRF(t, root, store, "/backup-plans")
	fields := backupPlanFormFields(0)
	fields["destination_id"] = ""
	fields["bandwidth_up_kbps"] = "4321"
	fields["keep_last"] = "seven"
	form := backupWebForm(csrf, fields)
	// A row without a type is skipped on save but kept on a re-render.
	form.Set("prestep_type", "")
	form.Set("prestep_container", "half-typed")
	rr := backupWebPost(t, root, getReq, "/backup-plans", form)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	for _, want := range []string{"a backup destination is required", `value="4321"`, `value="seven"`, `value="half-typed"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("re-render missing %q", want)
		}
	}
}

func TestBackupPlanWebCreateDuplicateName(t *testing.T) {
	root, store, db, _ := newBackupPlansWeb(t, writeBackupWebRestic(t, "exit 0"))
	destID := seedBackupWebDestination(t, db, newBackupWebSealer(t), writeBackupWebRestic(t, "exit 0"), "primary", filepath.Join(t.TempDir(), "repo"))
	seedBackupPlan(t, db, destID, "nightly", true)

	csrf, getReq := backupWebCSRF(t, root, store, "/backup-plans")
	rr := backupWebPost(t, root, getReq, "/backup-plans", backupWebForm(csrf, backupPlanFormFields(destID)))
	if rr.Code != http.StatusConflict {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	if !strings.Contains(body, "already exists") || !strings.Contains(body, `value="nightly"`) {
		t.Fatal("duplicate-name error re-render missing")
	}
}

func TestBackupPlanWebEdit(t *testing.T) {
	root, store, db, _ := newBackupPlansWeb(t, writeBackupWebRestic(t, "exit 0"))
	destID := seedBackupWebDestination(t, db, newBackupWebSealer(t), writeBackupWebRestic(t, "exit 0"), "primary", filepath.Join(t.TempDir(), "repo"))
	plan := seedBackupPlan(t, db, destID, "nightly", true)
	plan.ExcludePresets = []string{"logs"}
	plan.PreSteps = []models.BackupPreStep{{Type: models.PreStepTypePGDumpAll, Container: "pg", OutputFile: "pg.sql"}}
	if err := db.UpdateBackupPlan(plan); err != nil {
		t.Fatalf("UpdateBackupPlan: %v", err)
	}

	// The edit form prefills the stored plan.
	rr := httptest.NewRecorder()
	root.ServeHTTP(rr, authenticatedRequest(t, store, http.MethodGet, "/backup-plans/1/edit", ""))
	if rr.Code != http.StatusOK {
		t.Fatalf("edit status=%d body=%s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	assertNoBackupWebSecrets(t, body)
	for _, want := range []string{"Edit nightly", `value="nightly"`, `value="1" selected`, "/srv/data", `value="pg_dumpall" selected`, `value="pg"`, `value="pg.sql"`, `name="exclude_presets" value="logs" checked`, "Save changes"} {
		if !strings.Contains(body, want) {
			t.Fatalf("edit form missing %q", want)
		}
	}

	// Update through the form.
	csrf, getReq := backupWebCSRF(t, root, store, "/backup-plans/1/edit")
	fields := backupPlanFormFields(destID)
	fields["name"] = "renamed"
	fields["keep_last"] = "not a number"
	badRR := backupWebPost(t, root, getReq, "/backup-plans/1", backupWebForm(csrf, fields))
	if badRR.Code != http.StatusBadRequest {
		t.Fatalf("bad update status=%d body=%s", badRR.Code, badRR.Body.String())
	}
	if !strings.Contains(badRR.Body.String(), "must be numbers") {
		t.Fatal("numeric parse error not rendered")
	}

	fields["keep_last"] = "14"
	rr = backupWebPost(t, root, getReq, "/backup-plans/1", backupWebForm(csrf, fields))
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("update status=%d body=%s", rr.Code, rr.Body.String())
	}
	if loc := rr.Header().Get("Location"); !strings.Contains(loc, "notice=Plan+updated") {
		t.Fatalf("update redirect=%q", loc)
	}
	updated, err := db.GetBackupPlan(1)
	if err != nil {
		t.Fatalf("GetBackupPlan: %v", err)
	}
	if updated.Name != "renamed" || updated.Retention.KeepLast != 14 {
		t.Fatalf("update not applied: %+v", updated)
	}
}

func TestBackupPlanWebRun(t *testing.T) {
	root, store, db, _ := newBackupPlansWeb(t, writeBackupWebRestic(t, "exit 0"))
	destID := seedBackupWebDestination(t, db, newBackupWebSealer(t), writeBackupWebRestic(t, "exit 0"), "primary", t.TempDir())
	plan := seedBackupPlan(t, db, destID, "nightly", true)

	csrf, getReq := backupWebCSRF(t, root, store, "/backup-plans")
	rr := backupWebPost(t, root, getReq, fmt.Sprintf("/backup-plans/%d/run", plan.ID), backupWebForm(csrf, nil))
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("run status=%d body=%s", rr.Code, rr.Body.String())
	}
	if loc := rr.Header().Get("Location"); !strings.Contains(loc, "notice=Run+started") {
		t.Fatalf("run redirect=%q", loc)
	}

	// The run lands in the plan's history.
	deadline := time.Now().Add(10 * time.Second)
	var run models.BackupRun
	for time.Now().Before(deadline) {
		runs, err := db.ListBackupRuns(plan.ID, 1)
		if err != nil {
			t.Fatalf("ListBackupRuns: %v", err)
		}
		if len(runs) > 0 && runs[0].Status != models.BackupRunStatusRunning {
			run = runs[0]
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if run.ID == 0 {
		t.Fatal("no finished run appeared")
	}
	if run.Status != models.BackupRunStatusOK {
		t.Fatalf("run status=%q error=%q", run.Status, run.Error)
	}

	// The history page shows the run with its statistics.
	pageRR := httptest.NewRecorder()
	root.ServeHTTP(pageRR, authenticatedRequest(t, store, http.MethodGet, fmt.Sprintf("/backup-plans/%d/runs", plan.ID), ""))
	if pageRR.Code != http.StatusOK {
		t.Fatalf("runs page status=%d body=%s", pageRR.Code, pageRR.Body.String())
	}
	body := pageRR.Body.String()
	assertNoBackupWebSecrets(t, body)
	for _, want := range []string{"Runs of nightly", "badge-success", fmt.Sprintf("/backup-runs/%d", run.ID), "Run now"} {
		if !strings.Contains(body, want) {
			t.Fatalf("runs page missing %q", want)
		}
	}

	// The run page shows the statistics and the log tail.
	runRR := httptest.NewRecorder()
	root.ServeHTTP(runRR, authenticatedRequest(t, store, http.MethodGet, fmt.Sprintf("/backup-runs/%d", run.ID), ""))
	if runRR.Code != http.StatusOK {
		t.Fatalf("run page status=%d body=%s", runRR.Code, runRR.Body.String())
	}
	runBody := runRR.Body.String()
	assertNoBackupWebSecrets(t, runBody)
	for _, want := range []string{"Backup Run", "nightly", "badge-success", "Files new / changed", "Bytes added / total", `<pre`} {
		if !strings.Contains(runBody, want) {
			t.Fatalf("run page missing %q", want)
		}
	}
}

func TestBackupPlanWebRunLogTailBoundedAndMissing(t *testing.T) {
	root, store, db, _ := newBackupPlansWeb(t, writeBackupWebRestic(t, "exit 0"))
	destID := seedBackupWebDestination(t, db, newBackupWebSealer(t), writeBackupWebRestic(t, "exit 0"), "primary", filepath.Join(t.TempDir(), "repo"))
	plan := seedBackupPlan(t, db, destID, "nightly", true)

	// A run whose log is larger than the tail bound.
	big := filepath.Join(t.TempDir(), "big.log")
	if err := os.WriteFile(big, []byte(strings.Repeat("x\n", 40000)), 0600); err != nil {
		t.Fatal(err)
	}
	bigRun := &models.BackupRun{PlanID: plan.ID, StartedAt: time.Now(), Status: models.BackupRunStatusOK, LogPath: big}
	if err := db.CreateBackupRun(bigRun); err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	root.ServeHTTP(rr, authenticatedRequest(t, store, http.MethodGet, fmt.Sprintf("/backup-runs/%d", bigRun.ID), ""))
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d", rr.Code)
	}
	if !strings.Contains(rr.Body.String(), "showing the last part of the log") {
		t.Fatal("truncation note missing")
	}

	// A run with no log file at all (skipped runs never reach restic).
	skipped := &models.BackupRun{PlanID: plan.ID, StartedAt: time.Now(), Status: models.BackupRunStatusSkipped}
	if err := db.CreateBackupRun(skipped); err != nil {
		t.Fatal(err)
	}
	rr = httptest.NewRecorder()
	root.ServeHTTP(rr, authenticatedRequest(t, store, http.MethodGet, fmt.Sprintf("/backup-runs/%d", skipped.ID), ""))
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d", rr.Code)
	}
	if !strings.Contains(rr.Body.String(), "No log available") {
		t.Fatal("missing-log notice not rendered")
	}
}

func TestBackupPlanWebRunNotFound(t *testing.T) {
	root, store, _, _ := newBackupPlansWeb(t, writeBackupWebRestic(t, "exit 0"))
	csrf, getReq := backupWebCSRF(t, root, store, "/backup-plans")
	rr := backupWebPost(t, root, getReq, "/backup-plans/999/run", backupWebForm(csrf, nil))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("run unknown plan status=%d", rr.Code)
	}
}

func TestBackupPlanWebDelete(t *testing.T) {
	root, store, db, sched := newBackupPlansWeb(t, writeBackupWebRestic(t, "exit 0"))
	destID := seedBackupWebDestination(t, db, newBackupWebSealer(t), writeBackupWebRestic(t, "exit 0"), "primary", filepath.Join(t.TempDir(), "repo"))
	plan := seedBackupPlan(t, db, destID, "nightly", true)
	if err := sched.AddBackupPlan(plan); err != nil {
		t.Fatalf("AddBackupPlan: %v", err)
	}
	if sched.NextBackupRun(plan.ID) == nil {
		t.Fatal("plan not scheduled before delete")
	}

	csrf, getReq := backupWebCSRF(t, root, store, "/backup-plans")
	rr := backupWebPost(t, root, getReq, fmt.Sprintf("/backup-plans/%d/delete", plan.ID), backupWebForm(csrf, nil))
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("delete status=%d body=%s", rr.Code, rr.Body.String())
	}
	if loc := rr.Header().Get("Location"); !strings.Contains(loc, "notice=") {
		t.Fatalf("delete redirect=%q", loc)
	}
	gone, err := db.GetBackupPlan(plan.ID)
	if err != nil || gone != nil {
		t.Fatalf("plan still present after delete: %v %+v", err, gone)
	}
	if sched.NextBackupRun(plan.ID) != nil {
		t.Fatal("deleted plan still scheduled")
	}

	rr = backupWebPost(t, root, getReq, "/backup-plans/999/delete", backupWebForm(csrf, nil))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("delete unknown status=%d", rr.Code)
	}
}

func TestBackupPlanWebCSRFRejected(t *testing.T) {
	root, store, db, _ := newBackupPlansWeb(t, writeBackupWebRestic(t, "exit 0"))
	destID := seedBackupWebDestination(t, db, newBackupWebSealer(t), writeBackupWebRestic(t, "exit 0"), "primary", filepath.Join(t.TempDir(), "repo"))
	plan := seedBackupPlan(t, db, destID, "nightly", true)

	_, getReq := backupWebCSRF(t, root, store, "/backup-plans")
	paths := []string{"/backup-plans", "/backup-plans/1", "/backup-plans/1/delete", "/backup-plans/1/run"}
	for _, path := range paths {
		for _, token := range []string{"wrong", ""} {
			form := url.Values{}
			if token != "" {
				form.Set("csrf_token", token)
			}
			rr := backupWebPost(t, root, getReq, path, form)
			if rr.Code != http.StatusForbidden {
				t.Fatalf("POST %s with token %q: status=%d", path, token, rr.Code)
			}
		}
	}
	_ = plan
}

func TestBackupPlanWebDisabled(t *testing.T) {
	db := testutil.TestDB(t)
	store := testutil.TestSessionStore(t)
	// A service without a sealer is disabled; the scheduler is nil here
	// too, so the pages must not touch it.
	svc := backup.NewService(db, nil, backup.Restic{Bin: writeBackupWebRestic(t, "exit 0")})
	w := web.New(db, nil, nil, nil, store, auth.NewLoginRateLimiter(), testutil.TestAuthConfig(), testutil.TestServerConfig(), false, t.TempDir(), svc)
	root := mux.NewRouter()
	webRouter := root.NewRoute().Subrouter()
	webRouter.Use(auth.SessionMiddleware(store))
	w.RegisterRoutes(webRouter)

	// A destination and a plan exist; the pages list them.
	sealed, err := newBackupWebSealer(t).Seal(backupWebPassword)
	if err != nil {
		t.Fatal(err)
	}
	dest := &models.BackupDestination{
		Name:           "primary",
		Type:           backup.DestinationTypeLocal,
		Location:       filepath.Join(t.TempDir(), "repo"),
		SealedPassword: sealed,
	}
	if err := db.CreateBackupDestination(dest); err != nil {
		t.Fatal(err)
	}
	seedBackupPlan(t, db, dest.ID, "nightly", true)

	rr := httptest.NewRecorder()
	root.ServeHTTP(rr, authenticatedRequest(t, store, http.MethodGet, "/backup-plans", ""))
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	assertNoBackupWebSecrets(t, body)
	if !strings.Contains(body, "Backups are disabled") || !strings.Contains(body, ">nightly<") {
		t.Fatal("disabled banner or plan list missing")
	}
	if strings.Contains(body, "Run now") || strings.Contains(body, "/backup-plans/1/edit") || strings.Contains(body, "New plan") {
		t.Fatal("key-requiring actions must be hidden when disabled")
	}
	if !strings.Contains(body, `action="/backup-plans/1/delete"`) {
		t.Fatal("delete must stay available when disabled")
	}

	csrf, getReq := backupWebCSRF(t, root, store, "/backup-plans")
	rr = backupWebPost(t, root, getReq, "/backup-plans", backupWebForm(csrf, backupPlanFormFields(dest.ID)))
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("disabled create status=%d", rr.Code)
	}
	if loc := rr.Header().Get("Location"); !strings.Contains(loc, "error=") || !strings.Contains(loc, "disabled") {
		t.Fatalf("disabled create redirect=%q", loc)
	}

	for _, path := range []string{"/backup-plans/new", "/backup-plans/1/edit"} {
		rr = httptest.NewRecorder()
		root.ServeHTTP(rr, authenticatedRequest(t, store, http.MethodGet, path, ""))
		if loc := rr.Header().Get("Location"); rr.Code != http.StatusSeeOther || !strings.Contains(loc, "error=") {
			t.Fatalf("disabled GET %s status=%d redirect=%q", path, rr.Code, loc)
		}
	}

	rr = backupWebPost(t, root, getReq, "/backup-plans/1/run", backupWebForm(csrf, nil))
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("disabled run status=%d", rr.Code)
	}
	if loc := rr.Header().Get("Location"); !strings.Contains(loc, "error=") || !strings.Contains(loc, "disabled") {
		t.Fatalf("disabled run redirect=%q", loc)
	}

	rr = backupWebPost(t, root, getReq, "/backup-plans/1/delete", backupWebForm(csrf, nil))
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("disabled delete status=%d body=%s", rr.Code, rr.Body.String())
	}
	if loc := rr.Header().Get("Location"); !strings.Contains(loc, "notice=") {
		t.Fatalf("disabled delete redirect=%q", loc)
	}
}

func TestBackupPlanWebPagesNotFound(t *testing.T) {
	root, store, _, _ := newBackupPlansWeb(t, writeBackupWebRestic(t, "exit 0"))
	for _, path := range []string{"/backup-plans/999/edit", "/backup-plans/999/runs"} {
		rr := httptest.NewRecorder()
		root.ServeHTTP(rr, authenticatedRequest(t, store, http.MethodGet, path, ""))
		if rr.Code != http.StatusNotFound {
			t.Fatalf("GET %s status=%d", path, rr.Code)
		}
	}
	rr := httptest.NewRecorder()
	root.ServeHTTP(rr, authenticatedRequest(t, store, http.MethodGet, "/backup-runs/999", ""))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("GET /backup-runs/999 status=%d", rr.Code)
	}
	rr = httptest.NewRecorder()
	root.ServeHTTP(rr, authenticatedRequest(t, store, http.MethodGet, "/backup-plans/abc/runs", ""))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("GET /backup-plans/abc/runs status=%d", rr.Code)
	}
}

func TestBackupPlanWebRunsEmptyHistory(t *testing.T) {
	root, store, db, _ := newBackupPlansWeb(t, writeBackupWebRestic(t, "exit 0"))
	destID := seedBackupWebDestination(t, db, newBackupWebSealer(t), writeBackupWebRestic(t, "exit 0"), "primary", filepath.Join(t.TempDir(), "repo"))
	plan := seedBackupPlan(t, db, destID, "nightly", true)
	rr := httptest.NewRecorder()
	root.ServeHTTP(rr, authenticatedRequest(t, store, http.MethodGet, fmt.Sprintf("/backup-plans/%d/runs", plan.ID), ""))
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "No runs yet") {
		t.Fatal("empty history notice missing")
	}
}

func TestBackupPlanWebRunFailureShownInHistory(t *testing.T) {
	bin := writeBackupWebRestic(t, "exit 1")
	root, store, db, _ := newBackupPlansWeb(t, bin)
	destID := seedBackupWebDestination(t, db, newBackupWebSealer(t), bin, "primary", t.TempDir())
	plan := seedBackupPlan(t, db, destID, "nightly", true)

	csrf, getReq := backupWebCSRF(t, root, store, "/backup-plans")
	rr := backupWebPost(t, root, getReq, fmt.Sprintf("/backup-plans/%d/run", plan.ID), backupWebForm(csrf, nil))
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("run status=%d body=%s", rr.Code, rr.Body.String())
	}

	deadline := time.Now().Add(10 * time.Second)
	for {
		runs, err := db.ListBackupRuns(plan.ID, 1)
		if err != nil {
			t.Fatalf("ListBackupRuns: %v", err)
		}
		if len(runs) > 0 && runs[0].Status == models.BackupRunStatusFailed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no failed run appeared: %+v", runs)
		}
		time.Sleep(25 * time.Millisecond)
	}

	pageRR := httptest.NewRecorder()
	root.ServeHTTP(pageRR, authenticatedRequest(t, store, http.MethodGet, fmt.Sprintf("/backup-plans/%d/runs", plan.ID), ""))
	body := pageRR.Body.String()
	assertNoBackupWebSecrets(t, body)
	if !strings.Contains(body, "badge-failed") {
		t.Fatal("failed run not shown in history")
	}
}

func TestBackupPlanWebFormOffersBlankPreStepRow(t *testing.T) {
	root, store, db, _ := newBackupPlansWeb(t, writeBackupWebRestic(t, "exit 0"))
	destID := seedBackupWebDestination(t, db, newBackupWebSealer(t), writeBackupWebRestic(t, "exit 0"), "primary", filepath.Join(t.TempDir(), "repo"))
	plan := seedBackupPlan(t, db, destID, "nightly", true)
	for _, name := range []string{"a.sql", "b.sql", "c.sql"} {
		plan.PreSteps = append(plan.PreSteps, models.BackupPreStep{Type: models.PreStepTypePGDumpAll, Container: "pg", OutputFile: name})
	}
	if err := db.UpdateBackupPlan(plan); err != nil {
		t.Fatalf("UpdateBackupPlan: %v", err)
	}

	rr := httptest.NewRecorder()
	root.ServeHTTP(rr, authenticatedRequest(t, store, http.MethodGet, fmt.Sprintf("/backup-plans/%d/edit", plan.ID), ""))
	if got := strings.Count(rr.Body.String(), `name="prestep_type"`); got != 4 {
		t.Fatalf("pre-step rows=%d, want 3 stored + 1 blank", got)
	}
}
