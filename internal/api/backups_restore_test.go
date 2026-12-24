package api_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hermes-scheduler/hermes/internal/auth"
	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/testutil"
)

const restoreSummary = `{"message_type":"summary","files_restored":3,"bytes_restored":42}`

// restoreStack creates a destination served by a fake restic and sets
// the service's restore root to a fresh temp dir.
func restoreStack(t *testing.T, script string) (http.Handler, int64, string, *backup.Service) {
	t.Helper()
	root, _, svc := newBackupTestService(t, writeBackupFakeRestic(t, script))
	restoreRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	svc.RestoreRoot = restoreRoot
	rr := httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodPost, "/backups/destinations", backupLocalInput("p", filepath.Join(t.TempDir(), "repo"))))
	if rr.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", rr.Code, rr.Body.String())
	}
	return root, int64(decodeBackupMap(t, rr)["id"].(float64)), restoreRoot, svc
}

func postRestore(root http.Handler, id int64, snap string, body interface{}, t *testing.T) *httptest.ResponseRecorder {
	rr := httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodPost, fmt.Sprintf("/backups/destinations/%d/snapshots/%s/restore", id, snap), body))
	return rr
}

func TestBackupRestoreOK(t *testing.T) {
	argv := filepath.Join(t.TempDir(), "argv")
	script := fmt.Sprintf("printf '%%s\\n' \"$@\" > %s\necho '%s'", argv, restoreSummary)
	root, id, restoreRoot, _ := restoreStack(t, script)

	rr := postRestore(root, id, "latest", map[string]interface{}{"includes": []string{"/data/a.txt"}, "target": "job1"}, t)
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	m := decodeBackupMap(t, rr)
	if m["files"] != float64(3) || m["bytes"] != float64(42) {
		t.Fatalf("body=%s", rr.Body.String())
	}
	assertNoBackupSecrets(t, rr.Body.String())
	got, _ := os.ReadFile(argv)
	want := "restore\nlatest\n--target\n" + filepath.Join(restoreRoot, "job1") + "\n--json\n--include\n/data/a.txt\n"
	if string(got) != want {
		t.Fatalf("argv=%q want %q", got, want)
	}
	if st, err := os.Stat(filepath.Join(restoreRoot, "job1")); err != nil || !st.IsDir() {
		t.Fatalf("target dir missing: %v", err)
	}
}

func TestBackupRestoreValidation(t *testing.T) {
	root, id, _, _ := restoreStack(t, "echo '"+restoreSummary+"'")
	for name, c := range map[string]struct {
		snap string
		body interface{}
		want int
	}{
		"absolute target":  {"latest", map[string]interface{}{"target": "/etc"}, 400},
		"dotdot target":    {"latest", map[string]interface{}{"target": "a/../../b"}, 400},
		"backslash dotdot": {"latest", map[string]interface{}{"target": `..\b`}, 400},
		"empty target":     {"latest", map[string]interface{}{"target": ""}, 400},
		"dot target":       {"latest", map[string]interface{}{"target": "."}, 400},
		"relative include": {"latest", map[string]interface{}{"target": "t", "includes": []string{"data"}}, 400},
		"dotdot include":   {"latest", map[string]interface{}{"target": "t", "includes": []string{"/a/../b"}}, 400},
		"bad snapshot":     {"NOPE", map[string]interface{}{"target": "t"}, 400},
		"bad json":         {"latest", "{not json", 400},
		"unknown field":    {"latest", `{"target":"t","x":1}`, 400},
	} {
		t.Run(name, func(t *testing.T) {
			if rr := postRestore(root, id, c.snap, c.body, t); rr.Code != c.want {
				t.Fatalf("status=%d want %d body=%s", rr.Code, c.want, rr.Body.String())
			}
		})
	}
	if rr := postRestore(root, 9999, "latest", map[string]interface{}{"target": "t"}, t); rr.Code != 404 {
		t.Fatalf("unknown dest status=%d", rr.Code)
	}
	rr := httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodPost, "/backups/destinations/abc/snapshots/latest/restore", `{"target":"t"}`))
	if rr.Code != 400 {
		t.Fatalf("bad id status=%d", rr.Code)
	}
}

func TestBackupRestoreFailureRedacted(t *testing.T) {
	root, id, _, _ := restoreStack(t, "echo 'boom "+backupAPIPassword+"' >&2; exit 1")
	rr := postRestore(root, id, "latest", map[string]interface{}{"target": "t"}, t)
	if rr.Code != http.StatusBadGateway || !strings.Contains(rr.Body.String(), "boom") {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	assertNoBackupSecrets(t, rr.Body.String())
}

func TestBackupRestoreNotConfigured(t *testing.T) {
	root, id, _, svc := restoreStack(t, "echo '"+restoreSummary+"'")
	svc.RestoreRoot = ""
	t.Setenv(backup.RestoreRootEnv, "")
	rr := postRestore(root, id, "latest", map[string]interface{}{"target": "t"}, t)
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
}

func TestBackupRestoreSymlinkEscape(t *testing.T) {
	root, id, restoreRoot, _ := restoreStack(t, "echo '"+restoreSummary+"'")
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(restoreRoot, "link")); err != nil {
		t.Fatal(err)
	}
	rr := postRestore(root, id, "latest", map[string]interface{}{"target": "link/sub"}, t)
	if rr.Code == http.StatusOK {
		t.Fatalf("restore through symlink must fail, body=%s", rr.Body.String())
	}
}

const dlLs = `{"struct_type":"snapshot","id":"11111111"}
{"struct_type":"node","name":"a.txt","type":"file","path":"/data/a.txt","size":5}
{"struct_type":"node","name":"deep","type":"dir","path":"/data/deep","size":0}`

func dlScript(argv string) string {
	return fmt.Sprintf(`printf '%%s\n' "$@" > %s.$1
case "$1" in
ls) cat <<'EOF'
%s
EOF
;;
dump) printf 'PAYLOAD';;
esac`, argv, dlLs)
}

func TestBackupDownloadFileAndDir(t *testing.T) {
	argv := filepath.Join(t.TempDir(), "argv")
	root, id, _, _ := restoreStack(t, dlScript(argv))
	base := fmt.Sprintf("/backups/destinations/%d/snapshots/latest/download", id)

	rr := getBackup(root, base+"?path=/data/a.txt")
	if rr.Code != http.StatusOK || rr.Body.String() != "PAYLOAD" {
		t.Fatalf("status=%d body=%q", rr.Code, rr.Body.String())
	}
	if cd := rr.Header().Get("Content-Disposition"); cd != `attachment; filename=a.txt` {
		t.Fatalf("content-disposition=%q", cd)
	}
	if rr.Header().Get("Content-Type") != "application/octet-stream" {
		t.Fatalf("content-type=%q", rr.Header().Get("Content-Type"))
	}
	got, _ := os.ReadFile(argv + ".dump")
	if string(got) != "dump\nlatest\n--\n/data/a.txt\n" {
		t.Fatalf("file argv=%q", got)
	}

	rr = getBackup(root, base+"?path=/data/deep")
	if rr.Code != http.StatusOK || rr.Header().Get("Content-Disposition") != `attachment; filename=deep.tar` ||
		rr.Header().Get("Content-Type") != "application/x-tar" {
		t.Fatalf("dir status=%d headers=%v", rr.Code, rr.Header())
	}
	got, _ = os.ReadFile(argv + ".dump")
	if string(got) != "dump\n--archive\ntar\nlatest\n--\n/data/deep\n" {
		t.Fatalf("dir argv=%q", got)
	}

	rr = getBackup(root, base+"?path=/")
	if rr.Code != http.StatusOK || rr.Header().Get("Content-Disposition") != `attachment; filename=snapshot.tar` {
		t.Fatalf("root status=%d headers=%v", rr.Code, rr.Header())
	}
}

func TestBackupDownloadEmptyFile(t *testing.T) {
	script := fmt.Sprintf("case \"$1\" in ls) cat <<'EOF'\n%s\nEOF\n;; esac", dlLs)
	root, id, _, _ := restoreStack(t, script)
	rr := getBackup(root, fmt.Sprintf("/backups/destinations/%d/snapshots/latest/download?path=/data/a.txt", id))
	if rr.Code != http.StatusOK || rr.Body.Len() != 0 || rr.Header().Get("Content-Disposition") == "" {
		t.Fatalf("status=%d headers=%v", rr.Code, rr.Header())
	}
}

func TestBackupDownloadErrors(t *testing.T) {
	argv := filepath.Join(t.TempDir(), "argv")
	root, id, _, _ := restoreStack(t, dlScript(argv))
	base := fmt.Sprintf("/backups/destinations/%d/snapshots", id)
	for name, c := range map[string]struct {
		path string
		want int
	}{
		"no path":         {base + "/latest/download", 400},
		"relative path":   {base + "/latest/download?path=data", 400},
		"dotdot path":     {base + "/latest/download?path=/a/../b", 400},
		"bad snapshot":    {base + "/NOPE/download?path=/data/a.txt", 400},
		"bad id":          {"/backups/destinations/abc/snapshots/latest/download?path=/x", 400},
		"unknown dest":    {"/backups/destinations/9999/snapshots/latest/download?path=/x", 404},
		"path not in snp": {base + "/latest/download?path=/data/missing", 404},
	} {
		t.Run(name, func(t *testing.T) {
			if rr := getBackup(root, c.path); rr.Code != c.want {
				t.Fatalf("status=%d want %d body=%s", rr.Code, c.want, rr.Body.String())
			}
		})
	}
}

func TestBackupDownloadFailureRedacted(t *testing.T) {
	script := fmt.Sprintf("case \"$1\" in ls) cat <<'EOF'\n%s\nEOF\n;; dump) echo 'boom %s' >&2; exit 1;; esac", dlLs, backupAPIPassword)
	root, id, _, _ := restoreStack(t, script)
	rr := getBackup(root, fmt.Sprintf("/backups/destinations/%d/snapshots/latest/download?path=/data/a.txt", id))
	if rr.Code != http.StatusBadGateway || !strings.Contains(rr.Body.String(), "boom") {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	assertNoBackupSecrets(t, rr.Body.String())
}

func TestBackupDownloadMidStreamFailure(t *testing.T) {
	// Small output is still buffered by the server when restic fails;
	// large output has already reached the client.
	for name, emit := range map[string]string{"buffered": "printf X", "flushed": "head -c 1000000 /dev/zero"} {
		t.Run(name, func(t *testing.T) {
			script := fmt.Sprintf("case \"$1\" in ls) cat <<'EOF'\n%s\nEOF\n;; dump) %s; echo 'boom %s' >&2; exit 1;; esac", dlLs, emit, backupAPIPassword)
			root, id, _, _ := restoreStack(t, script)
			srv := httptest.NewServer(root)
			defer srv.Close()
			req := backupRequest(t, http.MethodGet, fmt.Sprintf("/backups/destinations/%d/snapshots/latest/download?path=/data/a.txt", id), nil)
			u, err := url.Parse(srv.URL + req.URL.RequestURI())
			if err != nil {
				t.Fatal(err)
			}
			req.URL, req.Host, req.RequestURI = u, u.Host, ""
			resp, err := srv.Client().Do(req)
			if err != nil {
				return // connection dropped before the headers
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err == nil {
				t.Fatalf("status=%d: %d bytes read as a complete download", resp.StatusCode, len(body))
			}
			assertNoBackupSecrets(t, string(body))
		})
	}
}

func TestBackupDownloadClientAbortKillsRestic(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "finished")
	script := fmt.Sprintf("case \"$1\" in ls) cat <<'EOF'\n%s\nEOF\n;; dump) printf X; sleep 30; touch %s;; esac", dlLs, marker)
	root, id, _, _ := restoreStack(t, script)
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/backups/destinations/%d/snapshots/latest/download?path=/data/a.txt", id), nil).WithContext(ctx)
	time.AfterFunc(500*time.Millisecond, cancel)
	done := make(chan struct{})
	start := time.Now()
	go func() {
		defer close(done)
		defer func() {
			// Output had started, so the handler drops the connection.
			if got := recover(); got != http.ErrAbortHandler {
				t.Errorf("recovered %v, want http.ErrAbortHandler", got)
			}
		}()
		root.ServeHTTP(httptest.NewRecorder(), req)
	}()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("handler did not return after client abort")
	}
	if time.Since(start) > 12*time.Second {
		t.Fatalf("abort took %v", time.Since(start))
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("restic ran to completion despite abort")
	}
}

func TestBackupRestoreRoutesDisabledAndAuth(t *testing.T) {
	root, id, _, _ := restoreStack(t, "exit 0")
	dbRoot, dbID, _ := disabledBackupRouter(t)
	rr := postRestore(dbRoot, dbID, "latest", map[string]interface{}{"target": "t"}, t)
	if rr.Code != http.StatusServiceUnavailable || !strings.Contains(rr.Body.String(), "disabled") {
		t.Fatalf("restore status=%d body=%s", rr.Code, rr.Body.String())
	}
	rr = getBackup(dbRoot, fmt.Sprintf("/backups/destinations/%d/snapshots/latest/download?path=/x", dbID))
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("download status=%d body=%s", rr.Code, rr.Body.String())
	}

	secured := auth.BasicAuthMiddleware(testutil.TestAuthConfig())(root)
	if rr := postRestore(secured, id, "latest", map[string]interface{}{"target": "t"}, t); rr.Code != http.StatusUnauthorized {
		t.Fatalf("restore unauth status=%d", rr.Code)
	}
	if rr := getBackup(secured, fmt.Sprintf("/backups/destinations/%d/snapshots/latest/download?path=/x", id)); rr.Code != http.StatusUnauthorized {
		t.Fatalf("download unauth status=%d", rr.Code)
	}
}

func disabledBackupRouter(t *testing.T) (http.Handler, int64, *backup.Service) {
	t.Helper()
	_, id, db := browseStack(t, "exit 0")
	svc := backup.NewService(db, nil, backup.Restic{})
	return newBackupTestRouter(t, svc), id, svc
}
