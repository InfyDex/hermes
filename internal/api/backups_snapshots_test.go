package api_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hermes-scheduler/hermes/internal/auth"
	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/database"
	"github.com/hermes-scheduler/hermes/internal/testutil"
)

const snapJSON = `[{"snapshot_id":"1111111111111111111111111111111111111111111111111111111111111111","short_id":"11111111","time":"2026-12-14T04:00:00Z","hostname":"h","paths":["/data"],"tags":["t1"]}]`

const lsOut = `{"struct_type":"snapshot","id":"11111111"}
{"struct_type":"node","name":"a.txt","type":"file","path":"/data/a.txt","size":5,"mtime":"2026-12-14T04:00:00Z"}
{"struct_type":"node","name":"deep","type":"dir","path":"/data/deep","size":0,"mtime":"2026-12-14T04:00:00Z"}
{"struct_type":"node","name":"x","type":"file","path":"/data/deep/x","size":1,"mtime":"2026-12-14T04:00:00Z"}`

// browseStack creates a destination served by a fake restic whose
// script body is script, and returns the router plus the destination
// id.
func browseStack(t *testing.T, script string) (http.Handler, int64, *database.DB) {
	t.Helper()
	root, db, _ := newBackupTestService(t, writeBackupFakeRestic(t, script))
	rr := httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodPost, "/backups/destinations", backupLocalInput("p", filepath.Join(t.TempDir(), "repo"))))
	if rr.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", rr.Code, rr.Body.String())
	}
	return root, int64(decodeBackupMap(t, rr)["id"].(float64)), db
}

func getBackup(root http.Handler, path string) *httptest.ResponseRecorder {
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	root.ServeHTTP(rr, req)
	return rr
}

func TestBackupSnapshotsListAndFilters(t *testing.T) {
	argv := filepath.Join(t.TempDir(), "argv")
	script := fmt.Sprintf("printf '%%s\\n' \"$@\" > %s\ncat <<'EOF'\n%s\nEOF", argv, snapJSON)
	root, id, _ := browseStack(t, script)

	rr := getBackup(root, fmt.Sprintf("/backups/destinations/%d/snapshots?tag=t1&host=h", id))
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	var out []map[string]interface{}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil || len(out) != 1 || out[0]["short_id"] != "11111111" {
		t.Fatalf("body=%s err=%v", rr.Body.String(), err)
	}
	assertNoBackupSecrets(t, rr.Body.String())
	got, _ := os.ReadFile(argv)
	if string(got) != "snapshots\n--json\n--tag\nt1\n--host\nh\n" {
		t.Fatalf("argv=%q", got)
	}
}

func TestBackupSnapshotsEmpty(t *testing.T) {
	root, id, _ := browseStack(t, "echo '[]'")
	rr := getBackup(root, fmt.Sprintf("/backups/destinations/%d/snapshots", id))
	if rr.Code != http.StatusOK || strings.TrimSpace(rr.Body.String()) != "[]" {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
}

func TestBackupSnapshotFilesDefaultDir(t *testing.T) {
	argv := filepath.Join(t.TempDir(), "argv")
	script := fmt.Sprintf("printf '%%s\\n' \"$@\" > %s\ncat <<'EOF'\n%s\nEOF", argv, lsOut)
	root, id, _ := browseStack(t, script)

	rr := getBackup(root, fmt.Sprintf("/backups/destinations/%d/snapshots/latest/files", id))
	if rr.Code != http.StatusOK || strings.TrimSpace(rr.Body.String()) != "[]" {
		t.Fatalf("root status=%d body=%s", rr.Code, rr.Body.String())
	}
	got, _ := os.ReadFile(argv)
	if string(got) != "ls\n--json\nlatest\n--\n/\n" {
		t.Fatalf("argv=%q", got)
	}

	rr = getBackup(root, fmt.Sprintf("/backups/destinations/%d/snapshots/abcdef01/files?dir=/data", id))
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	var out []map[string]interface{}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil || len(out) != 2 || out[0]["name"] != "a.txt" {
		t.Fatalf("body=%s err=%v", rr.Body.String(), err)
	}
}

func TestBackupSnapshotBrowseErrors(t *testing.T) {
	root, id, _ := browseStack(t, "echo '[]'")
	base := fmt.Sprintf("/backups/destinations/%d", id)
	for name, c := range map[string]struct {
		path string
		want int
	}{
		"bad snapshot id":  {base + "/snapshots/NOPE/files", 400},
		"relative dir":     {base + "/snapshots/latest/files?dir=data", 400},
		"dotdot dir":       {base + "/snapshots/latest/files?dir=/a/../b", 400},
		"bad destination":  {"/backups/destinations/abc/snapshots", 400},
		"bad dest (files)": {"/backups/destinations/abc/snapshots/latest/files", 400},
		"unknown dest":     {"/backups/destinations/9999/snapshots", 404},
		"unknown dest (f)": {"/backups/destinations/9999/snapshots/latest/files", 404},
	} {
		t.Run(name, func(t *testing.T) {
			if rr := getBackup(root, c.path); rr.Code != c.want {
				t.Fatalf("status=%d want %d body=%s", rr.Code, c.want, rr.Body.String())
			}
		})
	}
}

func TestBackupSnapshotResticFailureRedacted(t *testing.T) {
	root, id, _ := browseStack(t, "echo 'boom "+backupAPIPassword+"' >&2; exit 1")
	for _, p := range []string{"/snapshots", "/snapshots/latest/files"} {
		rr := getBackup(root, fmt.Sprintf("/backups/destinations/%d%s", id, p))
		if rr.Code != http.StatusBadGateway {
			t.Fatalf("%s status=%d body=%s", p, rr.Code, rr.Body.String())
		}
		if !strings.Contains(rr.Body.String(), "boom") {
			t.Fatalf("body lacks cause: %s", rr.Body.String())
		}
		assertNoBackupSecrets(t, rr.Body.String())
	}
}

func TestBackupSnapshotsDisabled(t *testing.T) {
	_, id, db := browseStack(t, "exit 0")
	droot := newBackupTestRouter(t, backup.NewService(db, nil, backup.Restic{}))
	for _, p := range []string{"/snapshots", "/snapshots/latest/files"} {
		rr := getBackup(droot, fmt.Sprintf("/backups/destinations/%d%s", id, p))
		if rr.Code != http.StatusServiceUnavailable || !strings.Contains(rr.Body.String(), "disabled") {
			t.Fatalf("%s status=%d body=%s", p, rr.Code, rr.Body.String())
		}
	}
}

func TestBackupSnapshotRoutesRequireAuth(t *testing.T) {
	root, id, _ := browseStack(t, "echo '[]'")
	secured := auth.BasicAuthMiddleware(testutil.TestAuthConfig())(root)
	rr := getBackup(secured, fmt.Sprintf("/backups/destinations/%d/snapshots", id))
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("status=%d", rr.Code)
	}
	rr = getBackup(secured, fmt.Sprintf("/backups/destinations/%d/snapshots/latest/files", id))
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("files status=%d", rr.Code)
	}
}
