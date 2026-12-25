package web_test

import (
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
	"github.com/hermes-scheduler/hermes/internal/database"
	"github.com/hermes-scheduler/hermes/internal/models"
	"github.com/hermes-scheduler/hermes/internal/testutil"
	"github.com/hermes-scheduler/hermes/internal/web"
)

type receiveWebFixture struct {
	router *mux.Router
	store  *auth.SessionStore
	db     *database.DB
	repo   *models.ReceiveRepo
	dir    string
}

func newReceiveWeb(t *testing.T, available bool) *receiveWebFixture {
	t.Helper()
	f := &receiveWebFixture{db: testutil.TestDB(t), store: testutil.TestSessionStore(t), dir: t.TempDir()}
	w := web.New(f.db, nil, nil, nil, f.store, auth.NewLoginRateLimiter(), testutil.TestAuthConfig(), testutil.TestServerConfig(), false, t.TempDir(), nil)
	w.SetReceive(web.ReceiveInfo{Listen: ":8123", URL: "https://here.test:8123", Available: available,
		RepoDir: func(r *models.ReceiveRepo) string { return filepath.Join(f.dir, r.Username, r.Username, r.RepoName) }})
	f.router = mux.NewRouter()
	sub := f.router.NewRoute().Subrouter()
	sub.Use(auth.SessionMiddleware(f.store))
	w.RegisterRoutes(sub)

	peer := &models.Peer{NodeID: "alpha", Name: "alpha-node", Address: "http://alpha.test:4376", PeerSecret: "peer-secret-never-shown"}
	if err := f.db.UpsertPeer(peer); err != nil {
		t.Fatal(err)
	}
	f.repo = &models.ReceiveRepo{PeerID: peer.ID, Username: "peer-abc", RepoName: "main",
		SealedRestPassword: "v1:rest-sealed", SealedRepoPassword: "v1:repo-sealed",
		SecretFingerprint: "fingerprint-never-shown"}
	if err := f.db.CreateReceiveRepo(f.repo); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *receiveWebFixture) page(t *testing.T) string {
	t.Helper()
	rr := httptest.NewRecorder()
	f.router.ServeHTTP(rr, authenticatedRequest(t, f.store, http.MethodGet, "/receive", ""))
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	for _, secret := range []string{"v1:", "never-shown"} {
		if strings.Contains(body, secret) {
			t.Fatalf("page leaks %q", secret)
		}
	}
	return body
}

// post submits the form with a valid CSRF token and returns the
// response and the redirect's query.
func (f *receiveWebFixture) post(t *testing.T, path string, fields map[string]string) (int, url.Values) {
	t.Helper()
	csrf, req := backupWebCSRF(t, f.router, f.store, "/receive")
	rr := backupWebPost(t, f.router, req, path, backupWebForm(csrf, fields))
	location, err := url.Parse(rr.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	return rr.Code, location.Query()
}

func (f *receiveWebFixture) stored(t *testing.T) models.ReceiveRepo {
	t.Helper()
	r, err := f.db.GetReceiveRepo(f.repo.ID)
	if err != nil || r == nil {
		t.Fatalf("GetReceiveRepo = %v, %v", r, err)
	}
	return *r
}

func TestReceivePageOKAndOff(t *testing.T) {
	f := newReceiveWeb(t, true)
	body := f.page(t)
	for _, want := range []string{":8123", "https://here.test:8123", "alpha-node", "never checked", "0 B</span> / no limit", ">off<"} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}

	snapshots := filepath.Join(f.dir, "peer-abc", "peer-abc", "main", "snapshots")
	if err := os.MkdirAll(snapshots, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(snapshots, strings.Repeat("a", 64)), make([]byte, 2048), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.db.SaveReceiveCheck(models.ReceiveCheck{RepoID: f.repo.ID, PeerID: f.repo.PeerID,
		Status: models.ReceiveCheckFailed, Message: "1 damaged files.", IntegrityOnly: true, CheckedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	// A new server, which has no cached size.
	f.serve(t, web.ReceiveInfo{Listen: ":8123"})
	code, q := f.post(t, "/receive/settings", map[string]string{"enabled": "1"})
	if code != http.StatusSeeOther || q.Get("notice") == "" {
		t.Fatalf("enable: %d %v", code, q)
	}
	body = f.page(t)
	for _, want := range []string{"2.0 KiB", "integrity only", "1 damaged files.", ">on<", "badge-failed"} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	f.post(t, "/receive/settings", nil)
	if s, err := f.db.GetReceiveSettings(); err != nil || s.Enabled {
		t.Fatalf("settings = %+v, %v", s, err)
	}
}

func TestReceiveLimits(t *testing.T) {
	f := newReceiveWeb(t, true)
	path := "/receive/repos/" + strconv.FormatInt(f.repo.ID, 10)
	code, q := f.post(t, path, map[string]string{"quota_gib": "1.5", "keep_daily": "7", "keep_last": ""})
	r := f.stored(t)
	if code != http.StatusSeeOther || q.Get("notice") == "" || r.QuotaBytes != 3<<29 || r.Retention.KeepDaily != 7 ||
		r.SealedRepoPassword != "v1:repo-sealed" || r.SealedRestPassword != "v1:rest-sealed" {
		t.Fatalf("%d %v %+v", code, q, r)
	}
	if body := f.page(t); !strings.Contains(body, `value="1.5"`) || !strings.Contains(body, "1.5 GiB") {
		t.Fatal("page does not show the quota")
	}

	for name, fields := range map[string]map[string]string{
		"negative quota": {"quota_gib": "-1"},
		"text quota":     {"quota_gib": "much"},
		"NaN quota":      {"quota_gib": "NaN"},
		"huge quota":     {"quota_gib": "1e30"},
		"tiny quota":     {"quota_gib": "1e-12"},
		"bad retention":  {"keep_daily": "-2"},
		"text retention": {"keep_yearly": "x"},
	} {
		code, q := f.post(t, path, fields)
		if code != http.StatusSeeOther || q.Get("error") == "" || f.stored(t).QuotaBytes != 3<<29 {
			t.Errorf("%s: %d %v", name, code, q)
		}
	}

	f.post(t, path, nil)
	if r := f.stored(t); r.QuotaBytes != 0 || r.Retention != (models.BackupRetention{}) {
		t.Fatalf("blank form left %+v", r)
	}
	for bad, want := range map[string]int{"999": http.StatusNotFound, "x": http.StatusBadRequest} {
		if code, _ := f.post(t, "/receive/repos/"+bad, nil); code != want {
			t.Errorf("repo %s: %d", bad, code)
		}
	}
}

func TestReceivePostsNeedCSRFAndLogin(t *testing.T) {
	f := newReceiveWeb(t, true)
	_, req := backupWebCSRF(t, f.router, f.store, "/receive")
	repo := "/receive/repos/" + strconv.FormatInt(f.repo.ID, 10)
	for _, path := range []string{"/receive/settings", repo} {
		form := url.Values{"enabled": {"1"}, "quota_gib": {"5"}}
		if rr := backupWebPost(t, f.router, req, path, form); rr.Code != http.StatusForbidden {
			t.Errorf("%s without CSRF: %d", path, rr.Code)
		}
		anonymous := httptest.NewRequest(http.MethodGet, "/receive", nil)
		rr := backupWebPost(t, f.router, anonymous, path, form)
		if rr.Code != http.StatusSeeOther || !strings.HasPrefix(rr.Header().Get("Location"), "/login") {
			t.Errorf("%s without login: %d", path, rr.Code)
		}
	}
	rr := httptest.NewRecorder()
	f.router.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/receive", nil))
	if rr.Code != http.StatusSeeOther {
		t.Errorf("page without login: %d", rr.Code)
	}
	if s, err := f.db.GetReceiveSettings(); err != nil || s.Enabled || f.stored(t).QuotaBytes != 0 {
		t.Fatalf("rejected posts changed state: %+v, %v", s, err)
	}
}

func TestReceiveUnavailableAndErrors(t *testing.T) {
	f := newReceiveWeb(t, false)
	if !strings.Contains(f.page(t), "HERMES_BACKUP_KEY") {
		t.Error("no hint about the missing key")
	}
	if _, q := f.post(t, "/receive/settings", map[string]string{"enabled": "1"}); q.Get("error") == "" {
		t.Error("enabled without a key")
	}
	if s, err := f.db.GetReceiveSettings(); err != nil || s.Enabled {
		t.Fatalf("settings = %+v, %v", s, err)
	}

	csrf, req := backupWebCSRF(t, f.router, f.store, "/receive")
	f.db.Close()
	rr := httptest.NewRecorder()
	f.router.ServeHTTP(rr, authenticatedRequest(t, f.store, http.MethodGet, "/receive", ""))
	if rr.Code != http.StatusInternalServerError {
		t.Errorf("page on a closed database: %d", rr.Code)
	}
	if rr := backupWebPost(t, f.router, req, "/receive/settings", backupWebForm(csrf, nil)); rr.Code != http.StatusInternalServerError {
		t.Errorf("save on a closed database: %d", rr.Code)
	}

	// Without SetReceive there is no page.
	plain, store, _ := newBackupWeb(t, nil, "")
	rr = httptest.NewRecorder()
	plain.ServeHTTP(rr, authenticatedRequest(t, store, http.MethodGet, "/receive", ""))
	if rr.Code != http.StatusNotFound {
		t.Errorf("page without SetReceive: %d", rr.Code)
	}
}
