package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gorilla/mux"

	"github.com/hermes-scheduler/hermes/internal/api"
	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/database"
	"github.com/hermes-scheduler/hermes/internal/testutil"
)

const (
	backupAPIKey       = "0123456789abcdef0123456789abcdef"
	backupAPIPassword  = "repo-passw0rd-never-leaked"
	backupAPIAccessKey = "AKIAPIEXAMPLEACCESSKEY12"
	backupAPISecretKey = "secret-key-never-leaked-42"
)

func newBackupTestRouter(t *testing.T, svc *backup.Service) *mux.Router {
	t.Helper()
	root := mux.NewRouter()
	api.RegisterBackupRoutes(root, svc)
	return root
}

func newBackupTestService(t *testing.T, bin string) (*mux.Router, *database.DB, *backup.Service) {
	t.Helper()
	db := testutil.TestDB(t)
	sealer, err := backup.NewSealer(backupAPIKey)
	if err != nil {
		t.Fatalf("NewSealer: %v", err)
	}
	svc := backup.NewService(db, sealer, backup.Restic{Bin: bin})
	return newBackupTestRouter(t, svc), db, svc
}

func writeBackupFakeRestic(t *testing.T, script string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "restic")
	body := "#!/bin/sh\n" + script + "\n"
	if err := os.WriteFile(path, []byte(body), 0755); err != nil {
		t.Fatal(err)
	}
	return path
}

func backupRequest(t *testing.T, method, path string, body interface{}) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	switch value := body.(type) {
	case nil:
	case string:
		buf.WriteString(value)
	default:
		if err := json.NewEncoder(&buf).Encode(value); err != nil {
			t.Fatalf("encode request body: %v", err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	return req
}

func backupLocalInput(name, location string) backup.DestinationInput {
	return backup.DestinationInput{
		Name:     name,
		Type:     backup.DestinationTypeLocal,
		Location: location,
		Password: backupAPIPassword,
	}
}

func decodeBackupMap(t *testing.T, rr *httptest.ResponseRecorder) map[string]interface{} {
	t.Helper()
	var out map[string]interface{}
	if err := json.NewDecoder(rr.Body).Decode(&out); err != nil {
		t.Fatalf("decode response: %v (body=%s)", err, rr.Body.String())
	}
	return out
}

func assertNoBackupSecrets(t *testing.T, body string) {
	t.Helper()
	for _, secret := range []string{backupAPIPassword, backupAPIAccessKey, backupAPISecretKey, "v1:"} {
		if strings.Contains(body, secret) {
			t.Fatalf("response body leaks %q: %s", secret, body)
		}
	}
}

func TestBackupDestinationCRUD(t *testing.T) {
	bin := writeBackupFakeRestic(t, "exit 0")
	root, _, _ := newBackupTestService(t, bin)
	location := filepath.Join(t.TempDir(), "repo")

	rr := httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodPost, "/backups/destinations", backupLocalInput("primary", location)))
	if rr.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", rr.Code, rr.Body.String())
	}
	assertNoBackupSecrets(t, rr.Body.String())
	created := decodeBackupMap(t, rr)
	if created["name"] != "primary" || created["type"] != "local" || created["location"] != location {
		t.Fatalf("created=%v", created)
	}
	if created["has_password"] != true || created["has_access_key"] != false || created["has_secret_key"] != false {
		t.Fatalf("has_* flags=%v", created)
	}
	id := int64(created["id"].(float64))

	rr = httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodGet, "/backups/destinations", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("list status=%d body=%s", rr.Code, rr.Body.String())
	}
	assertNoBackupSecrets(t, rr.Body.String())
	var listed []interface{}
	if err := json.NewDecoder(rr.Body).Decode(&listed); err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 {
		t.Fatalf("listed=%v", listed)
	}

	path := fmt.Sprintf("/backups/destinations/%d", id)
	rr = httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodGet, path, nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("get status=%d body=%s", rr.Code, rr.Body.String())
	}
	assertNoBackupSecrets(t, rr.Body.String())

	update := backupLocalInput("renamed", location)
	update.Password = ""
	rr = httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodPut, path, update))
	if rr.Code != http.StatusOK {
		t.Fatalf("update status=%d body=%s", rr.Code, rr.Body.String())
	}
	assertNoBackupSecrets(t, rr.Body.String())
	updated := decodeBackupMap(t, rr)
	if updated["name"] != "renamed" || updated["has_password"] != true {
		t.Fatalf("updated=%v", updated)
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

func TestBackupDestinationValidation(t *testing.T) {
	bin := writeBackupFakeRestic(t, "exit 0")
	root, _, _ := newBackupTestService(t, bin)
	location := filepath.Join(t.TempDir(), "repo")

	cases := []struct {
		name string
		body interface{}
	}{
		{"missing name", backup.DestinationInput{Type: "local", Location: location, Password: backupAPIPassword}},
		{"bad type", backup.DestinationInput{Name: "x", Type: "ftp", Location: location, Password: backupAPIPassword}},
		{"relative local path", backup.DestinationInput{Name: "x", Type: "local", Location: "repo", Password: backupAPIPassword}},
		{"missing password", backup.DestinationInput{Name: "x", Type: "local", Location: location}},
		{"s3 without keys", backup.DestinationInput{Name: "x", Type: "s3", Location: "s3:https://s3.amazonaws.com/bucket/repo", Password: backupAPIPassword}},
		{"malformed json", `{"name":`},
		{"unknown field", `{"name":"x","bogus":1}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rr := httptest.NewRecorder()
			root.ServeHTTP(rr, backupRequest(t, http.MethodPost, "/backups/destinations", tc.body))
			if rr.Code != http.StatusBadRequest {
				t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
			}
			if err := decodeBackupMap(t, rr)["error"]; err == nil || err == "" {
				t.Fatalf("no error message in body: %s", rr.Body.String())
			}
		})
	}

	rr := httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodPost, "/backups/destinations", backupLocalInput("primary", location)))
	if rr.Code != http.StatusCreated {
		t.Fatalf("first create status=%d body=%s", rr.Code, rr.Body.String())
	}
	rr = httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodPost, "/backups/destinations", backupLocalInput("primary", location)))
	if rr.Code != http.StatusConflict {
		t.Fatalf("duplicate create status=%d body=%s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "error") {
		t.Fatalf("duplicate create body=%s", rr.Body.String())
	}

	rr = httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodPost, "/backups/destinations", backupLocalInput("other", location)))
	if rr.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", rr.Code, rr.Body.String())
	}
	id := int64(decodeBackupMap(t, rr)["id"].(float64))
	rr = httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodPut, fmt.Sprintf("/backups/destinations/%d", id), backupLocalInput("primary", location)))
	if rr.Code != http.StatusConflict {
		t.Fatalf("duplicate rename status=%d body=%s", rr.Code, rr.Body.String())
	}
	rr = httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodGet, fmt.Sprintf("/backups/destinations/%d", id), nil))
	if name := decodeBackupMap(t, rr)["name"]; name != "other" {
		t.Fatalf("name after rejected rename = %v, want other", name)
	}
	bad := backupLocalInput("bad", location+"/../repo")
	rr = httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodPut, fmt.Sprintf("/backups/destinations/%d", id), bad))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("bad update status=%d body=%s", rr.Code, rr.Body.String())
	}

	rr = httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodGet, "/backups/destinations/not-a-number", nil))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("invalid id status=%d body=%s", rr.Code, rr.Body.String())
	}
}

func TestBackupDestinationNotFound(t *testing.T) {
	bin := writeBackupFakeRestic(t, "exit 0")
	root, _, _ := newBackupTestService(t, bin)

	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		rr := httptest.NewRecorder()
		root.ServeHTTP(rr, backupRequest(t, method, "/backups/destinations/999", backupLocalInput("x", "/tmp/x")))
		if rr.Code != http.StatusNotFound {
			t.Fatalf("%s status=%d body=%s", method, rr.Code, rr.Body.String())
		}
	}
	for _, action := range []string{"test", "init"} {
		rr := httptest.NewRecorder()
		root.ServeHTTP(rr, backupRequest(t, http.MethodPost, "/backups/destinations/999/"+action, nil))
		if rr.Code != http.StatusNotFound {
			t.Fatalf("POST %s status=%d body=%s", action, rr.Code, rr.Body.String())
		}
	}
}

func TestBackupDestinationDisabled(t *testing.T) {
	bin := writeBackupFakeRestic(t, "exit 0")
	root, db, _ := newBackupTestService(t, bin)
	location := filepath.Join(t.TempDir(), "repo")

	rr := httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodPost, "/backups/destinations", backupLocalInput("primary", location)))
	if rr.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", rr.Code, rr.Body.String())
	}
	id := int64(decodeBackupMap(t, rr)["id"].(float64))

	disabled := backup.NewService(db, nil, backup.Restic{Bin: bin})
	disabledRoot := newBackupTestRouter(t, disabled)
	path := fmt.Sprintf("/backups/destinations/%d", id)

	for _, tc := range []struct {
		method string
		path   string
		body   interface{}
	}{
		{http.MethodPost, "/backups/destinations", backupLocalInput("other", location)},
		{http.MethodPut, path, backupLocalInput("renamed", location)},
		{http.MethodPost, path + "/test", nil},
		{http.MethodPost, path + "/init", nil},
	} {
		rr := httptest.NewRecorder()
		disabledRoot.ServeHTTP(rr, backupRequest(t, tc.method, tc.path, tc.body))
		if rr.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s %s status=%d body=%s", tc.method, tc.path, rr.Code, rr.Body.String())
		}
		if !strings.Contains(rr.Body.String(), "disabled") {
			t.Fatalf("%s %s body lacks clear message: %s", tc.method, tc.path, rr.Body.String())
		}
	}

	rr = httptest.NewRecorder()
	disabledRoot.ServeHTTP(rr, backupRequest(t, http.MethodGet, "/backups/destinations", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("disabled list status=%d body=%s", rr.Code, rr.Body.String())
	}
	rr = httptest.NewRecorder()
	disabledRoot.ServeHTTP(rr, backupRequest(t, http.MethodGet, path, nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("disabled get status=%d body=%s", rr.Code, rr.Body.String())
	}
	rr = httptest.NewRecorder()
	disabledRoot.ServeHTTP(rr, backupRequest(t, http.MethodDelete, path, nil))
	if rr.Code != http.StatusNoContent {
		t.Fatalf("disabled delete status=%d body=%s", rr.Code, rr.Body.String())
	}
}

func TestBackupDestinationTest(t *testing.T) {
	okBin := writeBackupFakeRestic(t, "exit 0")
	root, _, _ := newBackupTestService(t, okBin)
	location := filepath.Join(t.TempDir(), "repo")

	rr := httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodPost, "/backups/destinations", backupLocalInput("primary", location)))
	if rr.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", rr.Code, rr.Body.String())
	}
	id := int64(decodeBackupMap(t, rr)["id"].(float64))
	path := fmt.Sprintf("/backups/destinations/%d/test", id)

	rr = httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodPost, path, nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("test status=%d body=%s", rr.Code, rr.Body.String())
	}
	assertNoBackupSecrets(t, rr.Body.String())
	resp := decodeBackupMap(t, rr)
	if resp["outcome"] != string(backup.OutcomeOK) || resp["message"] != "" {
		t.Fatalf("test resp=%v", resp)
	}
	destination := resp["destination"].(map[string]interface{})
	if destination["last_test_ok"] != true {
		t.Fatalf("last_test_ok=%v", destination["last_test_ok"])
	}

	failBin := writeBackupFakeRestic(t, "echo 'Fatal: something broke' >&2\nexit 1")
	failRoot, _, _ := newBackupTestService(t, failBin)
	rr = httptest.NewRecorder()
	failRoot.ServeHTTP(rr, backupRequest(t, http.MethodPost, "/backups/destinations", backupLocalInput("broken", location)))
	if rr.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", rr.Code, rr.Body.String())
	}
	failID := int64(decodeBackupMap(t, rr)["id"].(float64))

	rr = httptest.NewRecorder()
	failRoot.ServeHTTP(rr, backupRequest(t, http.MethodPost, fmt.Sprintf("/backups/destinations/%d/test", failID), nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("test status=%d body=%s", rr.Code, rr.Body.String())
	}
	assertNoBackupSecrets(t, rr.Body.String())
	resp = decodeBackupMap(t, rr)
	if resp["outcome"] != string(backup.OutcomeUnreachable) {
		t.Fatalf("test resp=%v", resp)
	}
	if message, _ := resp["message"].(string); message == "" {
		t.Fatalf("unreachable test has no message: %v", resp)
	}
	destination = resp["destination"].(map[string]interface{})
	if destination["last_test_ok"] != false {
		t.Fatalf("last_test_ok=%v", destination["last_test_ok"])
	}
}

func TestBackupDestinationInit(t *testing.T) {
	okBin := writeBackupFakeRestic(t, "exit 0")
	root, _, _ := newBackupTestService(t, okBin)
	location := filepath.Join(t.TempDir(), "repo")

	rr := httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodPost, "/backups/destinations", backupLocalInput("primary", location)))
	if rr.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", rr.Code, rr.Body.String())
	}
	id := int64(decodeBackupMap(t, rr)["id"].(float64))

	rr = httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodPost, fmt.Sprintf("/backups/destinations/%d/init", id), nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("init status=%d body=%s", rr.Code, rr.Body.String())
	}
	assertNoBackupSecrets(t, rr.Body.String())
	if decodeBackupMap(t, rr)["initialized"] != true {
		t.Fatalf("init resp=%s", rr.Body.String())
	}

	failBin := writeBackupFakeRestic(t, "echo 'Fatal: cannot create config' >&2\nexit 1")
	failRoot, _, _ := newBackupTestService(t, failBin)
	rr = httptest.NewRecorder()
	failRoot.ServeHTTP(rr, backupRequest(t, http.MethodPost, "/backups/destinations", backupLocalInput("broken", location)))
	if rr.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", rr.Code, rr.Body.String())
	}
	failID := int64(decodeBackupMap(t, rr)["id"].(float64))

	rr = httptest.NewRecorder()
	failRoot.ServeHTTP(rr, backupRequest(t, http.MethodPost, fmt.Sprintf("/backups/destinations/%d/init", failID), nil))
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("init failure status=%d body=%s", rr.Code, rr.Body.String())
	}
	assertNoBackupSecrets(t, rr.Body.String())
}

func TestBackupTestSurvivesCanceledRequest(t *testing.T) {
	bin := writeBackupFakeRestic(t, "sleep 0.2\nexit 0")
	root, _, _ := newBackupTestService(t, bin)
	location := filepath.Join(t.TempDir(), "repo")

	rr := httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodPost, "/backups/destinations", backupLocalInput("primary", location)))
	if rr.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", rr.Code, rr.Body.String())
	}
	id := int64(decodeBackupMap(t, rr)["id"].(float64))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := backupRequest(t, http.MethodPost, fmt.Sprintf("/backups/destinations/%d/test", id), nil).WithContext(ctx)
	rr = httptest.NewRecorder()
	root.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("test status=%d body=%s", rr.Code, rr.Body.String())
	}
	resp := decodeBackupMap(t, rr)
	if resp["outcome"] != string(backup.OutcomeOK) {
		t.Fatalf("canceled request ctx must not cancel the test: resp=%v", resp)
	}
}

func TestBackupDeleteKeepsRepoData(t *testing.T) {
	bin := writeBackupFakeRestic(t, "exit 0")
	root, _, _ := newBackupTestService(t, bin)
	location := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(location, 0750); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(location, "keep-me")
	if err := os.WriteFile(marker, []byte("repo data"), 0640); err != nil {
		t.Fatal(err)
	}

	rr := httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodPost, "/backups/destinations", backupLocalInput("primary", location)))
	if rr.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", rr.Code, rr.Body.String())
	}
	id := int64(decodeBackupMap(t, rr)["id"].(float64))

	rr = httptest.NewRecorder()
	root.ServeHTTP(rr, backupRequest(t, http.MethodDelete, fmt.Sprintf("/backups/destinations/%d", id), nil))
	if rr.Code != http.StatusNoContent {
		t.Fatalf("delete status=%d body=%s", rr.Code, rr.Body.String())
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("repo data must survive destination delete: %v", err)
	}
}
