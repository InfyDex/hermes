package web

import (
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/models"
)

const (
	// lockFresh is restic's own limit for a stale lock. A running backup
	// writes a new lock every 5 minutes, however long it takes.
	lockFresh = 30 * time.Minute
	// defaultUsageTTL limits how often a repository is walked.
	defaultUsageTTL = 5 * time.Minute
	// baselineGap is how long nobody may have looked before the growth
	// of an upload is counted afresh: it may be another upload by then.
	baselineGap = time.Hour
)

// receiveActivity is what is happening to one repository.
type receiveActivity struct {
	Uploading, Checking bool
	Growth              usageGrowth
}

// usageGrowth is how much a repository grew since it was first measured
// during an upload; Since is zero while there is nothing to compare.
type usageGrowth struct {
	Bytes int64
	Since time.Time
}

// Text describes the activity for the page.
func (a receiveActivity) Text() string {
	switch {
	case a.Checking:
		return "receiver check running"
	case !a.Uploading:
		return "idle"
	case a.Growth.Since.IsZero():
		return "upload in progress"
	default:
		return "upload in progress, " + formatBytes(a.Growth.Bytes) + " more since " + a.Growth.Since.Local().Format("Jan 2 15:04")
	}
}

// receiveActivity tells from the lock files, without the repository
// password, whether the repository is in use. Peers only lock it to
// back up: they restore and list with --no-lock.
func (w *Web) receiveActivity(repo *models.ReceiveRepo, dir string) receiveActivity {
	// Without a shared password the receiver's check takes no lock.
	if repo.SealedRepoPassword != "" && w.receive.Checking != nil && w.receive.Checking(repo) {
		return receiveActivity{Checking: true}
	}
	locked, err := freshLock(dir)
	if err != nil {
		log.Printf("web: locks of receive repository %q: %v", repo.Username, err)
	}
	return receiveActivity{Uploading: locked}
}

// freshLock reports whether the repository has a lock that is not stale.
func freshLock(repoDir string) (bool, error) {
	entries, err := os.ReadDir(filepath.Join(repoDir, "locks"))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		// A lock is named by its SHA-256, like every repository file.
		if len(e.Name()) != 64 || !e.Type().IsRegular() {
			continue
		}
		info, err := e.Info()
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, err
		}
		if time.Since(info.ModTime()) < lockFresh {
			return true, nil
		}
	}
	return false, nil
}

// usageCache keeps backup.RepoUsage, which walks the whole repository,
// from running on every request. Only the first request for a repository
// waits for it; later ones get the last result while it is remeasured.
type usageCache struct {
	ttl     time.Duration
	mu      sync.Mutex
	entries map[string]*usageEntry
}

type usageEntry struct {
	first sync.Once

	// The rest is guarded by usageCache.mu.
	used       int64
	last       time.Time
	err        error
	measured   time.Time
	refreshing bool

	baseline     int64
	since, asked time.Time
}

func (c *usageCache) entry(dir string) *usageEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.entries[dir]
	if e == nil {
		e = &usageEntry{}
		c.entries[dir] = e
	}
	return e
}

func (c *usageCache) get(dir string) (int64, time.Time, error) {
	e := c.entry(dir)
	e.first.Do(func() { c.measure(dir, e) })
	c.mu.Lock()
	defer c.mu.Unlock()
	if !e.refreshing && time.Since(e.measured) >= c.ttl {
		e.refreshing = true
		go c.measure(dir, e)
	}
	return e.used, e.last, e.err
}

func (c *usageCache) measure(dir string, e *usageEntry) {
	used, last, err := backup.RepoUsage(dir)
	c.mu.Lock()
	defer c.mu.Unlock()
	e.used, e.last, e.err, e.measured, e.refreshing = used, last, err, time.Now(), false
}

// growth records whether an upload is running and returns how much the
// repository grew since it was first measured during it.
func (c *usageCache) growth(dir string, uploading bool) usageGrowth {
	e := c.entry(dir)
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	stale := now.Sub(e.asked) > baselineGap
	e.asked = now
	if !uploading {
		e.since = time.Time{}
		return usageGrowth{}
	}
	if e.since.IsZero() || stale {
		// An older size would count what was uploaded before now, so
		// wait for the remeasurement.
		e.since = time.Time{}
		if now.Sub(e.measured) < c.ttl {
			e.baseline, e.since = e.used, e.measured
		}
		return usageGrowth{}
	}
	// A prune in between can shrink the repository.
	return usageGrowth{Bytes: max(e.used-e.baseline, 0), Since: e.since}
}

// receiveProgress is what the receive page polls.
func (w *Web) receiveProgress(wr http.ResponseWriter, r *http.Request) {
	if w.receive == nil {
		http.NotFound(wr, r)
		return
	}
	peers, err := w.receivePeers()
	if err != nil {
		receiveWebError(wr, r, err)
		return
	}
	type progress struct {
		ID       int64  `json:"id"`
		Activity string `json:"activity"`
		Used     string `json:"used"`
	}
	out := make([]progress, 0, len(peers))
	for _, p := range peers {
		used := "unknown"
		if p.UsageKnown {
			used = formatBytes(p.UsedBytes)
		}
		out = append(out, progress{ID: p.ID, Activity: p.Activity.Text(), Used: used})
	}
	wr.Header().Set("Content-Type", "application/json")
	wr.Header().Set("Cache-Control", "no-store")
	if err := json.NewEncoder(wr).Encode(out); err != nil {
		log.Printf("web: receive progress: %v", err)
	}
}
