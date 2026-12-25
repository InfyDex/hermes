package api_test

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/hermes-scheduler/hermes/internal/auth"
	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/models"
	"github.com/hermes-scheduler/hermes/internal/testutil"
)

// waitUntil polls ok for up to ten seconds.
func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func TestBackupRestoreTestRunNow(t *testing.T) {
	// restic waits for the "release" file, so that a test or run stays
	// in progress until the file exists.
	release := filepath.Join(t.TempDir(), "release")
	root, db, _, _ := newBackupPlansTestStack(t, writeBackupFakeRestic(t,
		`[ "$1" = cat ] && exit 0
i=0
while [ ! -f "`+release+`" ] && [ $i -lt 200 ]; do sleep 0.05; i=$((i+1)); done
if [ "$1" = backup ]; then echo '{"message_type":"summary","snapshot_id":"ab12cd34"}'; fi
exit 0`))
	sealer, err := backup.NewSealer(backupAPIKey)
	if err != nil {
		t.Fatalf("NewSealer: %v", err)
	}
	// The plan neither opted in to monthly tests nor is enabled.
	id := planIDOf(t, createBackupPlan(t, root, db, sealer))
	path := "/backups/plans/" + strconv.FormatInt(id, 10)
	post := func(target string) int {
		rr := httptest.NewRecorder()
		root.ServeHTTP(rr, backupRequest(t, http.MethodPost, target, nil))
		return rr.Code
	}
	// waitForTest waits for the recorded test of a snapshot ("" for none).
	waitForTest := func(snapshot string) models.BackupRestoreTest {
		t.Helper()
		var got models.BackupRestoreTest
		waitUntil(t, "a restore test of snapshot "+strconv.Quote(snapshot), func() bool {
			res, err := db.LatestBackupRestoreTest(id)
			if err != nil {
				t.Fatalf("LatestBackupRestoreTest: %v", err)
			}
			if res == nil || res.SnapshotID != snapshot {
				return false
			}
			got = *res
			return true
		})
		return got
	}

	if code := post("/backups/plans/999/restore-test"); code != http.StatusNotFound {
		t.Errorf("unknown plan: %d", code)
	}
	if code := post("/backups/plans/x/restore-test"); code != http.StatusBadRequest {
		t.Errorf("invalid id: %d", code)
	}
	secured := auth.BasicAuthMiddleware(testutil.TestAuthConfig())(root)
	rr := httptest.NewRecorder()
	secured.ServeHTTP(rr, backupRequest(t, http.MethodPost, path+"/restore-test", nil))
	if rr.Code != http.StatusUnauthorized {
		t.Errorf("no credentials: %d", rr.Code)
	}

	// Without a snapshot the test is recorded as skipped.
	if code := post(path + "/restore-test"); code != http.StatusAccepted {
		t.Fatalf("start: %d", code)
	}
	if res := waitForTest(""); res.Status != models.RestoreTestSkipped {
		t.Errorf("status = %q, want skipped", res.Status)
	}

	// A backup run in progress blocks a test.
	if code := post(path + "/run"); code != http.StatusAccepted {
		t.Fatalf("run: %d", code)
	}
	waitUntil(t, "the run", func() bool {
		n, err := db.CountRunningBackupRuns(id)
		return err == nil && n == 1
	})
	if code := post(path + "/restore-test"); code != http.StatusConflict {
		t.Errorf("during a run: %d", code)
	}
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitForBackupRun(t, db, id)

	// A test in progress blocks a second one. The run keeps its mark
	// until shortly after its record is written, hence the wait.
	if err := os.Remove(release); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the test to start", func() bool {
		return post(path+"/restore-test") == http.StatusAccepted
	})
	if code := post(path + "/restore-test"); code != http.StatusConflict {
		t.Errorf("during a test: %d", code)
	}
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// The fake lists no files.
	if res := waitForTest("ab12cd34"); res.Status != models.RestoreTestSkipped {
		t.Errorf("status = %q, want skipped", res.Status)
	}
}

func TestBackupRestoreTestRunNowDisabled(t *testing.T) {
	_, db, _, sched := newBackupPlansTestStack(t, writeBackupFakeRestic(t, "exit 0"))
	sealer, err := backup.NewSealer(backupAPIKey)
	if err != nil {
		t.Fatalf("NewSealer: %v", err)
	}
	disabled := backup.NewServiceWithRuns(db, nil, backup.Restic{}, t.TempDir(), t.TempDir(), backup.PreStepExecutor{})
	root := newBackupPlansTestRouter(t, db, disabled, sched)
	plan := backupPlanInput(seedPlanDestination(t, db, sealer).ID)
	if err := db.CreateBackupPlan(&plan); err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodPost,
		"/backups/plans/"+strconv.FormatInt(plan.ID, 10)+"/restore-test", nil))
	if rr.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d %s, want 503", rr.Code, rr.Body.String())
	}
}
