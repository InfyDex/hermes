package web_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/mux"

	"github.com/hermes-scheduler/hermes/internal/auth"
	"github.com/hermes-scheduler/hermes/internal/models"
	"github.com/hermes-scheduler/hermes/internal/testutil"
	"github.com/hermes-scheduler/hermes/internal/web"
)

// serve replaces the fixture's receive page with one using info.
func (f *receiveWebFixture) serve(t *testing.T, info web.ReceiveInfo) {
	t.Helper()
	w := web.New(f.db, nil, nil, nil, f.store, auth.NewLoginRateLimiter(), testutil.TestAuthConfig(), testutil.TestServerConfig(), false, t.TempDir(), nil)
	info.Available = true
	info.RepoDir = f.repoDir
	w.SetReceive(info)
	f.router = mux.NewRouter()
	sub := f.router.NewRoute().Subrouter()
	sub.Use(auth.SessionMiddleware(f.store))
	w.RegisterRoutes(sub)
}

func (f *receiveWebFixture) repoDir(r *models.ReceiveRepo) string {
	return filepath.Join(f.dir, r.Username, r.Username, r.RepoName)
}

// write puts a file into the repository, last modified age ago.
func (f *receiveWebFixture) write(t *testing.T, kind, name string, size int, age time.Duration) string {
	t.Helper()
	dir := filepath.Join(f.repoDir(f.repo), kind)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, make([]byte, size), 0o600); err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-age)
	if err := os.Chtimes(p, at, at); err != nil {
		t.Fatal(err)
	}
	return p
}

func (f *receiveWebFixture) progress(t *testing.T) (activity, used string) {
	t.Helper()
	rr := httptest.NewRecorder()
	f.router.ServeHTTP(rr, authenticatedRequest(t, f.store, http.MethodGet, "/receive/progress", ""))
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	var out []struct {
		ID             int64
		Activity, Used string
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil || len(out) != 1 || out[0].ID != f.repo.ID {
		t.Fatalf("progress = %s, %v", rr.Body.String(), err)
	}
	return out[0].Activity, out[0].Used
}

func TestReceiveProgressFollowsLocks(t *testing.T) {
	lock := strings.Repeat("a", 64)
	for _, c := range []struct {
		name, file string
		age        time.Duration
		want       string
	}{
		{"fresh lock", lock, 20 * time.Minute, "upload in progress"},
		{"stale lock", lock, time.Hour, "idle"},
		{"unfinished file", lock + ".tmp", 0, "idle"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newReceiveWeb(t, true)
			f.write(t, "locks", c.file, 1, c.age)
			if got, _ := f.progress(t); got != c.want {
				t.Fatalf("activity = %q, want %q", got, c.want)
			}
			if !strings.Contains(f.page(t), `data-field="activity">`+c.want) {
				t.Fatalf("page does not show %q", c.want)
			}
		})
	}
}

// A lock taken by this node's own check is not an upload; without a
// shared password the check takes none.
func TestReceiveProgressReceiverCheck(t *testing.T) {
	f := newReceiveWeb(t, true)
	f.serve(t, web.ReceiveInfo{Checking: func(*models.ReceiveRepo) bool { return true }})
	f.write(t, "locks", strings.Repeat("a", 64), 1, 0)
	if got, _ := f.progress(t); got != "receiver check running" {
		t.Fatalf("activity = %q", got)
	}
	repo := f.stored(t)
	repo.SealedRepoPassword = ""
	if err := f.db.UpdateReceiveRepo(&repo); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.progress(t); got != "upload in progress" {
		t.Fatalf("activity without shared password = %q", got)
	}
}

func TestReceiveProgressGrowth(t *testing.T) {
	f := newReceiveWeb(t, true)
	// Long enough for the first size to still be fresh as the baseline.
	f.serve(t, web.ReceiveInfo{UsageTTL: 500 * time.Millisecond})
	lock := f.write(t, "locks", strings.Repeat("a", 64), 0, 0)
	if _, used := f.progress(t); used != "0 B" {
		t.Fatalf("used = %q", used)
	}
	f.write(t, "data", "pack", 2048, 0)
	// The size is remeasured in the background.
	deadline := time.Now().Add(5 * time.Second)
	for {
		activity, used := f.progress(t)
		if strings.HasPrefix(used, "2.0 ") && strings.HasPrefix(activity, "upload in progress, "+used+" more since ") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("progress = %q, %q", activity, used)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.progress(t); got != "idle" {
		t.Fatalf("activity after the upload = %q", got)
	}
}

// A size cached before the upload was seen is no baseline for it.
func TestReceiveProgressGrowthIgnoresOldSize(t *testing.T) {
	const ttl = 200 * time.Millisecond
	f := newReceiveWeb(t, true)
	f.serve(t, web.ReceiveInfo{UsageTTL: ttl})
	f.progress(t)
	time.Sleep(2 * ttl)
	f.write(t, "data", "pack", 2048, 0)
	f.write(t, "locks", strings.Repeat("a", 64), 0, 0)
	deadline := time.Now().Add(5 * time.Second)
	for {
		activity, _ := f.progress(t)
		if strings.Contains(activity, " more since ") {
			if !strings.HasPrefix(activity, "upload in progress, 0 B more since ") {
				t.Fatalf("activity = %q, want no growth", activity)
			}
			return
		}
		if activity != "upload in progress" || time.Now().After(deadline) {
			t.Fatalf("activity = %q", activity)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestReceiveSizeIsCached(t *testing.T) {
	f := newReceiveWeb(t, true)
	_, before := f.progress(t)
	f.write(t, "data", "pack", 2048, 0)
	if _, used := f.progress(t); used != before {
		t.Fatalf("used = %q, want the cached %q", used, before)
	}
}
