package web

import (
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/hermes-scheduler/hermes/internal/database"
	"github.com/hermes-scheduler/hermes/internal/models"
)

const bytesPerGiB = 1 << 30

// ReceiveInfo is what the receive page needs from the running server.
type ReceiveInfo struct {
	// Listen is the address the receive server listens on.
	Listen string
	// URL is the base URL peers are told to back up to.
	URL string
	// Available is false without a backup key: nothing can be received.
	Available bool
	// RepoDir locates a repository on disk; see
	// backup.ReceiveServer.RepoDir.
	RepoDir func(*models.ReceiveRepo) string
	// Checking, if set, reports that this node's own check or prune is
	// working on the repository, which locks it like an upload does.
	Checking func(*models.ReceiveRepo) bool
	// UsageTTL is how long a measured size is reused; zero means
	// defaultUsageTTL.
	UsageTTL time.Duration
}

// SetReceive enables the receive page. Without it the page answers 404.
func (w *Web) SetReceive(info ReceiveInfo) {
	w.receive = &info
	ttl := info.UsageTTL
	if ttl == 0 {
		ttl = defaultUsageTTL
	}
	w.receiveUsage = &usageCache{ttl: ttl, entries: map[string]*usageEntry{}}
}

// receivePeer is one peer's row. It deliberately carries no field of
// the repository that holds a password or a fingerprint.
type receivePeer struct {
	ID                 int64
	Name               string
	QuotaGiB           string
	QuotaBytes         int64
	UsedBytes          int64
	UsageKnown         bool
	LastSnapshot       string
	PasswordShared     bool
	Retention          models.BackupRetention
	Check              *models.ReceiveCheck
	LastOK, LastPruned string
	Activity           receiveActivity
}

func (w *Web) receivePage(wr http.ResponseWriter, r *http.Request) {
	if w.receive == nil {
		http.NotFound(wr, r)
		return
	}
	settings, err := w.db.GetReceiveSettings()
	if err != nil {
		receiveWebError(wr, r, err)
		return
	}
	peers, err := w.receivePeers()
	if err != nil {
		receiveWebError(wr, r, err)
		return
	}
	w.renderPage(wr, r, "receive", map[string]interface{}{
		"Title":   "Receive backups",
		"Enabled": settings.Enabled,
		"Info":    w.receive,
		"Peers":   peers,
		"Error":   r.URL.Query().Get("error"),
		"Notice":  r.URL.Query().Get("notice"),
	})
}

func (w *Web) receivePeers() ([]receivePeer, error) {
	repos, err := w.db.ListReceiveRepos()
	if err != nil {
		return nil, err
	}
	var out []receivePeer
	for _, repo := range repos {
		p := receivePeer{
			ID:             repo.ID,
			Name:           fmt.Sprintf("#%d", repo.PeerID),
			QuotaBytes:     repo.QuotaBytes,
			PasswordShared: repo.SealedRepoPassword != "",
			Retention:      repo.Retention,
		}
		if repo.QuotaBytes > 0 {
			p.QuotaGiB = strconv.FormatFloat(float64(repo.QuotaBytes)/bytesPerGiB, 'f', -1, 64)
		}
		peer, err := w.db.GetPeer(repo.PeerID)
		if err != nil {
			return nil, err
		}
		if peer != nil {
			p.Name = peer.Name
		}
		if w.receive.RepoDir != nil {
			dir := w.receive.RepoDir(&repo)
			p.Activity = w.receiveActivity(&repo, dir)
			used, last, err := w.receiveUsage.get(dir)
			if err != nil {
				log.Printf("web: usage of receive repository %q: %v", repo.Username, err)
			} else {
				p.UsedBytes, p.UsageKnown, p.LastSnapshot = used, true, formatOptionalTime(last)
				p.Activity.Growth = w.receiveUsage.growth(dir, p.Activity.Uploading)
			}
		}
		if p.Check, err = w.db.GetReceiveCheck(repo.ID); err != nil {
			return nil, err
		}
		if p.Check != nil {
			p.LastOK, p.LastPruned = formatOptionalTime(p.Check.LastOKAt), formatOptionalTime(p.Check.PrunedAt)
		}
		out = append(out, p)
	}
	return out, nil
}

func (w *Web) receiveSettings(wr http.ResponseWriter, r *http.Request) {
	if !w.receivePost(wr, r) {
		return
	}
	enabled := r.FormValue("enabled") != ""
	if enabled && !w.receive.Available {
		receiveRedirect(wr, r, "error", "Set HERMES_BACKUP_KEY before enabling receiving.")
		return
	}
	if err := w.db.SetReceiveEnabled(enabled); err != nil {
		receiveWebError(wr, r, err)
		return
	}
	receiveRedirect(wr, r, "notice", "Settings saved, applied within 10 seconds.")
}

func (w *Web) receiveLimits(wr http.ResponseWriter, r *http.Request) {
	if !w.receivePost(wr, r) {
		return
	}
	id, err := webParseID(r)
	if err != nil {
		http.Error(wr, "invalid id", http.StatusBadRequest)
		return
	}
	quota, retention, err := receiveLimitsFromForm(r)
	if err != nil {
		receiveRedirect(wr, r, "error", err.Error())
		return
	}
	if err := w.db.UpdateReceiveRepoLimits(id, quota, retention); err != nil {
		receiveWebError(wr, r, err)
		return
	}
	receiveRedirect(wr, r, "notice", "Limits saved, applied within 10 seconds.")
}

// receivePost does what every POST of the receive page starts with.
func (w *Web) receivePost(wr http.ResponseWriter, r *http.Request) bool {
	if w.receive == nil {
		http.NotFound(wr, r)
		return false
	}
	if err := r.ParseForm(); err != nil {
		http.Error(wr, "bad request", http.StatusBadRequest)
		return false
	}
	return w.validateBackupCSRF(wr, r)
}

// receiveLimitsFromForm reads the quota, in GiB, and the retention. A
// blank field means none.
func receiveLimitsFromForm(r *http.Request) (quota int64, k models.BackupRetention, err error) {
	if v := strings.TrimSpace(r.FormValue("quota_gib")); v != "" {
		gib, err := strconv.ParseFloat(v, 64)
		bytes := gib * bytesPerGiB
		// The negated form also rejects NaN.
		if err != nil || !(bytes == 0 || bytes >= 1 && bytes < math.MaxInt64) {
			return 0, k, errors.New("The quota must be a positive number of GiB, or blank for no limit.")
		}
		quota = int64(bytes)
	}
	for _, f := range []struct {
		name string
		dst  *int
	}{
		{"keep_last", &k.KeepLast}, {"keep_daily", &k.KeepDaily}, {"keep_weekly", &k.KeepWeekly},
		{"keep_monthly", &k.KeepMonthly}, {"keep_yearly", &k.KeepYearly},
	} {
		v := strings.TrimSpace(r.FormValue(f.name))
		if v == "" {
			continue
		}
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return 0, k, errors.New("Retention counts must be whole numbers, 0 or more.")
		}
		*f.dst = n
	}
	return quota, k, nil
}

func receiveRedirect(wr http.ResponseWriter, r *http.Request, kind, message string) {
	http.Redirect(wr, r, "/receive?"+kind+"="+url.QueryEscape(message), http.StatusSeeOther)
}

func receiveWebError(wr http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, database.ErrReceiveRepoNotFound) {
		http.Error(wr, "not found", http.StatusNotFound)
		return
	}
	log.Printf("web: receive: %v", err)
	http.Error(wr, "receive operation failed", http.StatusInternalServerError)
}

// formatOptionalTime formats t, or returns "" if it never happened.
func formatOptionalTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Local().Format("2006-01-02 15:04:05")
}
