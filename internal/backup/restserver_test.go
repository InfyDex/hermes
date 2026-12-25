package backup_test

// The receive server tests run this test binary as a fake rest-server
// (TestFakeRestServer), so they need no real binary.

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/database"
	"github.com/hermes-scheduler/hermes/internal/models"
	"github.com/hermes-scheduler/hermes/internal/testutil"
)

// TestFakeRestServer is not a test: it is the fake rest-server process.
// It records its arguments and environment, listens on the unix socket
// and checks basic auth against the htpasswd file.
func TestFakeRestServer(t *testing.T) {
	record := os.Getenv("HERMES_FAKE_REST_LOG")
	if record == "" {
		return
	}
	args := os.Args
	for i, a := range args {
		if a == "--" {
			args = args[i+1:]
			break
		}
	}
	flags := map[string]string{}
	for i := 0; i+1 < len(args); i++ {
		flags[args[i]] = args[i+1]
	}
	f, err := os.OpenFile(record, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		os.Exit(2)
	}
	fmt.Fprintf(f, "%s env=%s\n", strings.Join(args, " "), strings.Join(os.Environ(), ","))
	f.Close()

	htpasswd, err := os.ReadFile(flags["--htpasswd-file"])
	if err != nil {
		os.Exit(2)
	}
	user, hash, _ := strings.Cut(strings.TrimSpace(string(htpasswd)), ":")
	l, err := net.Listen("unix", strings.TrimPrefix(flags["--listen"], "unix:"))
	if err != nil {
		os.Exit(2)
	}
	fmt.Println("fake listening")
	http.Serve(l, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, _ := r.BasicAuth()
		if u != user || bcrypt.CompareHashAndPassword([]byte(hash), []byte(p)) != nil {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/crash") {
			os.Exit(1)
		}
		io.WriteString(w, r.URL.Path)
	}))
	os.Exit(0)
}

func fakeRestServer(t *testing.T) (bin, record string) {
	t.Helper()
	dir := t.TempDir()
	bin, record = filepath.Join(dir, "rest-server"), filepath.Join(dir, "record")
	script := fmt.Sprintf("#!/bin/sh\nHERMES_FAKE_REST_LOG='%s' exec '%s' -test.run='^TestFakeRestServer$' -- \"$@\"\n", record, os.Args[0])
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return bin, record
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func captureLog(t *testing.T) *lockedBuffer {
	t.Helper()
	buf := &lockedBuffer{}
	old := log.Writer()
	log.SetOutput(buf)
	t.Cleanup(func() { log.SetOutput(old) })
	return buf
}

func addReceiveRepo(t *testing.T, db *database.DB, user, password string, quota int64) *models.ReceiveRepo {
	t.Helper()
	peer := &models.Peer{NodeID: "node-" + user, Name: user, Address: "http://" + user, PeerSecret: "s"}
	if err := db.UpsertPeer(peer); err != nil {
		t.Fatalf("UpsertPeer: %v", err)
	}
	if err := db.SetPeerPairKey(peer.ID, "key-"+user); err != nil {
		t.Fatal(err)
	}
	sealed, err := newTestSealer(t, testKey).Seal(password)
	if err != nil {
		t.Fatal(err)
	}
	r := &models.ReceiveRepo{PeerID: peer.ID, Username: user, RepoName: "main", QuotaBytes: quota, SealedRestPassword: sealed,
		SecretFingerprint: database.ReceiveFingerprint("key-" + user)}
	if err := db.CreateReceiveRepo(r); err != nil {
		t.Fatalf("CreateReceiveRepo: %v", err)
	}
	return r
}

// newReceiveServer returns a server on a loopback port that is stopped
// when the test ends.
func newReceiveServer(t *testing.T, db *database.DB, cfg backup.ReceiveConfig) *backup.ReceiveServer {
	t.Helper()
	if cfg.DataDir == "" {
		cfg.DataDir = filepath.Join(t.TempDir(), "receive")
	}
	if cfg.Listen == "" {
		cfg.Listen = "127.0.0.1:0"
	}
	s := backup.NewReceiveServer(db, newTestSealer(t, testKey), cfg)
	t.Cleanup(s.Stop)
	return s
}

func mustSync(t *testing.T, s *backup.ReceiveServer) {
	t.Helper()
	if err := s.Sync(); err != nil {
		t.Fatalf("Sync: %v", err)
	}
}

// restDo sends a request, retrying while the instance is still starting
// (503), and returns the status and body.
func restDo(t *testing.T, client *http.Client, method, url, user, password string) (int, string) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		req, err := http.NewRequest(method, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.SetBasicAuth(user, password)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, url, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusServiceUnavailable || time.Now().After(deadline) {
			return resp.StatusCode, string(body)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func starts(t *testing.T, record string) []string {
	t.Helper()
	data, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func TestReceiveServerSupervisesPerPeerInstances(t *testing.T) {
	t.Setenv("HERMES_BACKUP_KEY", testKey)
	logs := captureLog(t)
	bin, record := fakeRestServer(t)
	db := testutil.TestDB(t)
	alpha := addReceiveRepo(t, db, "alpha", "alpha-secret-pw", 1234)
	beta := addReceiveRepo(t, db, "beta", "beta-secret-pw", 0)
	s := newReceiveServer(t, db, backup.ReceiveConfig{Binary: bin})

	mustSync(t, s)
	if s.Addr() != nil {
		t.Fatal("listening although receiving is disabled")
	}
	if err := db.SetReceiveEnabled(true); err != nil {
		t.Fatal(err)
	}
	mustSync(t, s)
	base := "http://" + s.Addr().String()
	get := func(path, user, pw string) (int, string) {
		t.Helper()
		return restDo(t, http.DefaultClient, "GET", base+path, user, pw)
	}

	if code, body := get("/alpha/main/config", "alpha", "alpha-secret-pw"); code != 200 || body != "/alpha/main/config" {
		t.Fatalf("alpha = %d %q", code, body)
	}
	if code, _ := get("/beta/main/", "beta", "beta-secret-pw"); code != 200 {
		t.Fatalf("beta = %d", code)
	}
	for path, want := range map[string]int{
		"/alpha/main/config":             401, // beta's credentials
		"/gamma/main/config":             401,
		"/":                              401,
		"/beta/../alpha/main/config":     404,
		"/beta/%2e%2e/alpha/main/config": 404,
		"/beta/..%2falpha/main/config":   404,
		"/alpha//main/config":            404,
	} {
		if code, _ := get(path, "beta", "beta-secret-pw"); code != want {
			t.Errorf("%s as beta = %d, want %d", path, code, want)
		}
	}

	lines := starts(t, record)
	if len(lines) != 2 {
		t.Fatalf("starts = %q", lines)
	}
	for _, line := range lines {
		for _, flag := range []string{"--append-only", "--private-repos", "--path", "--htpasswd-file", "--listen unix:"} {
			if !strings.Contains(line, flag) {
				t.Errorf("missing %s in %q", flag, line)
			}
		}
		if strings.Contains(line, "secret-pw") || strings.Contains(line, testKey) {
			t.Errorf("secret passed to the process: %q", line)
		}
		if isAlpha := strings.Contains(line, "/receive/alpha "); isAlpha != strings.Contains(line, "--max-size 1234") {
			t.Errorf("quota flag wrong: %q", line)
		}
	}
	if !strings.HasSuffix(s.RepoDir(alpha), filepath.Join("receive", "alpha", "alpha", "main")) {
		t.Errorf("RepoDir = %s", s.RepoDir(alpha))
	}

	// Unchanged repositories are left running.
	mustSync(t, s)
	if n := len(starts(t, record)); n != 2 {
		t.Fatalf("restarted without a change: %d starts", n)
	}
	// A new password restarts that instance only.
	sealed, err := newTestSealer(t, testKey).Seal("alpha-new-pw")
	if err != nil {
		t.Fatal(err)
	}
	alpha.SealedRestPassword = sealed
	if err := db.UpdateReceiveRepo(alpha); err != nil {
		t.Fatal(err)
	}
	mustSync(t, s)
	if code, _ := get("/alpha/x", "alpha", "alpha-new-pw"); code != 200 {
		t.Fatalf("new password = %d", code)
	}
	if code, _ := get("/alpha/x", "alpha", "alpha-secret-pw"); code != 401 {
		t.Fatalf("old password = %d", code)
	}
	if n := len(starts(t, record)); n != 3 {
		t.Fatalf("starts after password change = %d", n)
	}

	// A crashed process is restarted by the next sync.
	req, _ := http.NewRequest("GET", base+"/beta/crash", nil)
	req.SetBasicAuth("beta", "beta-secret-pw")
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != 503 {
		t.Fatalf("crashing request = %v, %v", resp, err)
	} else {
		resp.Body.Close()
	}
	deadline := time.Now().Add(20 * time.Second)
	for len(starts(t, record)) < 4 {
		if time.Now().After(deadline) {
			t.Fatal("crashed instance not restarted")
		}
		time.Sleep(20 * time.Millisecond)
		mustSync(t, s)
	}
	if code, _ := get("/beta/x", "beta", "beta-secret-pw"); code != 200 {
		t.Fatalf("after crash = %d", code)
	}

	if err := s.Restart("beta"); err != nil {
		t.Fatal(err)
	}
	if code, _ := get("/beta/x", "beta", "beta-secret-pw"); code != 200 || len(starts(t, record)) != 5 {
		t.Fatalf("after Restart = %d, %d starts", code, len(starts(t, record)))
	}

	if err := db.DeleteReceiveRepo(beta.ID); err != nil {
		t.Fatal(err)
	}
	mustSync(t, s)
	if code, _ := get("/beta/x", "beta", "beta-secret-pw"); code != 401 {
		t.Fatalf("removed user = %d", code)
	}

	if err := db.SetReceiveEnabled(false); err != nil {
		t.Fatal(err)
	}
	mustSync(t, s)
	if s.Addr() != nil {
		t.Fatal("still listening after disable")
	}
	if _, err := http.Get(base + "/alpha/"); err == nil {
		t.Fatal("port still open")
	}

	if err := db.SetReceiveEnabled(true); err != nil {
		t.Fatal(err)
	}
	s.Stop()
	mustSync(t, s)
	if s.Addr() != nil {
		t.Fatal("Sync restarted a stopped server")
	}
	if out := logs.String(); strings.Contains(out, "secret-pw") || strings.Contains(out, "new-pw") {
		t.Errorf("password logged: %s", out)
	} else if !strings.Contains(out, "rest-server[alpha]: ") {
		t.Errorf("process output not logged: %s", out)
	}
}

func TestReceiveServerErrors(t *testing.T) {
	captureLog(t)
	bin, _ := fakeRestServer(t)
	db := testutil.TestDB(t)
	if err := db.SetReceiveEnabled(true); err != nil {
		t.Fatal(err)
	}

	noKey := backup.NewReceiveServer(db, nil, backup.ReceiveConfig{Listen: "127.0.0.1:0"})
	if err := noKey.Sync(); err == nil || noKey.Addr() != nil {
		t.Fatalf("without a key: %v", err)
	}
	for name, cfg := range map[string]backup.ReceiveConfig{
		"listen": {Listen: "256.0.0.1:bad"},
		"tls":    {TLSCert: "/nonexistent", TLSKey: "/nonexistent"},
	} {
		s := newReceiveServer(t, db, cfg)
		if err := s.Sync(); err == nil || s.Addr() != nil {
			t.Errorf("%s: err = %v", name, err)
		}
	}

	// One broken repository does not hold back another.
	bad := addReceiveRepo(t, db, "bad", "pw-bad", 0)
	other, err := newTestSealer(t, strings.Repeat("z", 32)).Seal("x")
	if err != nil {
		t.Fatal(err)
	}
	bad.SealedRestPassword = other
	if err := db.UpdateReceiveRepo(bad); err != nil {
		t.Fatal(err)
	}
	addReceiveRepo(t, db, "long", strings.Repeat("p", 100), 0) // over bcrypt's limit
	addReceiveRepo(t, db, "good", "pw-good", 0)
	s := newReceiveServer(t, db, backup.ReceiveConfig{Binary: bin})
	err = s.Sync()
	if err == nil || !strings.Contains(err.Error(), `"bad"`) || !strings.Contains(err.Error(), `"long"`) {
		t.Fatalf("err = %v", err)
	}
	if code, _ := restDo(t, http.DefaultClient, "GET", "http://"+s.Addr().String()+"/good/", "good", "pw-good"); code != 200 {
		t.Fatalf("good = %d", code)
	}

	missing := newReceiveServer(t, db, backup.ReceiveConfig{Binary: filepath.Join(t.TempDir(), "nope")})
	if err := missing.Sync(); err == nil || !strings.Contains(err.Error(), "start rest-server") {
		t.Fatalf("missing binary: %v", err)
	}

	// The data directory cannot be created below a file.
	file := filepath.Join(t.TempDir(), "file")
	writeFile(t, file, "x")
	blocked := newReceiveServer(t, db, backup.ReceiveConfig{Binary: bin, DataDir: file})
	if err := blocked.Sync(); err == nil {
		t.Fatal("no error for an unusable data directory")
	}

	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Sync(); err == nil {
		t.Fatal("no error from a closed store")
	}
}

func TestReceiveServerRunServesTLS(t *testing.T) {
	logs := captureLog(t)
	bin, _ := fakeRestServer(t)
	db := testutil.TestDB(t)
	addReceiveRepo(t, db, "alpha", "pw", 0)
	if err := db.SetReceiveEnabled(true); err != nil {
		t.Fatal(err)
	}
	certFile, keyFile, pool := selfSigned(t)
	s := newReceiveServer(t, db, backup.ReceiveConfig{Binary: bin, TLSCert: certFile, TLSKey: keyFile})

	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		s.Run(stop, 10*time.Millisecond)
		close(done)
	}()
	deadline := time.Now().Add(20 * time.Second)
	for s.Addr() == nil {
		if time.Now().After(deadline) {
			t.Fatal("Run did not start the server")
		}
		time.Sleep(10 * time.Millisecond)
	}
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}}
	if code, _ := restDo(t, client, "GET", "https://"+s.Addr().String()+"/alpha/", "alpha", "pw"); code != 200 {
		t.Fatalf("https = %d", code)
	}

	// An error repeated by every sync is logged once.
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	const prefix = "Warning: backup receive server: "
	deadline = time.Now().Add(20 * time.Second)
	for !strings.Contains(logs.String(), prefix) {
		if time.Now().After(deadline) {
			t.Fatal("no warning logged")
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	close(stop)
	<-done
	// A sync that overlaps the close may fail differently from the later
	// ones, so only repeats of one message are wrong.
	seen := map[string]bool{}
	for _, line := range strings.Split(logs.String(), "\n") {
		_, msg, ok := strings.Cut(line, prefix)
		if ok && seen[msg] {
			t.Errorf("warning repeated: %s", msg)
		}
		seen[msg] = seen[msg] || ok
	}
}

func selfSigned(t *testing.T) (certFile, keyFile string, pool *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certFile, keyFile = filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	writeFile(t, certFile, string(certPEM))
	writeFile(t, keyFile, string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})))
	pool = x509.NewCertPool()
	pool.AppendCertsFromPEM(certPEM)
	return certFile, keyFile, pool
}

func TestSecuringRotatesReceiveCredential(t *testing.T) {
	captureLog(t)
	bin, _ := fakeRestServer(t)
	db := testutil.TestDB(t)
	if err := db.SetReceiveEnabled(true); err != nil {
		t.Fatal(err)
	}
	peer := &models.Peer{NodeID: "a", Name: "a", Address: "http://a.test", PeerSecret: "s"}
	if err := db.UpsertPeer(peer); err != nil {
		t.Fatal(err)
	}
	secure := func(key string) {
		t.Helper()
		if err := db.SetPeerPairKey(peer.ID, key); err != nil {
			t.Fatal(err)
		}
		peer.PairKey = key
	}
	s := newReceiveServer(t, db, backup.ReceiveConfig{Binary: bin})
	p := &backup.Provisioner{Store: db, Sealer: newTestSealer(t, testKey), BaseURL: "http://r.test", Sync: s.Sync}
	provision := func() backup.ReceiveGrant {
		t.Helper()
		g, err := p.Provision(*peer, nil)
		if err != nil {
			t.Fatal(err)
		}
		return *g
	}
	try := func(g backup.ReceiveGrant) int {
		t.Helper()
		code, _ := restDo(t, http.DefaultClient, "GET",
			"http://"+s.Addr().String()+"/"+g.Username+"/main/config", g.Username, g.Password)
		return code
	}

	secure("key-one")
	old := provision()
	if code := try(old); code != 200 {
		t.Fatalf("first credential = %d", code)
	}
	repo, err := db.GetReceiveRepoByPeer(peer.ID)
	if err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(s.RepoDir(repo), "config")
	if err := os.MkdirAll(filepath.Dir(data), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(data, []byte("kept"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Securing alone shuts the old password out at the next sync.
	secure("key-two")
	mustSync(t, s)
	if code := try(old); code != 401 {
		t.Fatalf("old credential after securing = %d", code)
	}

	fresh := provision()
	if fresh.Username != old.Username || fresh.URL != old.URL || fresh.Password == old.Password {
		t.Fatal("want the same repository with a new password")
	}
	if code := try(fresh); code != 200 {
		t.Fatalf("new credential = %d", code)
	}
	if code := try(old); code != 401 {
		t.Fatalf("old credential = %d", code)
	}
	if again := provision(); again != fresh {
		t.Fatal("rotated again without a new pair key")
	}
	if got, err := os.ReadFile(data); err != nil || string(got) != "kept" {
		t.Fatalf("repository data = %q, %v", got, err)
	}
}
