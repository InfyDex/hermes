package web_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gorilla/mux"

	"github.com/hermes-scheduler/hermes/internal/auth"
	"github.com/hermes-scheduler/hermes/internal/database"
	"github.com/hermes-scheduler/hermes/internal/models"
	"github.com/hermes-scheduler/hermes/internal/monitor"
	"github.com/hermes-scheduler/hermes/internal/scheduler"
	"github.com/hermes-scheduler/hermes/internal/testutil"
	"github.com/hermes-scheduler/hermes/internal/web"
)

type silentAlerter struct{}

func (silentAlerter) Record(_, _, _ string) error  { return nil }
func (silentAlerter) Deliver(_, _, _ string) error { return nil }

func newMonitorWeb(t *testing.T, enable bool) (*mux.Router, *auth.SessionStore, *database.DB, *monitor.Service) {
	t.Helper()
	db := testutil.TestDB(t)
	store := testutil.TestSessionStore(t)
	w := web.New(db, nil, nil, nil, store, auth.NewLoginRateLimiter(), testutil.TestAuthConfig(), testutil.TestServerConfig(), false, t.TempDir(), nil)
	svc := monitor.NewService(db, monitor.New(db, silentAlerter{}), scheduler.New(db, nil), t.TempDir())
	if enable {
		w.SetMonitors(svc)
	}
	root := mux.NewRouter()
	webRouter := root.NewRoute().Subrouter()
	webRouter.Use(auth.SessionMiddleware(store))
	w.RegisterRoutes(webRouter)
	return root, store, db, svc
}

func getMonitors(t *testing.T, router *mux.Router, store *auth.SessionStore) string {
	t.Helper()
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, authenticatedRequest(t, store, http.MethodGet, "/monitors", ""))
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /monitors status=%d body=%s", rr.Code, rr.Body.String())
	}
	return rr.Body.String()
}

func TestMonitorsSaveAndRun(t *testing.T) {
	router, store, db, svc := newMonitorWeb(t, true)
	if body := getMonitors(t, router, store); !strings.Contains(body, "No result since the server started.") {
		t.Fatal("page does not say that nothing ran")
	}
	dest := &models.BackupDestination{Name: "disk", Type: "local", Location: t.TempDir()}
	if err := db.CreateBackupDestination(dest); err != nil {
		t.Fatal(err)
	}
	plan := &models.BackupPlan{Name: "nightly", DestinationID: dest.ID, Sources: []string{t.TempDir()}, CronExpr: "0 0 4 * * *", Enabled: true}
	if err := db.CreateBackupPlan(plan); err != nil {
		t.Fatal(err)
	}
	csrf, getReq := backupWebCSRF(t, router, store, "/monitors")
	mdstat := filepath.Join(t.TempDir(), "mdstat")
	if err := os.WriteFile(mdstat, []byte("md0 : broken raid0 sdb1[1] sda1[0]\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	forms := map[string]map[string]string{
		models.MonitorBackupAge:    {"max_age_hours": "30", "plan_max_age_1": "12"},
		models.MonitorDisk:         {"paths": "/srv\r\n\r\n/mnt\r\n", "warn_percent": "70", "crit_percent": "80"},
		models.MonitorDiskForecast: {"paths": "/srv", "warn_days": "9"},
		models.MonitorMdstat:       {"mdstat_path": mdstat},
		models.MonitorSmart:        {"devices": "/dev/sda"},
	}
	for check, fields := range forms {
		fields["cron_expr"] = "0 0 1 * * *"
		fields["enabled"] = "on"
		rr := backupWebPost(t, router, getReq, "/monitors/"+check, backupWebForm(csrf, fields))
		if rr.Code != http.StatusSeeOther {
			t.Fatalf("save %s status=%d body=%s", check, rr.Code, rr.Body.String())
		}
	}
	age, _ := svc.Settings(models.MonitorBackupAge)
	disk, _ := svc.Settings(models.MonitorDisk)
	forecast, _ := svc.Settings(models.MonitorDiskForecast)
	smart, _ := svc.Settings(models.MonitorSmart)
	if age.MaxAgeHours != 30 || age.PlanMaxAgeHours[plan.ID] != 12 {
		t.Errorf("backup age = %+v", age)
	}
	if strings.Join(disk.Paths, ",") != "/srv,/mnt" || disk.WarnPercent != 70 || disk.CritPercent != 80 {
		t.Errorf("disk = %+v", disk)
	}
	if forecast.WarnDays != 9 || !smart.Enabled || len(smart.Devices) != 1 {
		t.Errorf("forecast = %+v, smart = %+v", forecast, smart)
	}

	rr := backupWebPost(t, router, getReq, "/monitors/mdstat/run", backupWebForm(csrf, nil))
	if rr.Code != http.StatusSeeOther || !strings.Contains(rr.Header().Get("Location"), "notice=") {
		t.Fatalf("run status=%d location=%s", rr.Code, rr.Header().Get("Location"))
	}
	body := getMonitors(t, router, store)
	for _, want := range []string{"RAID md0", "badge-failed", "nightly", `value="12"`} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}

	// A check that cannot run says why on the page.
	m, _ := svc.Settings(models.MonitorMdstat)
	m.MdstatPath = t.TempDir()
	if err := svc.Save(m); err != nil {
		t.Fatal(err)
	}
	rr = backupWebPost(t, router, getReq, "/monitors/mdstat/run", backupWebForm(csrf, nil))
	if !strings.Contains(rr.Header().Get("Location"), "error=") {
		t.Fatalf("failed run location=%s", rr.Header().Get("Location"))
	}
	if last, ok := svc.LastRun(models.MonitorMdstat); !ok || last.Error == "" {
		t.Errorf("last run = %+v", last)
	}
}

func TestMonitorsBadInput(t *testing.T) {
	router, store, _, svc := newMonitorWeb(t, true)
	csrf, getReq := backupWebCSRF(t, router, store, "/monitors")
	for _, tc := range []struct {
		check, want, kept string
		fields            map[string]string
	}{
		{"disk", "warning percent must be a whole number", `value="lots"`, map[string]string{"cron_expr": "0 0 1 * * *", "warn_percent": "lots"}},
		{"disk", "cron expression", `value="never"`, map[string]string{"cron_expr": "never"}},
		{"smart", "monitor:", "../nope</textarea>", map[string]string{"cron_expr": "0 0 1 * * *", "devices": "../nope"}},
	} {
		rr := backupWebPost(t, router, getReq, "/monitors/"+tc.check, backupWebForm(csrf, tc.fields))
		body := rr.Body.String()
		if rr.Code != http.StatusBadRequest || !strings.Contains(body, tc.want) || !strings.Contains(body, tc.kept) {
			t.Errorf("%s: status=%d, want %q and %q in body", tc.check, rr.Code, tc.want, tc.kept)
		}
	}
	if m, _ := svc.Settings(models.MonitorDisk); m.CronExpr == "never" {
		t.Error("rejected settings were saved")
	}
	if rr := backupWebPost(t, router, getReq, "/monitors/nope/run", backupWebForm(csrf, nil)); rr.Code != http.StatusNotFound {
		t.Errorf("unknown check status=%d", rr.Code)
	}
}

func TestMonitorsCSRFAndAuth(t *testing.T) {
	router, store, _, svc := newMonitorWeb(t, true)
	_, getReq := backupWebCSRF(t, router, store, "/monitors")
	for _, path := range []string{"/monitors/disk", "/monitors/disk/run"} {
		rr := backupWebPost(t, router, getReq, path, url.Values{"cron_expr": {"0 0 1 * * *"}})
		if rr.Code != http.StatusForbidden {
			t.Errorf("%s without CSRF status=%d", path, rr.Code)
		}
	}
	if _, ran := svc.LastRun(models.MonitorDisk); ran {
		t.Error("check ran without CSRF token")
	}
	for _, req := range []*http.Request{
		httptest.NewRequest(http.MethodGet, "/monitors", nil),
		httptest.NewRequest(http.MethodPost, "/monitors/disk", nil),
		httptest.NewRequest(http.MethodPost, "/monitors/disk/run", nil),
	} {
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, req)
		if rr.Code != http.StatusSeeOther || !strings.HasPrefix(rr.Header().Get("Location"), "/login") {
			t.Errorf("unauth %s %s status=%d", req.Method, req.URL.Path, rr.Code)
		}
	}
}

func TestMonitorsNotConfigured(t *testing.T) {
	router, store, _, _ := newMonitorWeb(t, false)
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, authenticatedRequest(t, store, http.MethodGet, "/monitors", ""))
	if rr.Code != http.StatusNotFound {
		t.Errorf("status=%d", rr.Code)
	}
}
