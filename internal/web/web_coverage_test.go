package web_test

import (
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hermes-scheduler/hermes/internal/models"
	"github.com/hermes-scheduler/hermes/internal/testutil"
)

func createTestJob(t *testing.T, deps *testutil.WebDeps, name string, status models.JobStatus) *models.Job {
	t.Helper()
	job := &models.Job{
		Name: name, CronExpr: "0 0 0 * * *", RunnerType: models.RunnerTypeShell,
		Command: "echo " + name, EnvVars: "{}", Status: status,
	}
	if err := deps.DB.CreateJob(job); err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	return job
}

func postWithCookies(t *testing.T, sessionReq *http.Request, path, body string) *http.Request {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for _, c := range sessionReq.Cookies() {
		req.AddCookie(c)
	}
	return req
}

func TestWebDashboardStatusAndPeerClasses(t *testing.T) {
	router, store, deps := newTestWeb(t)

	now := time.Now().UTC()
	next := now.Add(time.Hour)

	statuses := []string{"success", "failed", "running", "canceled", "weird"}
	var detailJobID int64
	for i, st := range statuses {
		job := createTestJob(t, deps, fmt.Sprintf("status-%d", i), models.JobStatusEnabled)
		if err := deps.DB.UpdateJobLastRun(job.ID, now, st); err != nil {
			t.Fatalf("UpdateJobLastRun: %v", err)
		}
		if err := deps.DB.UpdateJobNextRun(job.ID, &next); err != nil {
			t.Fatalf("UpdateJobNextRun: %v", err)
		}
		if err := deps.Sched.AddJob(job); err != nil {
			t.Fatalf("AddJob: %v", err)
		}
		if i == 0 {
			detailJobID = job.ID
		}
	}

	// LastRunAt set with empty status: statusClass default branch and deref("").
	emptyJob := createTestJob(t, deps, "empty-status", models.JobStatusEnabled)
	if err := deps.DB.UpdateJobLastRun(emptyJob.ID, now, ""); err != nil {
		t.Fatalf("UpdateJobLastRun: %v", err)
	}

	peers := []struct {
		status models.PeerStatus
		seen   *time.Time
	}{
		{models.PeerStatusOnline, &now},
		{models.PeerStatusOffline, nil},
		{models.PeerStatusUnknown, &now},
	}
	for i, p := range peers {
		peer := &models.Peer{
			NodeID: fmt.Sprintf("peer-%d", i), Name: fmt.Sprintf("Peer %d", i),
			Address: fmt.Sprintf("http://peer%d.test", i), PeerSecret: "secret",
			Status: p.status, LastSeenAt: p.seen,
		}
		if err := deps.DB.UpsertPeer(peer); err != nil {
			t.Fatalf("UpsertPeer: %v", err)
		}
	}

	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, authenticatedRequest(t, store, http.MethodGet, "/", ""))
	if rr.Code != http.StatusOK {
		t.Fatalf("dashboard status=%d body=%s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	for _, want := range []string{"badge-success", "badge-failed", "badge-running", "badge-canceled", "badge-disabled"} {
		if !strings.Contains(body, want) {
			t.Fatalf("dashboard body missing %q", want)
		}
	}
	for _, want := range []string{"Peer 0", "Peer 1", "Peer 2"} {
		if !strings.Contains(body, want) {
			t.Fatalf("dashboard body missing inserted peer %q", want)
		}
	}

	rr = httptest.NewRecorder()
	router.ServeHTTP(rr, authenticatedRequest(t, store, http.MethodGet, fmt.Sprintf("/jobs/%d", detailJobID), ""))
	if rr.Code != http.StatusOK {
		t.Fatalf("job detail status=%d", rr.Code)
	}
	if !strings.Contains(rr.Body.String(), "status-0") {
		t.Fatal("job detail body missing job name")
	}

	rr = httptest.NewRecorder()
	router.ServeHTTP(rr, authenticatedRequest(t, store, http.MethodGet, fmt.Sprintf("/jobs/%d", emptyJob.ID), ""))
	if rr.Code != http.StatusOK {
		t.Fatalf("empty-status job detail status=%d", rr.Code)
	}
	if !strings.Contains(rr.Body.String(), "empty-status") {
		t.Fatal("empty-status job detail body missing job name")
	}
}

func TestWebJobDetailExecutionRendering(t *testing.T) {
	router, store, deps := newTestWeb(t)
	job := createTestJob(t, deps, "exec-render", models.JobStatusEnabled)

	base := time.Now().UTC().Add(-10 * time.Minute)
	missingLog := filepath.Join(t.TempDir(), "does-not-exist.log")

	craft := func(status models.ExecutionStatus, start time.Time, end time.Time, hasEnd bool) int64 {
		e := &models.Execution{
			JobID: job.ID, StartTime: start, Status: status,
			LogPath: missingLog, Trigger: "manual",
		}
		if hasEnd {
			e.EndTime = sql.NullTime{Time: end, Valid: true}
			e.ExitCode = sql.NullInt64{Int64: 0, Valid: true}
		}
		if err := deps.DB.CreateExecution(e); err != nil {
			t.Fatalf("CreateExecution: %v", err)
		}
		if err := deps.DB.UpdateExecution(e); err != nil {
			t.Fatalf("UpdateExecution: %v", err)
		}
		return e.ID
	}

	successID := craft(models.ExecStatusSuccess, base, base.Add(500*time.Millisecond), true)
	craft(models.ExecStatusFailed, base, base.Add(90*time.Second), true)
	craft(models.ExecStatusCanceled, base, base.Add(125*time.Second), true)
	craft(models.ExecStatusRunning, time.Time{}, time.Time{}, false)
	craft(models.ExecutionStatus("skipped"), base, base.Add(time.Second), true)

	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, authenticatedRequest(t, store, http.MethodGet, fmt.Sprintf("/jobs/%d", job.ID), ""))
	if rr.Code != http.StatusOK {
		t.Fatalf("job detail status=%d", rr.Code)
	}
	body := rr.Body.String()
	for _, want := range []string{"badge-success", "badge-failed", "badge-canceled", "badge-running", "badge-disabled", "running..."} {
		if !strings.Contains(body, want) {
			t.Fatalf("job detail body missing %q", want)
		}
	}

	// Log file missing: view page renders with empty logs, stream endpoint 404s.
	rr = httptest.NewRecorder()
	router.ServeHTTP(rr, authenticatedRequest(t, store, http.MethodGet, fmt.Sprintf("/executions/%d/logs", successID), ""))
	if rr.Code != http.StatusOK {
		t.Fatalf("view logs status=%d", rr.Code)
	}

	rr = httptest.NewRecorder()
	router.ServeHTTP(rr, authenticatedRequest(t, store, http.MethodGet, fmt.Sprintf("/executions/%d/logs/stream", successID), ""))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("stream missing log status=%d", rr.Code)
	}
}

func TestWebNotFoundAndCancelMissingExecution(t *testing.T) {
	router, store, _ := newTestWeb(t)

	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, authenticatedRequest(t, store, http.MethodGet, "/jobs/bad", ""))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("jobs/bad status=%d", rr.Code)
	}

	getPaths := []string{"/jobs/9999/edit"}
	postPaths := []string{"/jobs/9999/edit", "/jobs/9999/run", "/jobs/9999/toggle"}
	for _, path := range getPaths {
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, authenticatedRequest(t, store, http.MethodGet, path, ""))
		if rr.Code != http.StatusNotFound {
			t.Fatalf("GET %s status=%d", path, rr.Code)
		}
	}
	for _, path := range postPaths {
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, authenticatedRequest(t, store, http.MethodPost, path, ""))
		if rr.Code != http.StatusNotFound {
			t.Fatalf("POST %s status=%d", path, rr.Code)
		}
	}

	rr = httptest.NewRecorder()
	router.ServeHTTP(rr, authenticatedRequest(t, store, http.MethodGet, "/executions/9999/logs", ""))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("executions logs status=%d", rr.Code)
	}

	rr = httptest.NewRecorder()
	router.ServeHTTP(rr, authenticatedRequest(t, store, http.MethodGet, "/executions/9999/logs/stream", ""))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("executions stream status=%d", rr.Code)
	}

	rr = httptest.NewRecorder()
	router.ServeHTTP(rr, authenticatedRequest(t, store, http.MethodPost, "/executions/9999/cancel", ""))
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("cancel missing exec status=%d", rr.Code)
	}
	if loc := rr.Header().Get("Location"); loc != "/" {
		t.Fatalf("cancel missing exec location=%q", loc)
	}
}

func TestWebToggleDisabledJobEnables(t *testing.T) {
	router, store, deps := newTestWeb(t)
	job := createTestJob(t, deps, "toggle-on", models.JobStatusDisabled)

	req := authenticatedRequest(t, store, http.MethodPost, fmt.Sprintf("/jobs/%d/toggle", job.ID), "")
	req.Header.Set("Referer", "/custom-ref")
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("toggle status=%d", rr.Code)
	}
	if loc := rr.Header().Get("Location"); loc != "/custom-ref" {
		t.Fatalf("toggle location=%q", loc)
	}

	updated, err := deps.DB.GetJob(job.ID)
	if err != nil || updated == nil {
		t.Fatalf("GetJob: %v", err)
	}
	if updated.Status != models.JobStatusEnabled {
		t.Fatalf("status=%q after toggle", updated.Status)
	}
}

func TestWebLoginParseFormError(t *testing.T) {
	router, _, _ := newTestWeb(t)
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader("%zz"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status=%d", rr.Code)
	}
}

func TestWebLoginRateLimited(t *testing.T) {
	router, _, _ := newTestWeb(t)

	for i := 0; i < 5; i++ {
		loginRR := httptest.NewRecorder()
		router.ServeHTTP(loginRR, httptest.NewRequest(http.MethodGet, "/login", nil))
		csrf := extractCSRFFromBody(t, loginRR.Body.String())

		form := url.Values{}
		form.Set("username", "admin")
		form.Set("password", "wrong")
		form.Set("csrf_token", csrf)
		req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		for _, c := range loginRR.Result().Cookies() {
			req.AddCookie(c)
		}
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("attempt %d status=%d", i, rr.Code)
		}
	}

	loginRR := httptest.NewRecorder()
	router.ServeHTTP(loginRR, httptest.NewRequest(http.MethodGet, "/login", nil))
	csrf := extractCSRFFromBody(t, loginRR.Body.String())
	form := url.Values{}
	form.Set("username", "admin")
	form.Set("password", "secret")
	form.Set("csrf_token", csrf)
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for _, c := range loginRR.Result().Cookies() {
		req.AddCookie(c)
	}
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	if rr.Code != http.StatusTooManyRequests {
		t.Fatalf("rate limited status=%d body=%s", rr.Code, rr.Body.String())
	}
}

func TestWebLogoutParseFormError(t *testing.T) {
	router, store, _ := newTestWeb(t)
	req := authenticatedRequest(t, store, http.MethodPost, "/logout", "%zz")
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status=%d", rr.Code)
	}
}

func TestWebUpdatePredefinedNoScriptContent(t *testing.T) {
	router, store, deps := newTestWeb(t)
	job := &models.Job{
		Name: "predef-noscript", CronExpr: "0 0 0 * * *", RunnerType: models.RunnerTypeShell,
		PredefinedJobID: "docker_cleanup", Command: "/app/scripts/docker-cleanup.sh",
		EnvVars: "{}", Status: models.JobStatusEnabled,
	}
	if err := deps.DB.CreateJob(job); err != nil {
		t.Fatal(err)
	}

	form := url.Values{}
	form.Set("predefined_job_id", "docker_cleanup")
	form.Set("name", "predef-noscript")
	form.Set("cron_expr", "0 0 4 * * *")
	form.Set("runner_type", string(models.RunnerTypeShell))
	form.Set("status", string(models.JobStatusEnabled))

	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, authenticatedRequest(t, store, http.MethodPost, fmt.Sprintf("/jobs/%d/edit", job.ID), form.Encode()))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "Script content is required") {
		t.Fatalf("body missing empty-script error: %s", rr.Body.String())
	}

	updated, _ := deps.DB.GetJob(job.ID)
	if updated == nil {
		t.Fatal("job not found")
	}
	if updated.CronExpr != "0 0 0 * * *" || updated.Command != "/app/scripts/docker-cleanup.sh" {
		t.Fatalf("job changed: cron=%q command=%q, want unchanged", updated.CronExpr, updated.Command)
	}
}

func TestWebUpdatePredefinedScriptSaveFails(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, []byte("not a dir"), 0600); err != nil {
		t.Fatal(err)
	}
	scriptsDir := filepath.Join(blocker, "scripts")

	router, store, deps, _ := newTestWebWithScriptsDirAt(t, scriptsDir)
	job := &models.Job{
		Name: "predef-savefail", CronExpr: "0 0 0 * * *", RunnerType: models.RunnerTypeShell,
		PredefinedJobID: "docker_cleanup", Command: "/app/scripts/docker-cleanup.sh",
		EnvVars: "{}", Status: models.JobStatusEnabled,
	}
	if err := deps.DB.CreateJob(job); err != nil {
		t.Fatal(err)
	}

	form := url.Values{}
	form.Set("predefined_job_id", "docker_cleanup")
	form.Set("name", "predef-savefail")
	form.Set("cron_expr", "0 0 5 * * *")
	form.Set("runner_type", string(models.RunnerTypeShell))
	form.Set("status", string(models.JobStatusEnabled))
	form.Set("script_content", "#!/bin/sh\necho x\n")

	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, authenticatedRequest(t, store, http.MethodPost, fmt.Sprintf("/jobs/%d/edit", job.ID), form.Encode()))
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	if !strings.Contains(body, "Failed to save script") {
		t.Fatalf("body missing save-error message: %s", body)
	}
	if !strings.Contains(body, "echo x") {
		t.Fatal("body does not keep the posted script on save failure")
	}

	updated, _ := deps.DB.GetJob(job.ID)
	if updated == nil {
		t.Fatal("job not found")
	}
	if updated.CronExpr != "0 0 0 * * *" || updated.Command != "/app/scripts/docker-cleanup.sh" {
		t.Fatalf("job changed after save failure: cron=%q command=%q, want unchanged", updated.CronExpr, updated.Command)
	}
	if _, err := os.Stat(scriptsDir); err == nil {
		t.Fatal("scripts dir should not have been created under a file")
	}
}

func TestWebCreatePredefinedScriptSaveFails(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, []byte("not a dir"), 0600); err != nil {
		t.Fatal(err)
	}
	scriptsDir := filepath.Join(blocker, "scripts")

	router, store, deps, _ := newTestWebWithScriptsDirAt(t, scriptsDir)

	form := url.Values{}
	form.Set("predefined_job_id", "docker_cleanup")
	form.Set("name", "create-savefail")
	form.Set("cron_expr", "0 0 6 * * *")
	form.Set("runner_type", string(models.RunnerTypeShell))
	form.Set("status", string(models.JobStatusEnabled))
	form.Set("script_content", "#!/bin/sh\necho create-x\n")

	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, authenticatedRequest(t, store, http.MethodPost, "/jobs/new", form.Encode()))
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	if !strings.Contains(body, "Failed to save script") {
		t.Fatalf("body missing save-error message: %s", body)
	}
	if !strings.Contains(body, "echo create-x") {
		t.Fatal("body does not keep the posted script on save failure")
	}
	jobs, err := deps.DB.ListJobs()
	if err != nil || len(jobs) != 0 {
		t.Fatalf("jobs=%d err=%v, want the created row deleted", len(jobs), err)
	}
	if _, err := os.Stat(scriptsDir); err == nil {
		t.Fatal("scripts dir should not have been created under a file")
	}
}

func TestWebCreateJobWithoutEnvVars(t *testing.T) {
	router, store, deps := newTestWeb(t)

	form := url.Values{}
	form.Set("name", "no-envvars")
	form.Set("cron_expr", "0 0 0 * * *")
	form.Set("command", "echo")
	form.Set("runner_type", string(models.RunnerTypeShell))
	form.Set("status", string(models.JobStatusEnabled))

	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, authenticatedRequest(t, store, http.MethodPost, "/jobs/new", form.Encode()))
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}

	jobs, _ := deps.DB.ListJobs()
	if len(jobs) != 1 {
		t.Fatalf("jobs=%d", len(jobs))
	}
	if jobs[0].EnvVars != "{}" {
		t.Fatalf("envvars=%q", jobs[0].EnvVars)
	}
}

func TestWebDeletePredefinedJobCommandMismatch(t *testing.T) {
	router, store, deps := newTestWeb(t)
	job := &models.Job{
		Name: "del-mismatch", CronExpr: "0 0 0 * * *", RunnerType: models.RunnerTypeShell,
		PredefinedJobID: "docker_cleanup", Command: "/somewhere/else/job_7_script.sh",
		EnvVars: "{}", Status: models.JobStatusEnabled,
	}
	if err := deps.DB.CreateJob(job); err != nil {
		t.Fatal(err)
	}

	// A real file at a non-matching path must survive the delete: deleteJob
	// only removes generated predefined scripts whose path matches one of
	// its known candidate locations.
	otherScript := filepath.Join(t.TempDir(), fmt.Sprintf("job_%d_script.sh", job.ID))
	if err := os.WriteFile(otherScript, []byte("keep me"), 0600); err != nil {
		t.Fatal(err)
	}
	job.Command = otherScript
	if err := deps.DB.UpdateJob(job); err != nil {
		t.Fatal(err)
	}

	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, authenticatedRequest(t, store, http.MethodPost, fmt.Sprintf("/jobs/%d/delete", job.ID), ""))
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("delete status=%d", rr.Code)
	}
	gone, _ := deps.DB.GetJob(job.ID)
	if gone != nil {
		t.Fatal("job still exists after delete")
	}
	data, err := os.ReadFile(otherScript)
	if err != nil {
		t.Fatalf("non-matching script file must survive delete: %v", err)
	}
	if string(data) != "keep me" {
		t.Fatalf("surviving script content=%q", data)
	}
}

func TestWebFleetCSRFAndParseFormErrors(t *testing.T) {
	router, store, _ := newTestWeb(t)

	cases := []struct {
		method, path, body string
		want               int
	}{
		{http.MethodPost, "/fleet", "name=X", http.StatusForbidden},
		{http.MethodPost, "/fleet/peers/1/delete", "", http.StatusForbidden},
		{http.MethodPost, "/fleet", "%zz", http.StatusBadRequest},
		{http.MethodPost, "/fleet/peers", "%zz", http.StatusBadRequest},
		{http.MethodPost, "/fleet/peers/1/delete", "%zz", http.StatusBadRequest},
	}
	for _, tc := range cases {
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, authenticatedRequest(t, store, tc.method, tc.path, tc.body))
		if rr.Code != tc.want {
			t.Fatalf("%s %s body=%q status=%d want=%d", tc.method, tc.path, tc.body, rr.Code, tc.want)
		}
	}
}

func TestWebFleetAddPeerSuccess(t *testing.T) {
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/fleet/handshake" && r.Method == http.MethodPost {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"node_id":"remote-node","name":"Remote"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(remote.Close)

	router, store, deps := newTestWeb(t)

	getReq := authenticatedRequest(t, store, http.MethodGet, "/fleet", "")
	pageRR := httptest.NewRecorder()
	router.ServeHTTP(pageRR, getReq)
	csrf := extractCSRFFromBody(t, pageRR.Body.String())

	form := url.Values{}
	form.Set("name", "Remote")
	form.Set("address", remote.URL)
	form.Set("peer_secret", "remote-secret")
	form.Set("csrf_token", csrf)
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, postWithCookies(t, getReq, "/fleet/peers", form.Encode()))
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("add peer status=%d body=%s", rr.Code, rr.Body.String())
	}
	if loc := rr.Header().Get("Location"); !strings.Contains(loc, "fleet_notice") {
		t.Fatalf("location=%q", loc)
	}

	peers, err := deps.DB.ListPeers()
	if err != nil || len(peers) != 1 {
		t.Fatalf("peers=%d err=%v", len(peers), err)
	}
	if peers[0].NodeID != "remote-node" {
		t.Fatalf("peer node=%q", peers[0].NodeID)
	}
}

func TestWebFleetAddPeerHandshakeFails(t *testing.T) {
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(remote.Close)

	router, store, _ := newTestWeb(t)

	getReq := authenticatedRequest(t, store, http.MethodGet, "/fleet", "")
	pageRR := httptest.NewRecorder()
	router.ServeHTTP(pageRR, getReq)
	csrf := extractCSRFFromBody(t, pageRR.Body.String())

	form := url.Values{}
	form.Set("name", "Bad")
	form.Set("address", remote.URL)
	form.Set("peer_secret", "secret")
	form.Set("csrf_token", csrf)
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, postWithCookies(t, getReq, "/fleet/peers", form.Encode()))
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("add peer status=%d", rr.Code)
	}
	if loc := rr.Header().Get("Location"); !strings.Contains(loc, "fleet_error") {
		t.Fatalf("location=%q", loc)
	}
}

func TestWebClosedDatabaseErrors(t *testing.T) {
	router, store, deps, _ := newTestWebWithScriptsDir(t)

	job := createTestJob(t, deps, "closed-db", models.JobStatusEnabled)
	if err := deps.DB.InsertNotification(0, "info", "hello"); err != nil {
		t.Fatal(err)
	}

	getReq := authenticatedRequest(t, store, http.MethodGet, "/fleet", "")
	pageRR := httptest.NewRecorder()
	router.ServeHTTP(pageRR, getReq)
	csrf := extractCSRFFromBody(t, pageRR.Body.String())

	if err := deps.DB.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	type reqCase struct {
		method, path, body string
		want               int
	}
	cases := []reqCase{
		{http.MethodGet, "/", "", http.StatusInternalServerError},
		{http.MethodGet, "/notifications", "", http.StatusInternalServerError},
		{http.MethodPost, "/notifications/read", "", http.StatusInternalServerError},
		{http.MethodGet, fmt.Sprintf("/jobs/%d", job.ID), "", http.StatusNotFound},
		{http.MethodGet, fmt.Sprintf("/jobs/%d/edit", job.ID), "", http.StatusNotFound},
		{http.MethodPost, fmt.Sprintf("/jobs/%d/edit", job.ID), "name=x", http.StatusNotFound},
		{http.MethodPost, fmt.Sprintf("/jobs/%d/run", job.ID), "", http.StatusNotFound},
		{http.MethodPost, fmt.Sprintf("/jobs/%d/toggle", job.ID), "", http.StatusNotFound},
		{http.MethodPost, fmt.Sprintf("/jobs/%d/delete", job.ID), "", http.StatusInternalServerError},
		{http.MethodPost, "/jobs/new", "name=x&cron_expr=0+0+0+*+*+*&command=echo&runner_type=shell&status=enabled", http.StatusInternalServerError},
		{http.MethodGet, "/executions/1/logs", "", http.StatusNotFound},
		{http.MethodGet, "/executions/1/logs/stream", "", http.StatusNotFound},
		{http.MethodGet, "/fleet", "", http.StatusInternalServerError},
		{http.MethodGet, "/fleet/status", "", http.StatusInternalServerError},
	}
	for _, tc := range cases {
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, authenticatedRequest(t, store, tc.method, tc.path, tc.body))
		if rr.Code != tc.want {
			t.Fatalf("%s %s status=%d want=%d body=%s", tc.method, tc.path, rr.Code, tc.want, rr.Body.String())
		}
	}

	form := url.Values{}
	form.Set("name", "Updated")
	form.Set("csrf_token", csrf)
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, postWithCookies(t, getReq, "/fleet", form.Encode()))
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("fleet update status=%d", rr.Code)
	}
	if loc := rr.Header().Get("Location"); !strings.Contains(loc, "error=") {
		t.Fatalf("fleet update location=%q", loc)
	}

	peerForm := url.Values{}
	peerForm.Set("name", "Peer")
	peerForm.Set("address", "http://peer.test")
	peerForm.Set("peer_secret", "secret")
	peerForm.Set("csrf_token", csrf)
	rr = httptest.NewRecorder()
	router.ServeHTTP(rr, postWithCookies(t, getReq, "/fleet/peers", peerForm.Encode()))
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("fleet add peer status=%d", rr.Code)
	}
	if loc := rr.Header().Get("Location"); !strings.Contains(loc, "fleet_error") {
		t.Fatalf("fleet add peer location=%q", loc)
	}

	delForm := url.Values{}
	delForm.Set("csrf_token", csrf)
	rr = httptest.NewRecorder()
	router.ServeHTTP(rr, postWithCookies(t, getReq, "/fleet/peers/1/delete", delForm.Encode()))
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("fleet delete peer status=%d", rr.Code)
	}
	if loc := rr.Header().Get("Location"); !strings.Contains(loc, "error=") {
		t.Fatalf("fleet delete peer location=%q", loc)
	}
}

func checkboxTag(t *testing.T, body, id string) string {
	t.Helper()
	i := strings.Index(body, `id="`+id+`"`)
	if i < 0 {
		t.Fatalf("%s not found in body", id)
	}
	start := strings.LastIndex(body[:i], "<input")
	end := strings.Index(body[i:], ">")
	if start < 0 || end < 0 {
		t.Fatalf("cannot locate %s input tag", id)
	}
	return body[start : i+end+1]
}

func TestWebCreateJobInvalidCronRejected(t *testing.T) {
	router, store, deps := newTestWeb(t)

	form := url.Values{}
	form.Set("name", "bad-cron")
	form.Set("cron_expr", "0 0 * * *")
	form.Set("command", "echo")
	form.Set("runner_type", string(models.RunnerTypeShell))
	form.Set("status", string(models.JobStatusEnabled))
	form.Set("script_content", "echo CUSTOM_SCRIPT_123")

	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, authenticatedRequest(t, store, http.MethodPost, "/jobs/new", form.Encode()))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	if !strings.Contains(body, "Invalid cron expression") {
		t.Fatalf("body missing error message: %s", body)
	}
	if !strings.Contains(body, `value="bad-cron"`) {
		t.Fatal("body does not keep the entered name")
	}
	if !strings.Contains(body, "echo CUSTOM_SCRIPT_123") {
		t.Fatal("body does not keep the posted script_content")
	}
	for _, id := range []string{"notify_web", "notify_on_failure"} {
		if tag := checkboxTag(t, body, id); strings.Contains(tag, "checked") {
			t.Fatalf("%s re-checked on create error: %s", id, tag)
		}
	}
	jobs, err := deps.DB.ListJobs()
	if err != nil || len(jobs) != 0 {
		t.Fatalf("jobs=%d err=%v, want none created", len(jobs), err)
	}
}

func TestWebUpdateJobInvalidCronRejected(t *testing.T) {
	router, store, deps := newTestWeb(t)
	job := createTestJob(t, deps, "upd-bad-cron", models.JobStatusEnabled)

	form := url.Values{}
	form.Set("name", "upd-bad-cron")
	form.Set("cron_expr", "not a cron")
	form.Set("command", "echo")
	form.Set("runner_type", string(models.RunnerTypeShell))
	form.Set("status", string(models.JobStatusEnabled))
	form.Set("script_content", "echo UPDATED_SCRIPT_456")

	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, authenticatedRequest(t, store, http.MethodPost, fmt.Sprintf("/jobs/%d/edit", job.ID), form.Encode()))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "Invalid cron expression") {
		t.Fatalf("body missing error message: %s", rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "echo UPDATED_SCRIPT_456") {
		t.Fatal("body does not keep the posted script_content on update error")
	}
	updated, err := deps.DB.GetJob(job.ID)
	if err != nil || updated == nil {
		t.Fatalf("get job: %v", err)
	}
	if updated.CronExpr != "0 0 0 * * *" {
		t.Fatalf("cron_expr=%q, want unchanged %q", updated.CronExpr, "0 0 0 * * *")
	}
}

func TestWebCreateJobValidCronStillWorks(t *testing.T) {
	router, store, deps := newTestWeb(t)

	form := url.Values{}
	form.Set("name", "valid-cron")
	form.Set("cron_expr", "0 0 0 * * *")
	form.Set("command", "echo")
	form.Set("runner_type", string(models.RunnerTypeShell))
	form.Set("status", string(models.JobStatusEnabled))

	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, authenticatedRequest(t, store, http.MethodPost, "/jobs/new", form.Encode()))
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	jobs, err := deps.DB.ListJobs()
	if err != nil || len(jobs) != 1 {
		t.Fatalf("jobs=%d err=%v, want 1 created", len(jobs), err)
	}
}
func textareaContent(t *testing.T, body, id string) string {
	t.Helper()
	marker := `<textarea id="` + id + `"`
	start := strings.Index(body, marker)
	if start < 0 {
		t.Fatalf("%s not found in body", id)
	}
	open := strings.Index(body[start:], ">")
	if open < 0 {
		t.Fatalf("cannot find end of %s open tag", id)
	}
	contentStart := start + open + 1
	end := strings.Index(body[contentStart:], "</textarea>")
	if end < 0 {
		t.Fatalf("cannot find close of %s", id)
	}
	return body[contentStart : contentStart+end]
}

func TestWebEditJobMissingScriptShowsWarning(t *testing.T) {
	router, store, deps := newTestWeb(t)
	missing := filepath.Join(t.TempDir(), "missing-script.sh")
	job := &models.Job{
		Name: "missing-script", CronExpr: "0 0 0 * * *", RunnerType: models.RunnerTypeShell,
		PredefinedJobID: "docker_cleanup", Command: missing,
		EnvVars: "{}", Status: models.JobStatusEnabled,
	}
	if err := deps.DB.CreateJob(job); err != nil {
		t.Fatal(err)
	}

	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, authenticatedRequest(t, store, http.MethodGet, fmt.Sprintf("/jobs/%d/edit", job.ID), ""))
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d", rr.Code)
	}
	body := rr.Body.String()
	if !strings.Contains(body, "Script file "+missing+" not found") {
		t.Fatalf("body missing missing-script warning")
	}
	if got := textareaContent(t, body, "script_content"); got != "" {
		t.Fatalf("script_content pre-filled with %q, want empty (no silent default)", got)
	}
	if !strings.Contains(body, "window.scriptNoAutoFill = true") {
		t.Fatal("body does not suppress the implicit default-script fill")
	}
	if !strings.Contains(body, `onclick="loadDefaultScript()"`) || !strings.Contains(body, "window.loadDefaultScript = function") {
		t.Fatal("body missing the explicit Load default script action")
	}
}

func TestWebEditJobExistingScriptShownAsIs(t *testing.T) {
	router, store, deps := newTestWeb(t)
	scriptPath := filepath.Join(t.TempDir(), "stored-script.sh")
	content := "#!/bin/sh\n# my custom line\necho keep-me\n"
	if err := os.WriteFile(scriptPath, []byte(content), 0700); err != nil {
		t.Fatal(err)
	}
	job := &models.Job{
		Name: "stored-script", CronExpr: "0 0 0 * * *", RunnerType: models.RunnerTypeShell,
		PredefinedJobID: "docker_cleanup", Command: scriptPath,
		EnvVars: "{}", Status: models.JobStatusEnabled,
	}
	if err := deps.DB.CreateJob(job); err != nil {
		t.Fatal(err)
	}

	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, authenticatedRequest(t, store, http.MethodGet, fmt.Sprintf("/jobs/%d/edit", job.ID), ""))
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d", rr.Code)
	}
	body := rr.Body.String()
	if strings.Contains(body, "not found. Paste your script") {
		t.Fatal("body shows the missing-script warning although the file exists")
	}
	if !strings.Contains(body, "window.scriptNoAutoFill = false") {
		t.Fatal("body should allow normal auto-fill behavior when the script exists")
	}
	if got := textareaContent(t, body, "script_content"); got != content {
		t.Fatalf("script_content=%q, want %q", got, content)
	}
}

func TestWebSaveEmptyScriptRejected(t *testing.T) {
	router, store, deps, scriptsDir := newTestWebWithScriptsDir(t)
	job := &models.Job{
		Name: "empty-script", CronExpr: "0 0 0 * * *", RunnerType: models.RunnerTypeShell,
		PredefinedJobID: "docker_cleanup", Command: "/app/scripts/docker-cleanup.sh",
		EnvVars: "{}", Status: models.JobStatusEnabled,
	}
	if err := deps.DB.CreateJob(job); err != nil {
		t.Fatal(err)
	}

	base := url.Values{}
	base.Set("predefined_job_id", "docker_cleanup")
	base.Set("name", "empty-script")
	base.Set("cron_expr", "0 0 0 * * *")
	base.Set("runner_type", string(models.RunnerTypeShell))
	base.Set("status", string(models.JobStatusEnabled))

	empty := url.Values{}
	for k, v := range base {
		empty[k] = v
	}
	whitespace := url.Values{}
	for k, v := range base {
		whitespace[k] = v
	}
	whitespace.Set("script_content", "   ")

	for _, form := range []url.Values{empty, whitespace} {
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, authenticatedRequest(t, store, http.MethodPost, fmt.Sprintf("/jobs/%d/edit", job.ID), form.Encode()))
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("update empty/whitespace script status=%d body=%s", rr.Code, rr.Body.String())
		}
		if !strings.Contains(rr.Body.String(), "Script content is required") {
			t.Fatalf("body missing empty-script error: %s", rr.Body.String())
		}
	}

	updated, _ := deps.DB.GetJob(job.ID)
	if updated == nil || updated.CronExpr != "0 0 0 * * *" || updated.Command != "/app/scripts/docker-cleanup.sh" {
		t.Fatalf("job changed: %+v", updated)
	}
	if _, err := os.Stat(filepath.Join(scriptsDir, fmt.Sprintf("job_%d_script.sh", job.ID))); !os.IsNotExist(err) {
		t.Fatalf("script file written despite empty script: %v", err)
	}

	// create with an empty script must also be rejected, without creating a job
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, authenticatedRequest(t, store, http.MethodPost, "/jobs/new", empty.Encode()))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("create empty script status=%d body=%s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "Script content is required") {
		t.Fatalf("body missing empty-script error: %s", rr.Body.String())
	}
	jobs, err := deps.DB.ListJobs()
	if err != nil || len(jobs) != 1 {
		t.Fatalf("jobs=%d err=%v, want only the pre-existing job", len(jobs), err)
	}
}
