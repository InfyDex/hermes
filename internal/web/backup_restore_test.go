package web_test

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/gorilla/mux"

	"github.com/hermes-scheduler/hermes/internal/auth"
)

const browseSnapID = "1111111111111111111111111111111111111111111111111111111111111111"

const browseRestic = `case "$1" in
snapshots)
  echo '[{"id":"` + browseSnapID + `","short_id":"11111111","time":"2026-12-14T04:00:00Z","hostname":"oldhost","paths":["/data"],"tags":["plan-1"]},{"id":"2222222222222222","short_id":"22222222","time":"2026-12-15T04:00:00Z","hostname":"newhost","paths":["/data"]}]'
  ;;
ls)
  echo '{"struct_type":"snapshot"}'
  echo '{"struct_type":"node","name":"a.txt","type":"file","path":"/data/a.txt","size":2048}'
  echo '{"struct_type":"node","name":"my dir&x","type":"dir","path":"/data/my dir&x"}'
  ;;
esac`

// browseGet performs an authenticated GET and returns status and body.
func browseGet(t *testing.T, router *mux.Router, store *auth.SessionStore, path string) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, authenticatedRequest(t, store, http.MethodGet, path, ""))
	return rec.Code, rec.Body.String()
}

// newBrowseWeb seeds one destination backed by a fake restic and
// returns the base path of its pages.
func newBrowseWeb(t *testing.T, script string) (*mux.Router, *auth.SessionStore, string) {
	t.Helper()
	bin := writeBackupWebRestic(t, script)
	sealer := newBackupWebSealer(t)
	router, store, db := newBackupWeb(t, sealer, bin)
	id := seedBackupWebDestination(t, db, sealer, bin, "offsite", t.TempDir())
	return router, store, "/backups/" + strconv.FormatInt(id, 10)
}

func TestBackupWebSnapshotsAndFiles(t *testing.T) {
	router, store, base := newBrowseWeb(t, browseRestic)

	code, body := browseGet(t, router, store, base+"/snapshots?tag=plan-1&host=oldhost")
	if code != http.StatusOK {
		t.Fatalf("snapshots: status %d", code)
	}
	for _, want := range []string{base + "/snapshots/" + browseSnapID, `value="plan-1"`, `value="oldhost"`} {
		if !strings.Contains(body, want) {
			t.Errorf("snapshots page lacks %q", want)
		}
	}
	if strings.Index(body, "<td>newhost") > strings.Index(body, "<td>oldhost") {
		t.Error("snapshots are not listed newest first")
	}
	assertNoBackupWebSecrets(t, body)

	code, body = browseGet(t, router, store, base+"/snapshots/"+browseSnapID+"?dir=/data")
	if code != http.StatusOK {
		t.Fatalf("files: status %d", code)
	}
	for _, want := range []string{"a.txt", "?dir=%2fdata%2fmy%20dir%26x", `?dir=%2f"`} {
		if !strings.Contains(body, want) {
			t.Errorf("files page lacks %q", want)
		}
	}
	if strings.Index(body, "my dir") > strings.Index(body, "a.txt") {
		t.Error("directories are not listed first")
	}

	if _, body = browseGet(t, router, store, "/backups"); !strings.Contains(body, base+"/snapshots") {
		t.Error("backups page does not link to the snapshots")
	}
}

func TestBackupWebBrowseEmpty(t *testing.T) {
	router, store, base := newBrowseWeb(t, `case "$1" in snapshots) echo '[]';; ls) echo '{}';; esac`)
	for path, want := range map[string]string{
		"/snapshots":                 "No snapshots found",
		"/snapshots/" + browseSnapID: "This directory is empty",
	} {
		code, body := browseGet(t, router, store, base+path)
		if code != http.StatusOK || !strings.Contains(body, want) {
			t.Errorf("%s: status %d, want 200 with %q", path, code, want)
		}
	}
}

func TestBackupWebBrowseErrors(t *testing.T) {
	router, store, base := newBrowseWeb(t, `echo "boom $RESTIC_PASSWORD" >&2; exit 1`)
	for path, want := range map[string]int{
		base + "/snapshots":                                   http.StatusBadGateway,
		base + "/snapshots/" + browseSnapID:                   http.StatusBadGateway,
		base + "/snapshots/nothex":                            http.StatusBadRequest,
		base + "/snapshots/" + browseSnapID + "?dir=relative": http.StatusBadRequest,
		"/backups/abc/snapshots":                              http.StatusBadRequest,
		"/backups/999/snapshots":                              http.StatusNotFound,
		"/backups/999/snapshots/" + browseSnapID:              http.StatusNotFound,
	} {
		code, body := browseGet(t, router, store, path)
		if code != want {
			t.Errorf("%s: status %d, want %d", path, code, want)
		}
		if want == http.StatusBadGateway && !strings.Contains(body, "boom") {
			t.Errorf("%s: restic message not shown", path)
		}
		assertNoBackupWebSecrets(t, body)
	}
}

func TestBackupWebBrowseDisabled(t *testing.T) {
	bin := writeBackupWebRestic(t, "exit 1")
	router, store, db := newBackupWeb(t, nil, bin)
	id := seedBackupWebDestination(t, db, newBackupWebSealer(t), bin, "offsite", t.TempDir())
	base := "/backups/" + strconv.FormatInt(id, 10)
	for _, path := range []string{"/snapshots", "/snapshots/" + browseSnapID} {
		code, body := browseGet(t, router, store, base+path)
		if code != http.StatusOK || !strings.Contains(body, "Backups are disabled") {
			t.Errorf("%s: status %d, want the disabled page", path, code)
		}
	}
}

func TestBackupWebBrowseUnauthenticated(t *testing.T) {
	router, _, base := newBrowseWeb(t, browseRestic)
	for _, path := range []string{"/snapshots", "/snapshots/" + browseSnapID} {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, base+path, nil))
		if rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), "/login") {
			t.Errorf("%s: status %d, want redirect to login", path, rec.Code)
		}
	}
}
