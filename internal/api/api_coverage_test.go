package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/mux"

	"github.com/hermes-scheduler/hermes/internal/api"
	"github.com/hermes-scheduler/hermes/internal/auth"
	"github.com/hermes-scheduler/hermes/internal/models"
	"github.com/hermes-scheduler/hermes/internal/testutil"
)

func newClosedDBAPI(t *testing.T) *mux.Router {
	t.Helper()
	db, exec, sched, notif := testutil.TestStack(t)
	fleetMgr := testutil.TestFleetManager(t, db, notif)
	apiHandler := api.New(db, sched, exec, fleetMgr)
	router := mux.NewRouter()
	router.Use(auth.BasicAuthMiddleware(testutil.TestAuthConfig()))
	apiHandler.RegisterRoutes(router)
	apiHandler.RegisterFleetRoutes(router)
	if err := db.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}
	return router
}

func TestAPIListJobsEmpty(t *testing.T) {
	router, _, _ := newTestAPI(t)
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, authRequest(http.MethodGet, "/jobs", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	if got := strings.TrimSpace(rr.Body.String()); got != "[]" {
		t.Fatalf("body=%q", got)
	}
}

func TestAPIClosedDatabaseErrors(t *testing.T) {
	router := newClosedDBAPI(t)

	jobBody, _ := json.Marshal(map[string]string{
		"name": "x", "cron_expr": "0 0 0 * * *", "command": "echo",
	})
	cases := []struct {
		method, path string
		body         []byte
		want         int
	}{
		{http.MethodGet, "/jobs", nil, http.StatusInternalServerError},
		{http.MethodGet, "/jobs/1", nil, http.StatusInternalServerError},
		{http.MethodPost, "/jobs", jobBody, http.StatusInternalServerError},
		{http.MethodPut, "/jobs/1", jobBody, http.StatusInternalServerError},
		{http.MethodDelete, "/jobs/1", nil, http.StatusInternalServerError},
		{http.MethodPost, "/jobs/1/run", nil, http.StatusInternalServerError},
		{http.MethodGet, "/jobs/1/executions", nil, http.StatusInternalServerError},
		{http.MethodGet, "/executions/1/logs", nil, http.StatusInternalServerError},
		{http.MethodGet, "/fleet/peers", nil, http.StatusInternalServerError},
		{http.MethodGet, "/fleet/local", nil, http.StatusInternalServerError},
		{http.MethodPut, "/fleet/local", []byte(`{"name":"x"}`), http.StatusBadRequest},
	}
	for _, tc := range cases {
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, authRequest(tc.method, tc.path, tc.body))
		if rr.Code != tc.want {
			t.Fatalf("%s %s status=%d want=%d body=%s", tc.method, tc.path, rr.Code, tc.want, rr.Body.String())
		}
	}
}

func TestAPIInvalidIDPaths(t *testing.T) {
	router, _, _ := newTestAPI(t)

	cases := []struct{ method, path string }{
		{http.MethodPut, "/jobs/bad"},
		{http.MethodDelete, "/jobs/bad"},
		{http.MethodPost, "/jobs/bad/run"},
		{http.MethodGet, "/jobs/bad/executions"},
		{http.MethodPost, "/executions/bad/cancel"},
		{http.MethodGet, "/executions/bad/logs"},
	}
	for _, tc := range cases {
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, authRequest(tc.method, tc.path, nil))
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("%s %s status=%d", tc.method, tc.path, rr.Code)
		}
	}
}

func TestAPICreateJobInvalidCronRejected(t *testing.T) {
	router, db, _ := newTestAPI(t)

	body, _ := json.Marshal(map[string]string{
		"name": "bad-cron", "cron_expr": "not a cron", "command": "echo",
	})
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, authRequest(http.MethodPost, "/jobs", body))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	jobs, err := db.ListJobs()
	if err != nil || len(jobs) != 0 {
		t.Fatalf("jobs=%d err=%v, want none created", len(jobs), err)
	}
}

func TestAPICreateJobFiveFieldCronRejected(t *testing.T) {
	router, db, _ := newTestAPI(t)

	body, _ := json.Marshal(map[string]string{
		"name": "five-field", "cron_expr": "0 0 * * *", "command": "echo",
	})
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, authRequest(http.MethodPost, "/jobs", body))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	jobs, err := db.ListJobs()
	if err != nil || len(jobs) != 0 {
		t.Fatalf("jobs=%d err=%v, want none created", len(jobs), err)
	}
}

func TestAPIUpdateJobInvalidCronRejected(t *testing.T) {
	router, db, _ := newTestAPI(t)

	job := &models.Job{
		Name: "upd-bad-cron", CronExpr: "0 0 0 * * *", RunnerType: models.RunnerTypeShell,
		Command: "echo", EnvVars: "{}", Status: models.JobStatusEnabled,
	}
	if err := db.CreateJob(job); err != nil {
		t.Fatal(err)
	}

	body, _ := json.Marshal(map[string]string{
		"name": "upd-bad-cron", "cron_expr": "not a cron", "command": "echo",
		"status": string(models.JobStatusEnabled),
	})
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, authRequest(http.MethodPut, "/jobs/1", body))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	updated, err := db.GetJob(1)
	if err != nil || updated == nil {
		t.Fatalf("get job: %v", err)
	}
	if updated.CronExpr != "0 0 0 * * *" {
		t.Fatalf("cron_expr=%q, want unchanged %q", updated.CronExpr, "0 0 0 * * *")
	}
}

func TestAPIListExecutionsLimitEdgeValues(t *testing.T) {
	router, db, _ := newTestAPI(t)

	job := &models.Job{
		Name: "limit-edges", CronExpr: "0 0 0 * * *", RunnerType: models.RunnerTypeShell,
		Command: "echo", EnvVars: "{}", Status: models.JobStatusEnabled,
	}
	if err := db.CreateJob(job); err != nil {
		t.Fatal(err)
	}

	logDir := t.TempDir()
	base := time.Now().UTC().Add(-time.Hour)
	for i := 0; i < 60; i++ {
		e := &models.Execution{
			JobID: job.ID, StartTime: base.Add(time.Duration(i) * time.Minute),
			Status: models.ExecStatusSuccess, LogPath: filepath.Join(logDir, "exec.log"), Trigger: "manual",
		}
		if err := db.CreateExecution(e); err != nil {
			t.Fatal(err)
		}
	}

	// The handler defaults to 50 and only honours limits in (0, 200];
	// anything else falls back to the default.
	cases := []struct {
		limit string
		want  int
	}{
		{"", 50},    // no limit -> default
		{"0", 50},   // invalid -> default
		{"-5", 50},  // invalid -> default
		{"abc", 50}, // unparseable -> default
		{"201", 50}, // above max -> clamped to default
		{"200", 60}, // at max -> all rows
		{"3", 3},    // valid -> honoured
	}
	for _, tc := range cases {
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, authRequest(http.MethodGet, "/jobs/1/executions?limit="+tc.limit, nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("limit=%s status=%d", tc.limit, rr.Code)
		}
		var execs []map[string]interface{}
		if err := json.Unmarshal(rr.Body.Bytes(), &execs); err != nil {
			t.Fatalf("limit=%s body=%s: %v", tc.limit, rr.Body.String(), err)
		}
		if len(execs) != tc.want {
			t.Fatalf("limit=%s returned %d executions, want %d", tc.limit, len(execs), tc.want)
		}
	}
}

func TestAPIExecutionLogsFileMissing(t *testing.T) {
	router, db, _ := newTestAPI(t)

	job := &models.Job{
		Name: "missing-log", CronExpr: "0 0 0 * * *", RunnerType: models.RunnerTypeShell,
		Command: "echo", EnvVars: "{}", Status: models.JobStatusEnabled,
	}
	if err := db.CreateJob(job); err != nil {
		t.Fatal(err)
	}
	exec := &models.Execution{
		JobID: job.ID, StartTime: time.Now().UTC(), Status: models.ExecStatusSuccess,
		LogPath: filepath.Join(t.TempDir(), "missing.log"), Trigger: "manual",
	}
	if err := db.CreateExecution(exec); err != nil {
		t.Fatal(err)
	}

	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, authRequest(http.MethodGet, "/executions/1/logs", nil))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
}

func TestAPIFleetHandshakeMissingFields(t *testing.T) {
	router, _, secret := newFleetAPI(t)

	req := httptest.NewRequest(http.MethodPost, "/api/fleet/handshake", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+secret)
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
}

func TestAPIFleetAddPeerInvalidJSON(t *testing.T) {
	router, _, _ := newTestAPI(t)

	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, authRequest(http.MethodPost, "/fleet/peers", []byte(`not json`)))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
}
