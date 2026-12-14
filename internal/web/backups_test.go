package web_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gorilla/mux"

	"github.com/hermes-scheduler/hermes/internal/auth"
	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/database"
	"github.com/hermes-scheduler/hermes/internal/models"
	"github.com/hermes-scheduler/hermes/internal/testutil"
	"github.com/hermes-scheduler/hermes/internal/web"
)

const (
	backupWebKey      = "0123456789abcdef0123456789abcdef"
	backupWebPassword = "web-repo-passw0rd-never-leaked"
)

func newBackupWeb(t *testing.T, sealer *backup.Sealer, bin string) (*mux.Router, *auth.SessionStore, *database.DB) {
	t.Helper()
	db := testutil.TestDB(t)
	store := testutil.TestSessionStore(t)
	w := web.New(db, nil, nil, nil, store, auth.NewLoginRateLimiter(), testutil.TestAuthConfig(), testutil.TestServerConfig(), false, t.TempDir(), backup.NewService(db, sealer, backup.Restic{Bin: bin}))
	root := mux.NewRouter()
	webRouter := root.NewRoute().Subrouter()
	webRouter.Use(auth.SessionMiddleware(store))
	w.RegisterRoutes(webRouter)
	return root, store, db
}

func newBackupWebSealer(t *testing.T) *backup.Sealer {
	t.Helper()
	sealer, err := backup.NewSealer(backupWebKey)
	if err != nil {
		t.Fatalf("NewSealer: %v", err)
	}
	return sealer
}

func writeBackupWebRestic(t *testing.T, script string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "restic")
	body := "#!/bin/sh\n" + script + "\n"
	if err := os.WriteFile(path, []byte(body), 0755); err != nil {
		t.Fatal(err)
	}
	return path
}

func backupWebCSRF(t *testing.T, router *mux.Router, store *auth.SessionStore, path string) (string, *http.Request) {
	t.Helper()
	getReq := authenticatedRequest(t, store, http.MethodGet, path, "")
	pageRR := httptest.NewRecorder()
	router.ServeHTTP(pageRR, getReq)
	if pageRR.Code != http.StatusOK {
		t.Fatalf("GET %s status=%d body=%s", path, pageRR.Code, pageRR.Body.String())
	}
	return extractCSRFFromBody(t, pageRR.Body.String()), getReq
}

func backupWebPost(t *testing.T, router *mux.Router, getReq *http.Request, path string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for _, c := range getReq.Cookies() {
		req.AddCookie(c)
	}
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	return rr
}

func backupWebForm(csrf string, fields map[string]string) url.Values {
	form := url.Values{}
	for k, v := range fields {
		form.Set(k, v)
	}
	form.Set("csrf_token", csrf)
	return form
}

func assertNoBackupWebSecrets(t *testing.T, body string) {
	t.Helper()
	for _, secret := range []string{backupWebPassword, "v1:"} {
		if strings.Contains(body, secret) {
			t.Fatalf("response body leaks %q", secret)
		}
	}
}

func seedBackupWebDestination(t *testing.T, db *database.DB, sealer *backup.Sealer, bin string, name, location string) int64 {
	t.Helper()
	svc := backup.NewService(db, sealer, backup.Restic{Bin: bin})
	d, err := svc.Create(backup.DestinationInput{
		Name:     name,
		Type:     backup.DestinationTypeLocal,
		Location: location,
		Password: backupWebPassword,
	})
	if err != nil {
		t.Fatalf("seed destination: %v", err)
	}
	return d.ID
}

func TestBackupWebList(t *testing.T) {
	sealer := newBackupWebSealer(t)
	bin := writeBackupWebRestic(t, "exit 0")
	root, store, db := newBackupWeb(t, sealer, bin)
	location := filepath.Join(t.TempDir(), "repo")
	seedBackupWebDestination(t, db, sealer, bin, "primary", location)

	rr := httptest.NewRecorder()
	root.ServeHTTP(rr, authenticatedRequest(t, store, http.MethodGet, "/backups", ""))
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	assertNoBackupWebSecrets(t, body)
	for _, want := range []string{"Backup Destinations", ">primary<", location, "never tested", `href="/backups"`, `href="/backups/1/edit"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("page missing %q", want)
		}
	}
	if !strings.Contains(body, "Add destination") || !strings.Contains(body, `type="password" name="password"`) {
		t.Fatal("expected create form with password input")
	}
	if strings.Contains(body, "Backups are disabled") {
		t.Fatal("disabled state shown for an enabled service")
	}
}

func TestBackupWebCreate(t *testing.T) {
	sealer := newBackupWebSealer(t)
	bin := writeBackupWebRestic(t, "exit 0")
	root, store, _ := newBackupWeb(t, sealer, bin)
	location := filepath.Join(t.TempDir(), "repo")

	csrf, getReq := backupWebCSRF(t, root, store, "/backups")
	form := backupWebForm(csrf, map[string]string{
		"name":     "newrepo",
		"type":     "local",
		"location": location,
		"password": backupWebPassword,
	})
	rr := backupWebPost(t, root, getReq, "/backups", form)
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("create status=%d body=%s", rr.Code, rr.Body.String())
	}
	if loc := rr.Header().Get("Location"); !strings.Contains(loc, "notice=") {
		t.Fatalf("create redirect=%q", loc)
	}

	pageRR := httptest.NewRecorder()
	root.ServeHTTP(pageRR, authenticatedRequest(t, store, http.MethodGet, "/backups", ""))
	if pageRR.Code != http.StatusOK {
		t.Fatalf("list status=%d", pageRR.Code)
	}
	body := pageRR.Body.String()
	assertNoBackupWebSecrets(t, body)
	if !strings.Contains(body, "newrepo") || !strings.Contains(body, location) {
		t.Fatal("created destination not listed")
	}
}

func TestBackupWebCreateValidation(t *testing.T) {
	sealer := newBackupWebSealer(t)
	root, store, _ := newBackupWeb(t, sealer, writeBackupWebRestic(t, "exit 0"))

	csrf, getReq := backupWebCSRF(t, root, store, "/backups")
	form := backupWebForm(csrf, map[string]string{"name": "", "type": "local", "location": "/tmp/x", "password": backupWebPassword})
	rr := backupWebPost(t, root, getReq, "/backups", form)
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("status=%d", rr.Code)
	}
	loc := rr.Header().Get("Location")
	if !strings.Contains(loc, "error=") {
		t.Fatalf("expected error redirect, got %q", loc)
	}
}

func TestBackupWebEditKeepsSecrets(t *testing.T) {
	sealer := newBackupWebSealer(t)
	capture := filepath.Join(t.TempDir(), "env.txt")
	bin := writeBackupWebRestic(t, "env > "+capture+"\nexit 0")
	root, store, db := newBackupWeb(t, sealer, bin)
	location := filepath.Join(t.TempDir(), "repo")
	id := seedBackupWebDestination(t, db, sealer, bin, "primary", location)

	csrf, getReq := backupWebCSRF(t, root, store, "/backups/1/edit")

	form := backupWebForm(csrf, map[string]string{
		"name":     "renamed",
		"type":     "local",
		"location": location,
		"password": "",
		"region":   "",
	})
	rr := backupWebPost(t, root, getReq, "/backups/1", form)
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("update status=%d body=%s", rr.Code, rr.Body.String())
	}
	if loc := rr.Header().Get("Location"); !strings.Contains(loc, "notice=") {
		t.Fatalf("update redirect=%q", loc)
	}

	svc := backup.NewService(db, sealer, backup.Restic{Bin: bin})
	if _, err := svc.Test(context.Background(), id); err != nil {
		t.Fatalf("test after edit: %v", err)
	}
	env, err := os.ReadFile(capture)
	if err != nil {
		t.Fatalf("read captured env: %v", err)
	}
	if !strings.Contains(string(env), "RESTIC_PASSWORD="+backupWebPassword) {
		t.Fatal("stored password was not kept through an edit with a blank secret field")
	}
}

func TestBackupWebUpdateDuplicateName(t *testing.T) {
	sealer := newBackupWebSealer(t)
	bin := writeBackupWebRestic(t, "exit 0")
	root, store, db := newBackupWeb(t, sealer, bin)
	location := filepath.Join(t.TempDir(), "repo")
	seedBackupWebDestination(t, db, sealer, bin, "primary", location)
	seedBackupWebDestination(t, db, sealer, bin, "second", location)

	csrf, getReq := backupWebCSRF(t, root, store, "/backups/2/edit")
	form := backupWebForm(csrf, map[string]string{
		"name":     "primary",
		"type":     "local",
		"location": location,
		"password": "",
	})
	rr := backupWebPost(t, root, getReq, "/backups/2", form)
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("update status=%d body=%s", rr.Code, rr.Body.String())
	}
	loc := rr.Header().Get("Location")
	u, err := url.Parse(loc)
	if err != nil {
		t.Fatalf("parse redirect %q: %v", loc, err)
	}
	if msg := u.Query().Get("error"); !strings.Contains(msg, "already exists") {
		t.Fatalf("expected duplicate-name error banner, redirect=%q", loc)
	}

	svc := backup.NewService(db, sealer, backup.Restic{Bin: bin})
	d, err := svc.Get(2)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if d.Name != "second" {
		t.Fatalf("name changed after rejected rename: %q", d.Name)
	}
}

func TestBackupWebEditPageNeverPrefillsSecrets(t *testing.T) {
	sealer := newBackupWebSealer(t)
	bin := writeBackupWebRestic(t, "exit 0")
	root, store, db := newBackupWeb(t, sealer, bin)
	location := filepath.Join(t.TempDir(), "repo")
	seedBackupWebDestination(t, db, sealer, bin, "primary", location)

	rr := httptest.NewRecorder()
	root.ServeHTTP(rr, authenticatedRequest(t, store, http.MethodGet, "/backups/1/edit", ""))
	if rr.Code != http.StatusOK {
		t.Fatalf("edit status=%d body=%s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	assertNoBackupWebSecrets(t, body)
	if !strings.Contains(body, `value="primary"`) || !strings.Contains(body, "leave blank to keep the current password") {
		t.Fatal("edit form must prefill non-secret fields and hint that secrets stay blank")
	}
	if idx := strings.Index(body, `name="password"`); idx >= 0 {
		if end := strings.Index(body[idx:], ">"); end >= 0 {
			if strings.Contains(body[idx:idx+end], "value=") {
				t.Fatal("password input must never be prefilled")
			}
		}
	}
}

func TestBackupWebTestAndInit(t *testing.T) {
	sealer := newBackupWebSealer(t)
	okBin := writeBackupWebRestic(t, "exit 0")
	root, store, db := newBackupWeb(t, sealer, okBin)
	location := filepath.Join(t.TempDir(), "repo")
	seedBackupWebDestination(t, db, sealer, okBin, "primary", location)

	csrf, getReq := backupWebCSRF(t, root, store, "/backups")

	rr := backupWebPost(t, root, getReq, "/backups/1/test", backupWebForm(csrf, nil))
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("test status=%d body=%s", rr.Code, rr.Body.String())
	}
	if loc := rr.Header().Get("Location"); !strings.Contains(loc, "notice=Repository+test+passed") {
		t.Fatalf("test redirect=%q", loc)
	}

	pageRR := httptest.NewRecorder()
	root.ServeHTTP(pageRR, authenticatedRequest(t, store, http.MethodGet, "/backups", ""))
	body := pageRR.Body.String()
	assertNoBackupWebSecrets(t, body)
	if !strings.Contains(body, "badge-success") || !strings.Contains(body, ">ok<") {
		t.Fatal("expected successful test badge on the list page")
	}

	rr = backupWebPost(t, root, getReq, "/backups/1/init", backupWebForm(csrf, nil))
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("init status=%d body=%s", rr.Code, rr.Body.String())
	}
	if loc := rr.Header().Get("Location"); !strings.Contains(loc, "notice=Repository+initialized") {
		t.Fatalf("init redirect=%q", loc)
	}

	failBin := writeBackupWebRestic(t, "echo 'Fatal: no config' >&2\nexit 1")
	failRoot, failStore, failDB := newBackupWeb(t, sealer, failBin)
	seedBackupWebDestination(t, failDB, sealer, failBin, "broken", location)
	failCSRF, failGet := backupWebCSRF(t, failRoot, failStore, "/backups")
	rr = backupWebPost(t, failRoot, failGet, "/backups/1/test", backupWebForm(failCSRF, nil))
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("failing test status=%d body=%s", rr.Code, rr.Body.String())
	}
	if loc := rr.Header().Get("Location"); !strings.Contains(loc, "error=") || !strings.Contains(loc, "unreachable") {
		t.Fatalf("failing test redirect=%q", loc)
	}
}

func TestBackupWebInitFailure(t *testing.T) {
	sealer := newBackupWebSealer(t)
	failBin := writeBackupWebRestic(t, "echo 'Fatal: repository already exists' >&2\nexit 1")
	root, store, db := newBackupWeb(t, sealer, failBin)
	location := filepath.Join(t.TempDir(), "repo")
	seedBackupWebDestination(t, db, sealer, failBin, "primary", location)

	csrf, getReq := backupWebCSRF(t, root, store, "/backups")
	rr := backupWebPost(t, root, getReq, "/backups/1/init", backupWebForm(csrf, nil))
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("init status=%d body=%s", rr.Code, rr.Body.String())
	}
	loc := rr.Header().Get("Location")
	if !strings.Contains(loc, "error=") || !strings.Contains(loc, url.QueryEscape("Fatal: repository already exists")) {
		t.Fatalf("init failure must redirect with the scrubbed restic message, got %q", loc)
	}
	if strings.Contains(loc, backupWebPassword) {
		t.Fatal("init failure redirect must not carry secrets")
	}

	// The message renders as an error banner on the Backups page.
	pageRR := httptest.NewRecorder()
	root.ServeHTTP(pageRR, authenticatedRequest(t, store, http.MethodGet, "/backups?error="+url.QueryEscape("restic init: Fatal: repository already exists"), ""))
	body := pageRR.Body.String()
	assertNoBackupWebSecrets(t, body)
	if !strings.Contains(body, "Fatal: repository already exists") {
		t.Fatal("init failure message not rendered on the page")
	}
}

func TestBackupWebDelete(t *testing.T) {
	sealer := newBackupWebSealer(t)
	bin := writeBackupWebRestic(t, "exit 0")
	root, store, db := newBackupWeb(t, sealer, bin)
	location := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(location, 0750); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(location, "keep-me")
	if err := os.WriteFile(marker, []byte("repo data"), 0640); err != nil {
		t.Fatal(err)
	}
	seedBackupWebDestination(t, db, sealer, bin, "primary", location)

	csrf, getReq := backupWebCSRF(t, root, store, "/backups")
	rr := backupWebPost(t, root, getReq, "/backups/1/delete", backupWebForm(csrf, nil))
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("delete status=%d body=%s", rr.Code, rr.Body.String())
	}

	pageRR := httptest.NewRecorder()
	root.ServeHTTP(pageRR, authenticatedRequest(t, store, http.MethodGet, "/backups", ""))
	body := pageRR.Body.String()
	if strings.Contains(body, ">primary<") || strings.Contains(body, location) {
		t.Fatal("deleted destination still listed")
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("repository data must survive destination delete: %v", err)
	}
}

func TestBackupWebCSRFRejected(t *testing.T) {
	sealer := newBackupWebSealer(t)
	bin := writeBackupWebRestic(t, "exit 0")
	root, store, db := newBackupWeb(t, sealer, bin)
	location := filepath.Join(t.TempDir(), "repo")
	seedBackupWebDestination(t, db, sealer, bin, "primary", location)

	_, getReq := backupWebCSRF(t, root, store, "/backups")
	paths := []string{"/backups", "/backups/1", "/backups/1/test", "/backups/1/init", "/backups/1/delete"}
	for _, path := range paths {
		for _, token := range []string{"wrong", ""} {
			form := url.Values{}
			if token != "" {
				form.Set("csrf_token", token)
			}
			rr := backupWebPost(t, root, getReq, path, form)
			if rr.Code != http.StatusForbidden {
				t.Fatalf("POST %s with token %q: status=%d", path, token, rr.Code)
			}
		}
	}
}

func TestBackupWebDisabled(t *testing.T) {
	sealer := newBackupWebSealer(t)
	bin := writeBackupWebRestic(t, "exit 0")
	db := testutil.TestDB(t)

	sealed, err := sealer.Seal(backupWebPassword)
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	if err := db.CreateBackupDestination(&models.BackupDestination{
		Name:           "primary",
		Type:           backup.DestinationTypeLocal,
		Location:       filepath.Join(t.TempDir(), "repo"),
		SealedPassword: sealed,
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	store := testutil.TestSessionStore(t)
	w := web.New(db, nil, nil, nil, store, auth.NewLoginRateLimiter(), testutil.TestAuthConfig(), testutil.TestServerConfig(), false, t.TempDir(), backup.NewService(db, nil, backup.Restic{Bin: bin}))
	root := mux.NewRouter()
	webRouter := root.NewRoute().Subrouter()
	webRouter.Use(auth.SessionMiddleware(store))
	w.RegisterRoutes(webRouter)

	rr := httptest.NewRecorder()
	root.ServeHTTP(rr, authenticatedRequest(t, store, http.MethodGet, "/backups", ""))
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	assertNoBackupWebSecrets(t, body)
	if !strings.Contains(body, "Backups are disabled") || !strings.Contains(body, "HERMES_BACKUP_KEY") {
		t.Fatal("disabled explanation missing")
	}
	if !strings.Contains(body, ">primary<") {
		t.Fatal("existing destinations must stay listed when disabled")
	}
	if strings.Contains(body, "Create destination") || strings.Contains(body, "/test") || strings.Contains(body, "/backups/1/edit") || strings.Contains(body, "/backups/1/init") {
		t.Fatal("create form and key-requiring action buttons must be hidden when disabled")
	}
	if !strings.Contains(body, `action="/backups/1/delete"`) || !strings.Contains(body, ">Delete<") {
		t.Fatal("delete form must be rendered when disabled")
	}

	csrf, getReq := backupWebCSRF(t, root, store, "/backups")
	rr = backupWebPost(t, root, getReq, "/backups", backupWebForm(csrf, map[string]string{
		"name": "other", "type": "local", "location": "/tmp/x", "password": backupWebPassword,
	}))
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("disabled create status=%d", rr.Code)
	}
	if loc := rr.Header().Get("Location"); !strings.Contains(loc, "error=") || !strings.Contains(loc, "disabled") {
		t.Fatalf("disabled create redirect=%q", loc)
	}

	rr = backupWebPost(t, root, getReq, "/backups/1/delete", backupWebForm(csrf, nil))
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("disabled delete status=%d body=%s", rr.Code, rr.Body.String())
	}
	if loc := rr.Header().Get("Location"); !strings.Contains(loc, "notice=") {
		t.Fatalf("disabled delete redirect=%q", loc)
	}
	left, err := db.ListBackupDestinations()
	if err != nil {
		t.Fatalf("list after delete: %v", err)
	}
	if len(left) != 0 {
		t.Fatalf("destination still present after disabled delete: %v", left)
	}
}
