package notifier

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hermes-scheduler/hermes/internal/config"
	"github.com/hermes-scheduler/hermes/internal/database"
)

// closedPort returns a local port with nothing listening on it.
func closedPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	return port
}

func TestRecordAlert(t *testing.T) {
	db, err := database.New(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	n := New(db, &config.NotifyConfig{}, "", "")
	if err := n.Record("error", "CRITICAL: x", "msg"); err != nil {
		t.Fatal(err)
	}
	got, err := db.GetUnreadNotifications()
	if err != nil || len(got) != 1 || got[0].Level != "error" || got[0].Message != "CRITICAL: x - msg" {
		t.Fatalf("notifications = %+v, %v", got, err)
	}
}

func TestDeliverAlert(t *testing.T) {
	var body string
	status := http.StatusNoContent
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		w.WriteHeader(status)
	}))
	defer srv.Close()

	cfg := &config.NotifyConfig{DiscordWebhookURL: srv.URL}
	n := New(nil, cfg, "", "node")
	for _, level := range []string{"success", "warning", "error"} {
		if err := n.Deliver(level, "title", "the message"); err != nil {
			t.Fatal(err)
		}
	}
	if !strings.Contains(body, "the message") || !strings.Contains(body, "Hermes - node") {
		t.Errorf("payload = %s", body)
	}

	status = http.StatusInternalServerError
	if err := n.Deliver("error", "t", "m"); err == nil {
		t.Error("want error for a 500")
	}

	// One channel working is enough.
	status = http.StatusNoContent
	cfg.SMTPHost, cfg.SMTPUser, cfg.SMTPPort = "127.0.0.1", "u@example.com", closedPort(t)
	if err := n.Deliver("error", "t", "m"); err != nil {
		t.Errorf("partial failure = %v, want nil", err)
	}

	cfg.DiscordWebhookURL = "http://127.0.0.1:1/api/webhooks/secret-token"
	cfg.SMTPPass = "smtp-password"
	err := n.Deliver("error", "t", "m")
	if err == nil {
		t.Fatal("want error when every channel fails")
	}
	for _, secret := range []string{"secret-token", "smtp-password"} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("error leaks %q: %v", secret, err)
		}
	}
}
