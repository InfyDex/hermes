package web

import (
	"bytes"
	"errors"
	"html/template"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type errWriter struct {
	http.ResponseWriter
}

func (errWriter) Write(p []byte) (int, error) {
	return 0, errors.New("write failed")
}

func newBareWeb(t *testing.T) *Web {
	t.Helper()
	w := &Web{templates: make(map[string]*template.Template)}
	w.loadTemplates()
	return w
}

func TestRenderUnknownTemplate(t *testing.T) {
	w := newBareWeb(t)
	rr := httptest.NewRecorder()
	w.render(rr, "missing-template", nil)
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("status=%d", rr.Code)
	}
}

func TestRenderTemplateExecutionError(t *testing.T) {
	w := newBareWeb(t)
	// The writer fails, so ExecuteTemplate returns an error and render
	// logs it instead of panicking.
	rec := httptest.NewRecorder()
	wr := errWriter{rec}

	var logBuf bytes.Buffer
	oldOut := log.Writer()
	log.SetOutput(&logBuf)
	t.Cleanup(func() { log.SetOutput(oldOut) })

	w.render(wr, "dashboard", map[string]interface{}{"Title": "t"})

	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("content-type=%q, want text/html set before execution", ct)
	}
	if !strings.Contains(logBuf.String(), "Template error") {
		t.Fatalf("expected template execution error to be logged, got %q", logBuf.String())
	}
}

func TestRenderPageNilDataWithoutSession(t *testing.T) {
	w := newBareWeb(t)
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	w.renderPage(rr, req, "dashboard", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d", rr.Code)
	}
	if ct := rr.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("content-type=%q", ct)
	}
}

func TestRenderLoginTemplateError(t *testing.T) {
	w := newBareWeb(t)
	wr := errWriter{httptest.NewRecorder()}
	w.renderLogin(wr, map[string]interface{}{"Title": "Sign In"})
	if wr.Header().Get("Content-Type") == "" {
		t.Fatal("expected content type header set before execution")
	}
}

func TestWebParseIDInvalid(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	if _, err := webParseID(req); err == nil {
		t.Fatal("expected error for missing id var")
	}
}

func TestSaveJobScriptAtomicSuccess(t *testing.T) {
	w := newBareWeb(t)
	w.scriptsDir = t.TempDir()

	path, err := w.saveJobScript(7, "echo one\r\necho two\r")
	if err != nil {
		t.Fatalf("saveJobScript: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(data) != "echo one\necho two\n" {
		t.Fatalf("content=%q", data)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if info.Mode().Perm() != 0700 {
		t.Fatalf("mode=%v", info.Mode().Perm())
	}
	entries, err := os.ReadDir(w.scriptsDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != filepath.Base(path) {
		t.Fatalf("unexpected scripts dir contents: %v", entries)
	}
}

func TestSaveJobScriptAtomicFailureKeepsOldScript(t *testing.T) {
	w := newBareWeb(t)
	w.scriptsDir = t.TempDir()

	target := filepath.Join(w.scriptsDir, "job_8_script.sh")
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	keep := filepath.Join(target, "keep.txt")
	if err := os.WriteFile(keep, []byte("keep"), 0600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	if _, err := w.saveJobScript(8, "echo new"); err == nil {
		t.Fatal("expected error when target path is an existing directory")
	}

	data, err := os.ReadFile(keep)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(data) != "keep" {
		t.Fatalf("existing script content changed: %q", data)
	}

	entries, err := os.ReadDir(w.scriptsDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".tmp-script-") {
			t.Fatalf("temp file left behind: %s", e.Name())
		}
	}
}
