package web

import (
	"errors"
	"html/template"
	"net/http"
	"net/http/httptest"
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
	w.render(errWriter{httptest.NewRecorder()}, "dashboard", map[string]interface{}{"Title": "t"})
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