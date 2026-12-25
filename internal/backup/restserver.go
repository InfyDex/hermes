package backup

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/hermes-scheduler/hermes/internal/models"
)

// ReceiveStore is what the receive server reads its desired state from.
type ReceiveStore interface {
	GetReceiveSettings() (models.ReceiveSettings, error)
	ListServedReceiveRepos() ([]models.ReceiveRepo, error)
}

// ReceiveConfig locates the receive server's data and listener.
type ReceiveConfig struct {
	// DataDir holds one directory per peer.
	DataDir string
	// Listen is the address peers connect to.
	Listen string
	// TLSCert and TLSKey serve HTTPS when both are set.
	TLSCert string
	TLSKey  string
	// Binary is the rest-server executable; empty means "rest-server"
	// from PATH.
	Binary string
}

// How long a rest-server gets to exit before it is killed.
const restServerStopTimeout = 5 * time.Second

// ReceiveServer supervises the rest-server processes that accept
// backups from Fleet peers.
//
// rest-server applies --max-size to everything below its --path, not to
// each repository, so a per-peer quota needs one instance per peer. Each
// instance is append-only, has private repositories, knows only its own
// peer and listens on a unix socket; a single reverse proxy owns the
// public address and routes on the first path segment, the user name.
type ReceiveServer struct {
	store  ReceiveStore
	sealer *Sealer
	cfg    ReceiveConfig

	mu      sync.Mutex
	stopped bool
	runDir  string // sockets and htpasswd files, outside DataDir
	seq     int
	peers   map[string]*restInstance
	proxy   *http.Server
	addr    net.Addr
}

type restInstance struct {
	fingerprint string
	cmd         *exec.Cmd
	done        chan struct{} // closed when the process has exited
	handler     http.Handler
}

func (i *restInstance) exited() bool {
	select {
	case <-i.done:
		return true
	default:
		return false
	}
}

// NewReceiveServer returns a stopped server; Sync starts it. A nil
// sealer (no backup key) keeps it off.
func NewReceiveServer(store ReceiveStore, sealer *Sealer, cfg ReceiveConfig) *ReceiveServer {
	if cfg.Binary == "" {
		cfg.Binary = "rest-server"
	}
	return &ReceiveServer{store: store, sealer: sealer, cfg: cfg, peers: map[string]*restInstance{}}
}

// RepoDir is where the repository's files are on disk. The user name
// appears twice: once as the peer's quota root and once as the private
// repository directory rest-server requires below it.
func (s *ReceiveServer) RepoDir(r *models.ReceiveRepo) string {
	return filepath.Join(s.cfg.DataDir, r.Username, r.Username, r.RepoName)
}

// Addr is the address the proxy is listening on, or nil when off.
func (s *ReceiveServer) Addr() net.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addr
}

// Run syncs now and every interval until stop is closed, so that
// settings changes take effect and crashed processes are restarted. An
// error is logged once until it changes.
func (s *ReceiveServer) Run(stop <-chan struct{}, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	last := ""
	for {
		msg := ""
		if err := s.Sync(); err != nil {
			msg = err.Error()
		}
		if msg != "" && msg != last {
			log.Printf("Warning: backup receive server: %s", msg)
		}
		last = msg
		select {
		case <-ticker.C:
		case <-stop:
			return
		}
	}
}

// Sync makes the running processes match the store: everything is off
// unless receiving is enabled; otherwise instances are started for new
// repositories, stopped for removed ones, and restarted when their
// password or quota changed or they exited. A failing repository does
// not hold back the others.
func (s *ReceiveServer) Sync() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sync()
}

// Restart restarts the instance of one user. rest-server counts usage
// when it starts and as it receives, so this is needed after data was
// pruned on disk for the quota to see the freed space.
func (s *ReceiveServer) Restart(username string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopInstance(username)
	return s.sync()
}

// Stop shuts the proxy and every process down for good.
func (s *ReceiveServer) Stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopped = true
	s.stopAll()
}

func (s *ReceiveServer) sync() error {
	if s.stopped {
		return nil
	}
	settings, err := s.store.GetReceiveSettings()
	if err != nil {
		return fmt.Errorf("read receive settings: %w", err)
	}
	if !settings.Enabled {
		s.stopAll()
		return nil
	}
	if s.sealer == nil {
		s.stopAll()
		return errors.New("receiving is enabled but HERMES_BACKUP_KEY is not set")
	}
	repos, err := s.store.ListServedReceiveRepos()
	if err != nil {
		return fmt.Errorf("list receive repositories: %w", err)
	}
	if err := s.startProxy(); err != nil {
		return err
	}

	var errs []error
	wanted := map[string]bool{}
	for _, repo := range repos {
		wanted[repo.Username] = true
		fingerprint := strconv.FormatInt(repo.QuotaBytes, 10) + " " + repo.SealedRestPassword
		if i := s.peers[repo.Username]; i != nil && i.fingerprint == fingerprint && !i.exited() {
			continue
		}
		s.stopInstance(repo.Username)
		i, err := s.startInstance(repo)
		if err != nil {
			errs = append(errs, fmt.Errorf("user %q: %w", repo.Username, err))
			continue
		}
		i.fingerprint = fingerprint
		s.peers[repo.Username] = i
	}
	for user := range s.peers {
		if !wanted[user] {
			s.stopInstance(user)
		}
	}
	return errors.Join(errs...)
}

func (s *ReceiveServer) startProxy() error {
	if s.proxy != nil {
		return nil
	}
	var tlsConfig *tls.Config
	if s.cfg.TLSCert != "" || s.cfg.TLSKey != "" {
		cert, err := tls.LoadX509KeyPair(s.cfg.TLSCert, s.cfg.TLSKey)
		if err != nil {
			return fmt.Errorf("load TLS certificate: %w", err)
		}
		tlsConfig = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	}
	runDir, err := os.MkdirTemp("", "hermes-rest-")
	if err != nil {
		return err
	}
	l, err := net.Listen("tcp", s.cfg.Listen)
	if err != nil {
		os.RemoveAll(runDir)
		return fmt.Errorf("listen: %w", err)
	}
	s.runDir, s.addr = runDir, l.Addr()
	// No read or write timeout: backup uploads and downloads are long.
	server := &http.Server{Handler: http.HandlerFunc(s.route), ReadHeaderTimeout: 30 * time.Second, TLSConfig: tlsConfig}
	s.proxy = server
	if tlsConfig != nil {
		go server.ServeTLS(l, "", "")
	} else {
		go server.Serve(l)
	}
	log.Printf("Receiving backups on %s", l.Addr())
	return nil
}

// route forwards a request to the instance of the user named by the
// first path segment. rest-server does the authentication.
func (s *ReceiveServer) route(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	if clean := path.Clean(p); p != clean && p != clean+"/" {
		http.NotFound(w, r)
		return
	}
	user, _, _ := strings.Cut(strings.TrimPrefix(p, "/"), "/")
	// Stopping waits for processes while holding the lock, so requests
	// may briefly queue here.
	s.mu.Lock()
	i := s.peers[user]
	s.mu.Unlock()
	if i == nil {
		w.Header().Set("WWW-Authenticate", `Basic realm="rest-server"`)
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	i.handler.ServeHTTP(w, r)
}

func (s *ReceiveServer) startInstance(repo models.ReceiveRepo) (*restInstance, error) {
	if !models.ValidReceiveName(repo.Username) {
		return nil, errors.New("unsafe user name")
	}
	password, err := s.sealer.Open(repo.SealedRestPassword)
	if err != nil {
		return nil, fmt.Errorf("open password: %w", err)
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return nil, fmt.Errorf("hash password: %w", err)
	}
	dataDir := filepath.Join(s.cfg.DataDir, repo.Username)
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, err
	}
	s.seq++
	base := filepath.Join(s.runDir, strconv.Itoa(s.seq))
	htpasswd, socket := base+".htpasswd", base+".sock"
	if err := os.WriteFile(htpasswd, []byte(repo.Username+":"+string(hash)+"\n"), 0o600); err != nil {
		return nil, err
	}

	args := []string{"--append-only", "--private-repos", "--path", dataDir,
		"--htpasswd-file", htpasswd, "--listen", "unix:" + socket}
	if repo.QuotaBytes > 0 {
		args = append(args, "--max-size", strconv.FormatInt(repo.QuotaBytes, 10))
	}
	cmd := exec.Command(s.cfg.Binary, args...)
	// rest-server needs none of Hermes' environment, which holds secrets.
	cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	out := prefixLog("rest-server[" + repo.Username + "]: ")
	cmd.Stdout, cmd.Stderr = out, out
	cmd.WaitDelay = restServerStopTimeout
	done := make(chan struct{})
	if err := startTied(cmd, func(err error) {
		log.Printf("rest-server[%s] exited: %v", repo.Username, err)
		close(done)
	}); err != nil {
		return nil, fmt.Errorf("start rest-server: %w", err)
	}

	dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}
	i := &restInstance{cmd: cmd, done: done, handler: &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme, pr.Out.URL.Host = "http", "rest-server"
			// Forward exactly the path that was routed on.
			pr.Out.URL.RawPath = ""
		},
		Transport: &http.Transport{DialContext: dial},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			log.Printf("Warning: backup receive proxy: %v", err)
			http.Error(w, "repository server unavailable", http.StatusServiceUnavailable)
		},
	}}
	return i, nil
}

func (s *ReceiveServer) stopInstance(user string) {
	i := s.peers[user]
	if i == nil {
		return
	}
	delete(s.peers, user)
	_ = i.cmd.Process.Signal(syscall.SIGTERM) // fails only if it already exited
	select {
	case <-i.done:
	case <-time.After(restServerStopTimeout):
		_ = i.cmd.Process.Kill()
		<-i.done
	}
}

func (s *ReceiveServer) stopAll() {
	for user := range s.peers {
		s.stopInstance(user)
	}
	if s.proxy == nil {
		return
	}
	s.proxy.Close()
	os.RemoveAll(s.runDir)
	s.proxy, s.addr, s.runDir = nil, nil, ""
}

// prefixLog writes a process's output to the server log.
type prefixLog string

func (p prefixLog) Write(b []byte) (int, error) {
	log.Printf("%s%s", string(p), strings.TrimRight(string(b), "\n"))
	return len(b), nil
}
