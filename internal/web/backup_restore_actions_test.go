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
)

const actionRestic = `case "$1" in
ls)
  echo '{"struct_type":"snapshot"}'
  case "$5" in
  /) echo '{"struct_type":"node","name":"data","type":"dir","path":"/data"}' ;;
  *) echo '{"struct_type":"node","name":"a.txt","type":"file","path":"/data/a.txt","size":5}'
     echo '{"struct_type":"node","name":"empty","type":"file","path":"/data/empty"}'
     echo '{"struct_type":"node","name":"bad","type":"file","path":"/data/bad"}'
     echo '{"struct_type":"node","name":"cut","type":"file","path":"/data/cut"}' ;;
  esac
  ;;
restore) echo '{"message_type":"summary","files_restored":3,"bytes_restored":2048}' ;;
dump)
  for last; do :; done
  case "$last" in
  /data/empty) ;;
  /data/bad) echo "boom $RESTIC_PASSWORD" >&2; exit 1 ;;
  /data/cut) printf part; exit 1 ;;
  *) printf hello ;;
  esac
  ;;
esac`

func restorePost(t *testing.T, router *mux.Router, store *auth.SessionStore, base string, form url.Values, withCSRF bool) (int, string) {
	t.Helper()
	page := base + "/snapshots/" + browseSnapID
	csrf, getReq := backupWebCSRF(t, router, store, "/backups")
	if withCSRF {
		form.Set("csrf_token", csrf)
	}
	req := httptest.NewRequest(http.MethodPost, page+"/restore", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for _, c := range getReq.Cookies() {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func restoreForm(target string) url.Values {
	return url.Values{"dir": {"/data"}, "target": {target}, "scope": {"selected"}, "include": {"/data/a.txt"}}
}

func TestBackupWebRestore(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HERMES_RESTORE_DIR", root)
	router, store, base := newBrowseWeb(t, actionRestic)

	code, body := restorePost(t, router, store, base, restoreForm("job-1"), true)
	if code != http.StatusOK || !strings.Contains(body, "Restored 3 files") || !strings.Contains(body, "2.0 KiB") {
		t.Fatalf("restore: status %d body %s", code, body)
	}
	if _, err := os.Stat(filepath.Join(root, "job-1")); err != nil {
		t.Errorf("target not created: %v", err)
	}

	all := url.Values{"target": {"job-2"}, "scope": {"all"}}
	if code, body = restorePost(t, router, store, base, all, true); code != http.StatusOK || !strings.Contains(body, "Restored 3 files") {
		t.Errorf("restore all: status %d", code)
	}

	for _, target := range []string{"../out", "/etc", ""} {
		code, body = restorePost(t, router, store, base, restoreForm(target), true)
		if code != http.StatusBadRequest || strings.Contains(body, "Restored ") {
			t.Errorf("target %q: status %d, want 400", target, code)
		}
	}
	none := url.Values{"target": {"x"}, "scope": {"selected"}}
	if code, body = restorePost(t, router, store, base, none, true); code != http.StatusBadRequest || !strings.Contains(body, "select at least one") {
		t.Errorf("empty selection: status %d", code)
	}

	if code, _ = restorePost(t, router, store, base, restoreForm("nocsrf"), false); code != http.StatusForbidden {
		t.Errorf("missing csrf: status %d, want 403", code)
	}
	if _, err := os.Stat(filepath.Join(root, "nocsrf")); !os.IsNotExist(err) {
		t.Error("restore ran without a csrf token")
	}
}

func TestBackupWebRestoreNoRoot(t *testing.T) {
	t.Setenv("HERMES_RESTORE_DIR", "")
	router, store, base := newBrowseWeb(t, actionRestic)
	code, body := browseGet(t, router, store, base+"/snapshots/"+browseSnapID+"?dir=/data")
	if code != http.StatusOK || !strings.Contains(body, "HERMES_RESTORE_DIR") || strings.Contains(body, `name="include"`) ||
		!strings.Contains(body, "/download?path=%2fdata%2fa.txt") {
		t.Fatalf("page without restore root: status %d body %s", code, body)
	}
	code, _ = restorePost(t, router, store, base, restoreForm("x"), true)
	if code != http.StatusServiceUnavailable {
		t.Errorf("post without root: status %d, want 503", code)
	}
}

func TestBackupWebRestoreResticFailure(t *testing.T) {
	t.Setenv("HERMES_RESTORE_DIR", t.TempDir())
	router, store, base := newBrowseWeb(t, `case "$1" in restore) echo "boom $RESTIC_PASSWORD" >&2; exit 1;; ls) echo '{}';; esac`)
	code, body := restorePost(t, router, store, base, restoreForm("x"), true)
	if code != http.StatusBadGateway || !strings.Contains(body, "boom") {
		t.Errorf("status %d, want 502 with the restic message", code)
	}
	assertNoBackupWebSecrets(t, body)
}

func TestBackupWebDownload(t *testing.T) {
	router, store, base := newBrowseWeb(t, actionRestic)
	get := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, authenticatedRequest(t, store, http.MethodGet,
			base+"/snapshots/"+browseSnapID+"/download?path="+url.QueryEscape(path), ""))
		return rec
	}
	for path, want := range map[string][3]string{
		"/data/a.txt": {"application/octet-stream", "a.txt", "hello"},
		"/data/empty": {"application/octet-stream", "empty", ""},
		"/data":       {"application/x-tar", "data.tar", "hello"},
		"/":           {"application/x-tar", "snapshot.tar", "hello"},
	} {
		rec := get(path)
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != want[0] ||
			rec.Header().Get("Content-Disposition") != "attachment; filename="+want[1] || rec.Body.String() != want[2] {
			t.Errorf("%s: status %d headers %v body %q", path, rec.Code, rec.Header(), rec.Body.String())
		}
	}
	for path, want := range map[string]int{
		"/data/nope": http.StatusNotFound,
		"relative":   http.StatusBadRequest,
		"/data/bad":  http.StatusBadGateway,
	} {
		rec := get(path)
		if rec.Code != want || rec.Header().Get("Content-Disposition") != "" {
			t.Errorf("%s: status %d, want %d", path, rec.Code, want)
		}
		assertNoBackupWebSecrets(t, rec.Body.String())
	}

	// A failure after the first byte aborts the connection.
	defer func() {
		if got := recover(); got != http.ErrAbortHandler {
			t.Errorf("recovered %v, want http.ErrAbortHandler", got)
		}
	}()
	get("/data/cut")
}

func TestBackupWebRestoreUnauthenticated(t *testing.T) {
	router, _, base := newBrowseWeb(t, actionRestic)
	page := base + "/snapshots/" + browseSnapID
	for method, path := range map[string]string{http.MethodPost: page + "/restore", http.MethodGet: page + "/download?path=/data"} {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
		if rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), "/login") {
			t.Errorf("%s %s: status %d, want redirect to login", method, path, rec.Code)
		}
	}
}
