package api_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/mux"

	"github.com/hermes-scheduler/hermes/internal/api"
	"github.com/hermes-scheduler/hermes/internal/auth"
	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/database"
	"github.com/hermes-scheduler/hermes/internal/models"
	"github.com/hermes-scheduler/hermes/internal/scheduler"
	"github.com/hermes-scheduler/hermes/internal/testutil"
)

// newBackupPlansTestRouter mounts the plans endpoints without auth,
// like the destinations test router.
func newBackupPlansTestRouter(t *testing.T, db *database.DB, svc *backup.Service, sched *scheduler.Scheduler) *mux.Router {
	t.Helper()
	root := mux.NewRouter()
	api.RegisterBackupPlanRoutes(root, db, svc, sched)
	return root
}

// newBackupPlansTestStack builds the wiring main.go uses: a db, a
// backup service that can run plans (fake restic binary, staging and
// log dirs under the temp dir) and a started scheduler with the
// service as its backup runner.
func newBackupPlansTestStack(t *testing.T, bin string) (*mux.Router, *database.DB, *backup.Service, *scheduler.Scheduler) {
	t.Helper()
	db, _, sched, _ := testutil.TestStack(t)
	sealer, err := backup.NewSealer(backupAPIKey)
	if err != nil {
		t.Fatalf("NewSealer: %v", err)
	}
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
	return newBackupPlansTestRouter(t, db, svc, sched), db, svc, sched
}

// seedPlanDestination creates a local destination with a sealed
// password, so a run started against it can open its repository.
func seedPlanDestination(t *testing.T, db *database.DB, sealer *backup.Sealer) *models.BackupDestination {
	t.Helper()
	sealed, err := sealer.Seal(backupAPIPassword)
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	d := &models.BackupDestination{
		Name:           "plan-dest",
		Type:           backup.DestinationTypeLocal,
		Location:       t.TempDir(),
		SealedPassword: sealed,
	}
	if err := db.CreateBackupDestination(d); err != nil {
		t.Fatalf("CreateBackupDestination: %v", err)
	}
	return d
}

func backupPlanInput(destID int64) models.BackupPlan {
	return models.BackupPlan{
		Name:          "nightly",
		DestinationID: destID,
		Sources:       []string{"/srv/data"},
		CronExpr:      "0 30 4 * * *",
	}
}

// createBackupPlan seeds a destination and creates a plan through the
// API, returning the created plan's response body.
func createBackupPlan(t *testing.T, root *mux.Router, db *database.DB, sealer *backup.Sealer) map[string]interface{} {
	t.Helper()
	dest := seedPlanDestination(t, db, sealer)
	rr := httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodPost, "/backups/plans", backupPlanInput(dest.ID)))
	if rr.Code != http.StatusCreated {
		t.Fatalf("create plan status=%d body=%s", rr.Code, rr.Body.String())
	}
	assertNoBackupSecrets(t, rr.Body.String())
	return decodeBackupMap(t, rr)
}

func planIDOf(t *testing.T, plan map[string]interface{}) int64 {
	t.Helper()
	id, ok := plan["id"].(float64)
	if !ok {
		t.Fatalf("plan has no id: %v", plan)
	}
	return int64(id)
}

// waitForBackupRun waits until the plan's newest run has left the
// running state and returns it.
func waitForBackupRun(t *testing.T, db *database.DB, planID int64) models.BackupRun {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		runs, err := db.ListBackupRuns(planID, 1)
		if err != nil {
			t.Fatalf("ListBackupRuns: %v", err)
		}
		if len(runs) > 0 && runs[0].Status != models.BackupRunStatusRunning {
			return runs[0]
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("no finished backup run appeared")
	return models.BackupRun{}
}

func TestBackupPlanCRUD(t *testing.T) {
	root, db, _, _ := newBackupPlansTestStack(t, writeBackupFakeRestic(t, "exit 0"))
	sealer, err := backup.NewSealer(backupAPIKey)
	if err != nil {
		t.Fatal(err)
	}
	dest := seedPlanDestination(t, db, sealer)

	in := backupPlanInput(dest.ID)
	in.ExcludePresets = []string{"logs"}
	in.WindowStart = "01:00"
	in.WindowEnd = "05:00"
	in.Retention = models.BackupRetention{KeepLast: 7, KeepDaily: 7, KeepWeekly: 4}
	rr := httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodPost, "/backups/plans", in))
	if rr.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", rr.Code, rr.Body.String())
	}
	assertNoBackupSecrets(t, rr.Body.String())
	created := decodeBackupMap(t, rr)
	if created["name"] != "nightly" || created["destination_id"] != float64(dest.ID) {
		t.Fatalf("created=%v", created)
	}
	if sources, _ := created["sources"].([]interface{}); len(sources) != 1 || sources[0] != "/srv/data" {
		t.Fatalf("created sources=%v", created["sources"])
	}
	if created["enabled"] != false {
		t.Fatalf("a plan created without enabled must stay disabled: %v", created)
	}
	id := planIDOf(t, created)

	rr = httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodGet, "/backups/plans", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("list status=%d body=%s", rr.Code, rr.Body.String())
	}
	var listed []interface{}
	if err := json.NewDecoder(rr.Body).Decode(&listed); err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 {
		t.Fatalf("listed=%v", listed)
	}

	path := fmt.Sprintf("/backups/plans/%d", id)
	rr = httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodGet, path, nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("get status=%d body=%s", rr.Code, rr.Body.String())
	}
	createdAt := decodeBackupMap(t, rr)["created_at"]

	update := backupPlanInput(dest.ID)
	update.Name = "renamed"
	update.Sources = []string{"/srv/data", "/srv/data", "/srv/other"}
	rr = httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodPut, path, update))
	if rr.Code != http.StatusOK {
		t.Fatalf("update status=%d body=%s", rr.Code, rr.Body.String())
	}
	updated := decodeBackupMap(t, rr)
	if updated["name"] != "renamed" {
		t.Fatalf("updated=%v", updated)
	}
	// Duplicate sources are dropped by the validation the API runs.
	if sources, _ := updated["sources"].([]interface{}); len(sources) != 2 {
		t.Fatalf("deduplicated sources=%v", updated["sources"])
	}
	if updated["created_at"] != createdAt {
		t.Fatalf("created_at changed on update: %v != %v", updated["created_at"], createdAt)
	}

	rr = httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodDelete, path, nil))
	if rr.Code != http.StatusNoContent {
		t.Fatalf("delete status=%d body=%s", rr.Code, rr.Body.String())
	}
	rr = httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodGet, path, nil))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("get after delete status=%d", rr.Code)
	}
}

func TestBackupPlanValidation(t *testing.T) {
	root, db, _, _ := newBackupPlansTestStack(t, writeBackupFakeRestic(t, "exit 0"))
	sealer, err := backup.NewSealer(backupAPIKey)
	if err != nil {
		t.Fatal(err)
	}
	dest := seedPlanDestination(t, db, sealer)

	bad := func(mutate func(p *models.BackupPlan)) models.BackupPlan {
		p := backupPlanInput(dest.ID)
		mutate(&p)
		return p
	}
	cases := []struct {
		name string
		body interface{}
	}{
		{"missing name", bad(func(p *models.BackupPlan) { p.Name = "  " })},
		{"no sources", bad(func(p *models.BackupPlan) { p.Sources = nil })},
		{"relative source", bad(func(p *models.BackupPlan) { p.Sources = []string{"data"} })},
		{"source with newline", bad(func(p *models.BackupPlan) { p.Sources = []string{"/srv\n/data"} })},
		{"blank exclude", bad(func(p *models.BackupPlan) { p.Excludes = []string{" "} })},
		{"bad cron", bad(func(p *models.BackupPlan) { p.CronExpr = "not a cron" })},
		{"half window", bad(func(p *models.BackupPlan) { p.WindowStart = "01:00" })},
		{"bad window bound", bad(func(p *models.BackupPlan) { p.WindowStart = "25:00"; p.WindowEnd = "23:00" })},
		{"negative bandwidth", bad(func(p *models.BackupPlan) { p.BandwidthUpKbps = -1 })},
		{"negative retention", bad(func(p *models.BackupPlan) { p.Retention.KeepLast = -1 })},
		{"unknown pre-step type", bad(func(p *models.BackupPlan) {
			p.PreSteps = []models.BackupPreStep{{Type: "pgdump", Container: "db", OutputFile: "dump.sql"}}
		})},
		{"duplicate pre-step output", bad(func(p *models.BackupPlan) {
			p.PreSteps = []models.BackupPreStep{
				{Type: models.PreStepTypeMySQL, Container: "db", OutputFile: "dump.sql"},
				{Type: models.PreStepTypeMongoDump, Container: "mongo", OutputFile: "dump.sql"},
			}
		})},
		{"unknown exclude preset", bad(func(p *models.BackupPlan) { p.ExcludePresets = []string{"nope"} })},
		{"missing destination", backupPlanInput(999)},
		{"malformed json", `{"name":`},
		{"unknown field", `{"name":"x","bogus":1}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rr := httptest.NewRecorder()
			root.ServeHTTP(rr, backupRequest(t, http.MethodPost, "/backups/plans", tc.body))
			if rr.Code != http.StatusBadRequest {
				t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
			}
			if msg := decodeBackupMap(t, rr)["error"]; msg == nil || msg == "" {
				t.Fatalf("no error message in body: %s", rr.Body.String())
			}
		})
	}
}

func TestBackupPlanDuplicateName(t *testing.T) {
	root, db, _, _ := newBackupPlansTestStack(t, writeBackupFakeRestic(t, "exit 0"))
	sealer, err := backup.NewSealer(backupAPIKey)
	if err != nil {
		t.Fatal(err)
	}
	dest := seedPlanDestination(t, db, sealer)

	rr := httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodPost, "/backups/plans", backupPlanInput(dest.ID)))
	if rr.Code != http.StatusCreated {
		t.Fatalf("first create status=%d body=%s", rr.Code, rr.Body.String())
	}

	rr = httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodPost, "/backups/plans", backupPlanInput(dest.ID)))
	if rr.Code != http.StatusConflict {
		t.Fatalf("duplicate create status=%d body=%s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "error") {
		t.Fatalf("duplicate create body=%s", rr.Body.String())
	}

	other := backupPlanInput(dest.ID)
	other.Name = "other"
	rr = httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodPost, "/backups/plans", other))
	if rr.Code != http.StatusCreated {
		t.Fatalf("second create status=%d body=%s", rr.Code, rr.Body.String())
	}
	otherID := planIDOf(t, decodeBackupMap(t, rr))

	rr = httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodPut, fmt.Sprintf("/backups/plans/%d", otherID), backupPlanInput(dest.ID)))
	if rr.Code != http.StatusConflict {
		t.Fatalf("duplicate rename status=%d body=%s", rr.Code, rr.Body.String())
	}
	rr = httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodGet, fmt.Sprintf("/backups/plans/%d", otherID), nil))
	if name := decodeBackupMap(t, rr)["name"]; name != "other" {
		t.Fatalf("name after rejected rename = %v, want other", name)
	}
}

func TestBackupPlanNotFound(t *testing.T) {
	root, _, _, _ := newBackupPlansTestStack(t, writeBackupFakeRestic(t, "exit 0"))

	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		rr := httptest.NewRecorder()
		root.ServeHTTP(rr, backupRequest(t, method, "/backups/plans/999", backupPlanInput(1)))
		if rr.Code != http.StatusNotFound {
			t.Fatalf("%s status=%d body=%s", method, rr.Code, rr.Body.String())
		}
	}
	for _, path := range []string{"/backups/plans/999/run", "/backups/plans/999/runs", "/backups/runs/999"} {
		method := http.MethodGet
		if path == "/backups/plans/999/run" {
			method = http.MethodPost
		}
		rr := httptest.NewRecorder()
		root.ServeHTTP(rr, backupRequest(t, method, path, nil))
		if rr.Code != http.StatusNotFound {
			t.Fatalf("%s %s status=%d body=%s", method, path, rr.Code, rr.Body.String())
		}
	}
	for _, path := range []string{"/backups/plans/not-a-number", "/backups/runs/not-a-number"} {
		rr := httptest.NewRecorder()
		root.ServeHTTP(rr, backupRequest(t, http.MethodGet, path, nil))
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("GET %s status=%d body=%s", path, rr.Code, rr.Body.String())
		}
	}
}

func TestBackupPlanRunNow(t *testing.T) {
	root, db, _, _ := newBackupPlansTestStack(t, writeBackupFakeRestic(t, "exit 0"))
	plan := createBackupPlan(t, root, db, mustSealer(t))
	id := planIDOf(t, plan)

	rr := httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodPost, fmt.Sprintf("/backups/plans/%d/run", id), nil))
	if rr.Code != http.StatusAccepted {
		t.Fatalf("run status=%d body=%s", rr.Code, rr.Body.String())
	}
	if status := decodeBackupMap(t, rr)["status"]; status != "started" {
		t.Fatalf("run resp=%v", decodeBackupMap(t, rr))
	}

	run := waitForBackupRun(t, db, id)
	if run.Status != models.BackupRunStatusOK {
		t.Fatalf("run status=%s error=%q", run.Status, run.Error)
	}

	rr = httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodGet, fmt.Sprintf("/backups/plans/%d/runs", id), nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("runs status=%d body=%s", rr.Code, rr.Body.String())
	}
	assertNoBackupSecrets(t, rr.Body.String())
	var runs []models.BackupRun
	if err := json.NewDecoder(rr.Body).Decode(&runs); err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 || runs[0].ID != run.ID {
		t.Fatalf("runs=%v want run %d", runs, run.ID)
	}

	rr = httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodGet, fmt.Sprintf("/backups/runs/%d", run.ID), nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("get run status=%d body=%s", rr.Code, rr.Body.String())
	}
	assertNoBackupSecrets(t, rr.Body.String())
	resp := decodeBackupMap(t, rr)
	if resp["status"] != string(models.BackupRunStatusOK) || resp["plan_id"] != float64(id) {
		t.Fatalf("run resp=%v", resp)
	}
	tail, _ := resp["log_tail"].(string)
	if !strings.Contains(tail, "started") || !strings.Contains(tail, "run ok") {
		t.Fatalf("log tail lacks run lines: %q", tail)
	}
	if resp["log_truncated"] != false {
		t.Fatalf("short log must not be truncated: %v", resp)
	}
}

func TestBackupPlanRunNowFailed(t *testing.T) {
	root, db, _, _ := newBackupPlansTestStack(t, writeBackupFakeRestic(t, "echo 'Fatal: repository broken' >&2\nexit 1"))
	plan := createBackupPlan(t, root, db, mustSealer(t))
	id := planIDOf(t, plan)

	rr := httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodPost, fmt.Sprintf("/backups/plans/%d/run", id), nil))
	if rr.Code != http.StatusAccepted {
		t.Fatalf("run status=%d body=%s", rr.Code, rr.Body.String())
	}
	run := waitForBackupRun(t, db, id)
	if run.Status != models.BackupRunStatusFailed {
		t.Fatalf("run status=%s error=%q", run.Status, run.Error)
	}
	if run.Error == "" {
		t.Fatal("failed run has no error message")
	}

	rr = httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodGet, fmt.Sprintf("/backups/runs/%d", run.ID), nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("get run status=%d body=%s", rr.Code, rr.Body.String())
	}
	assertNoBackupSecrets(t, rr.Body.String())
	resp := decodeBackupMap(t, rr)
	if resp["status"] != string(models.BackupRunStatusFailed) {
		t.Fatalf("run resp=%v", resp)
	}
	if tail, _ := resp["log_tail"].(string); !strings.Contains(tail, "run failed") {
		t.Fatalf("log tail lacks the failure: %q", tail)
	}
}

func TestBackupPlanRunsLimit(t *testing.T) {
	root, db, _, _ := newBackupPlansTestStack(t, writeBackupFakeRestic(t, "exit 0"))
	plan := createBackupPlan(t, root, db, mustSealer(t))
	id := planIDOf(t, plan)
	for i := 0; i < 3; i++ {
		run := &models.BackupRun{PlanID: id, StartedAt: time.Now().UTC(), Status: models.BackupRunStatusOK}
		if err := db.CreateBackupRun(run); err != nil {
			t.Fatal(err)
		}
	}

	cases := []struct {
		query string
		want  int
	}{
		{"", 50},
		{"?limit=2", 2},
		{"?limit=0", 50},
		{"?limit=-1", 50},
		{"?limit=abc", 50},
		{"?limit=999", 50},
	}
	for _, tc := range cases {
		rr := httptest.NewRecorder()
		root.ServeHTTP(rr, backupRequest(t, http.MethodGet, fmt.Sprintf("/backups/plans/%d/runs%s", id, tc.query), nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("%q status=%d body=%s", tc.query, rr.Code, rr.Body.String())
		}
		var runs []interface{}
		if err := json.NewDecoder(rr.Body).Decode(&runs); err != nil {
			t.Fatal(err)
		}
		// The default limit is 50 and there are only three runs, so
		// every default case returns all three; ?limit=2 caps at two.
		want := tc.want
		if want > 3 {
			want = 3
		}
		if len(runs) != want {
			t.Fatalf("%q returned %d runs, want %d", tc.query, len(runs), want)
		}
	}

	// Newest first.
	rr := httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodGet, fmt.Sprintf("/backups/plans/%d/runs", id), nil))
	var runs []models.BackupRun
	if err := json.NewDecoder(rr.Body).Decode(&runs); err != nil {
		t.Fatal(err)
	}
	if len(runs) != 3 || runs[0].ID <= runs[1].ID || runs[1].ID <= runs[2].ID {
		t.Fatalf("runs not newest first: %v", runs)
	}
}

func TestBackupPlanRunLogTailBounded(t *testing.T) {
	root, db, _, _ := newBackupPlansTestStack(t, writeBackupFakeRestic(t, "exit 0"))
	plan := createBackupPlan(t, root, db, mustSealer(t))
	id := planIDOf(t, plan)
	run := &models.BackupRun{PlanID: id, StartedAt: time.Now().UTC(), Status: models.BackupRunStatusOK}
	if err := db.CreateBackupRun(run); err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("/backups/runs/%d", run.ID)
	const tailLimit = 64 << 10

	dir := t.TempDir()
	small := filepath.Join(dir, "small.log")
	if err := os.WriteFile(small, []byte("line1\nline2\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := db.SetBackupRunLogPath(run.ID, small); err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodGet, path, nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("small log status=%d body=%s", rr.Code, rr.Body.String())
	}
	resp := decodeBackupMap(t, rr)
	if resp["log_tail"] != "line1\nline2\n" || resp["log_truncated"] != false {
		t.Fatalf("small log resp=%v", resp)
	}

	large := filepath.Join(dir, "large.log")
	if err := os.WriteFile(large, []byte(strings.Repeat("a", tailLimit+100)), 0600); err != nil {
		t.Fatal(err)
	}
	if err := db.SetBackupRunLogPath(run.ID, large); err != nil {
		t.Fatal(err)
	}
	rr = httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodGet, path, nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("large log status=%d body=%s", rr.Code, rr.Body.String())
	}
	resp = decodeBackupMap(t, rr)
	tail, _ := resp["log_tail"].(string)
	if len(tail) != tailLimit || resp["log_truncated"] != true {
		t.Fatalf("large log tail len=%d truncated=%v", len(tail), resp["log_truncated"])
	}

	// A skipped run has no log file at all.
	if err := db.SetBackupRunLogPath(run.ID, ""); err != nil {
		t.Fatal(err)
	}
	rr = httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodGet, path, nil))
	resp = decodeBackupMap(t, rr)
	if resp["log_tail"] != "" || resp["log_truncated"] != false {
		t.Fatalf("skipped run resp=%v", resp)
	}

	// A log file that is gone yields an empty tail, not an error.
	if err := db.SetBackupRunLogPath(run.ID, filepath.Join(dir, "gone.log")); err != nil {
		t.Fatal(err)
	}
	rr = httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodGet, path, nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("missing log status=%d body=%s", rr.Code, rr.Body.String())
	}
	resp = decodeBackupMap(t, rr)
	if resp["log_tail"] != "" || resp["log_truncated"] != false {
		t.Fatalf("missing log resp=%v", resp)
	}
}

func TestBackupPlanPresets(t *testing.T) {
	root, _, _, _ := newBackupPlansTestStack(t, writeBackupFakeRestic(t, "exit 0"))
	rr := httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodGet, "/backups/presets", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("presets status=%d body=%s", rr.Code, rr.Body.String())
	}
	var presets map[string][]string
	if err := json.NewDecoder(rr.Body).Decode(&presets); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".git-objects", "caches", "docker-overlay", "logs", "lost+found", "node_modules", "thumbnails", "tmp"} {
		patterns, ok := presets[name]
		if !ok || len(patterns) == 0 {
			t.Fatalf("preset %q missing or empty: %v", name, presets)
		}
	}
}

func TestBackupPlanScheduleReRegisters(t *testing.T) {
	root, db, _, sched := newBackupPlansTestStack(t, writeBackupFakeRestic(t, "exit 0"))
	sealer, err := backup.NewSealer(backupAPIKey)
	if err != nil {
		t.Fatal(err)
	}
	dest := seedPlanDestination(t, db, sealer)
	// A yearly schedule: it must not fire during the test, and its
	// next run is far enough away to be recognisable.
	in := backupPlanInput(dest.ID)
	in.CronExpr = "0 0 0 1 1 *"
	in.Enabled = true

	rr := httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodPost, "/backups/plans", in))
	if rr.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", rr.Code, rr.Body.String())
	}
	id := planIDOf(t, decodeBackupMap(t, rr))
	if next := sched.NextBackupRun(id); next == nil {
		t.Fatal("an enabled plan created through the API was not scheduled")
	}

	in.Enabled = false
	rr = httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodPut, fmt.Sprintf("/backups/plans/%d", id), in))
	if rr.Code != http.StatusOK {
		t.Fatalf("disable status=%d body=%s", rr.Code, rr.Body.String())
	}
	if next := sched.NextBackupRun(id); next != nil {
		t.Fatalf("a disabled plan kept its schedule (%v)", next)
	}

	in.Enabled = true
	rr = httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodPut, fmt.Sprintf("/backups/plans/%d", id), in))
	if rr.Code != http.StatusOK {
		t.Fatalf("re-enable status=%d body=%s", rr.Code, rr.Body.String())
	}
	if next := sched.NextBackupRun(id); next == nil {
		t.Fatal("a re-enabled plan was not scheduled again")
	}

	rr = httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodDelete, fmt.Sprintf("/backups/plans/%d", id), nil))
	if rr.Code != http.StatusNoContent {
		t.Fatalf("delete status=%d body=%s", rr.Code, rr.Body.String())
	}
	if next := sched.NextBackupRun(id); next != nil {
		t.Fatalf("a deleted plan kept its schedule (%v)", next)
	}
}

func TestBackupPlanScheduleFailureDoesNotFailCreate(t *testing.T) {
	// A scheduler without a backup runner cannot schedule an enabled
	// plan; the plan must still be created, like a job whose schedule
	// fails, and the failure is only logged.
	db, _, sched, _ := testutil.TestStack(t)
	if err := sched.Start(); err != nil {
		t.Fatalf("scheduler Start: %v", err)
	}
	t.Cleanup(func() { sched.Stop() })
	sealer, err := backup.NewSealer(backupAPIKey)
	if err != nil {
		t.Fatal(err)
	}
	svc := backup.NewService(db, sealer, backup.Restic{})
	root := newBackupPlansTestRouter(t, db, svc, sched)

	in := backupPlanInput(seedPlanDestination(t, db, sealer).ID)
	in.Enabled = true
	rr := httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodPost, "/backups/plans", in))
	if rr.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", rr.Code, rr.Body.String())
	}
	if next := sched.NextBackupRun(planIDOf(t, decodeBackupMap(t, rr))); next != nil {
		t.Fatalf("plan scheduled without a runner (%v)", next)
	}
}

func TestBackupPlanRunDisabled(t *testing.T) {
	root, db, _, _ := newBackupPlansTestStack(t, writeBackupFakeRestic(t, "exit 0"))
	plan := createBackupPlan(t, root, db, mustSealer(t))
	id := planIDOf(t, plan)

	disabled := backup.NewServiceWithRuns(db, nil, backup.Restic{}, t.TempDir(), t.TempDir(), backup.PreStepExecutor{})
	disabledRoot := newBackupPlansTestRouter(t, db, disabled, nil)

	rr := httptest.NewRecorder()
	disabledRoot.ServeHTTP(rr, backupRequest(t, http.MethodPost, fmt.Sprintf("/backups/plans/%d/run", id), nil))
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("run status=%d body=%s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "disabled") {
		t.Fatalf("run body lacks a clear message: %s", rr.Body.String())
	}

	// Reads keep working while backups are disabled.
	for _, path := range []string{"/backups/plans", "/backups/presets", fmt.Sprintf("/backups/plans/%d/runs", id)} {
		rr = httptest.NewRecorder()
		disabledRoot.ServeHTTP(rr, backupRequest(t, http.MethodGet, path, nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", path, rr.Code, rr.Body.String())
		}
	}
}

func TestBackupPlanRoutesRequireAuth(t *testing.T) {
	root, _, _, _ := newBackupPlansTestStack(t, writeBackupFakeRestic(t, "exit 0"))
	secured := auth.BasicAuthMiddleware(testutil.TestAuthConfig())(root)

	rr := httptest.NewRecorder()
	secured.ServeHTTP(rr, backupRequest(t, http.MethodGet, "/backups/plans", nil))
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("no credentials status=%d", rr.Code)
	}

	req := backupRequest(t, http.MethodGet, "/backups/plans", nil)
	req.SetBasicAuth("admin", "wrong")
	rr = httptest.NewRecorder()
	secured.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("wrong credentials status=%d", rr.Code)
	}

	req = backupRequest(t, http.MethodGet, "/backups/plans", nil)
	req.SetBasicAuth("admin", "secret")
	rr = httptest.NewRecorder()
	secured.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("valid credentials status=%d body=%s", rr.Code, rr.Body.String())
	}
}

func TestBackupPlanDatabaseErrors(t *testing.T) {
	root, db, _, _ := newBackupPlansTestStack(t, writeBackupFakeRestic(t, "exit 0"))
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	rr := httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodGet, "/backups/plans", nil))
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("list status=%d body=%s", rr.Code, rr.Body.String())
	}

	rr = httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodPost, "/backups/plans", backupPlanInput(1)))
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("create status=%d body=%s", rr.Code, rr.Body.String())
	}

	rr = httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodGet, "/backups/runs/1", nil))
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("get run status=%d body=%s", rr.Code, rr.Body.String())
	}
}

func mustSealer(t *testing.T) *backup.Sealer {
	t.Helper()
	sealer, err := backup.NewSealer(backupAPIKey)
	if err != nil {
		t.Fatalf("NewSealer: %v", err)
	}
	return sealer
}

func TestBackupPlanEnabledDefaults(t *testing.T) {
	root, db, _, _ := newBackupPlansTestStack(t, writeBackupFakeRestic(t, "exit 0"))
	sealer, err := backup.NewSealer(backupAPIKey)
	if err != nil {
		t.Fatalf("NewSealer: %v", err)
	}
	dest := seedPlanDestination(t, db, sealer)

	// send returns the enabled state stored after the request.
	send := func(method, path, name string, enabled interface{}, wantCode int) (int64, bool) {
		t.Helper()
		body := map[string]interface{}{
			"name": name, "destination_id": dest.ID,
			"sources": []string{"/srv/data"}, "cron_expr": "0 30 4 * * *",
		}
		if enabled != nil {
			body["enabled"] = enabled
		}
		rr := httptest.NewRecorder()
		root.ServeHTTP(rr, backupRequest(t, method, path, body))
		if rr.Code != wantCode {
			t.Fatalf("%s %s status=%d body=%s", method, path, rr.Code, rr.Body.String())
		}
		id := planIDOf(t, decodeBackupMap(t, rr))
		plan, err := db.GetBackupPlan(id)
		if err != nil || plan == nil {
			t.Fatalf("GetBackupPlan = %v, %v", plan, err)
		}
		return id, plan.Enabled
	}

	for _, tc := range []struct {
		name    string
		enabled interface{}
		want    bool
	}{{"omitted", nil, true}, {"on", true, true}, {"off", false, false}} {
		id, got := send(http.MethodPost, "/backups/plans", tc.name, tc.enabled, http.StatusCreated)
		if got != tc.want {
			t.Errorf("create %s: enabled = %v, want %v", tc.name, got, tc.want)
		}
		path := "/backups/plans/" + strconv.FormatInt(id, 10)
		if _, got = send(http.MethodPut, path, tc.name, nil, http.StatusOK); got != tc.want {
			t.Errorf("update without enabled of %s plan: enabled = %v, want %v", tc.name, got, tc.want)
		}
	}
}
