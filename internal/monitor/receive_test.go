package monitor

import (
	"testing"
	"time"

	"github.com/hermes-scheduler/hermes/internal/models"
)

func TestReceiveCheckResult(t *testing.T) {
	now := time.Now()
	repo := models.ReceiveRepo{PeerID: 3, CreatedAt: now.Add(-30 * 24 * time.Hour)}
	for _, c := range []struct {
		status string
		lastOK time.Time
		level  Level
		report bool
	}{
		{models.ReceiveCheckOK, now, OK, true},
		{models.ReceiveCheckFailed, now, Crit, true},
		{models.ReceiveCheckSkipped, time.Time{}, "", false},
		{models.ReceiveCheckLocked, now.Add(-time.Hour), "", false},
		{models.ReceiveCheckLocked, now.Add(-8 * 24 * time.Hour), Warn, true},
		{models.ReceiveCheckLocked, time.Time{}, Warn, true}, // never checked
	} {
		check := models.ReceiveCheck{Status: c.status, Message: "secret detail", CheckedAt: now, LastOKAt: c.lastOK}
		r, report := ReceiveCheckResult("edith", repo, check)
		if r.Level != c.level || report != c.report || r.Key != "receive-repo:3:check" || r.Message == check.Message {
			t.Errorf("%s since %v = %+v, %v", c.status, c.lastOK, r, report)
		}
	}
}

func TestReceiveCheckResultIntegrityOnly(t *testing.T) {
	now := time.Now()
	repo := models.ReceiveRepo{PeerID: 3}
	for status, level := range map[string]Level{models.ReceiveCheckOK: OK, models.ReceiveCheckFailed: Crit} {
		full := models.ReceiveCheck{Status: status, CheckedAt: now, LastOKAt: now}
		partial := full
		partial.IntegrityOnly = true
		a, _ := ReceiveCheckResult("edith", repo, full)
		b, report := ReceiveCheckResult("edith", repo, partial)
		if !report || b.Level != level || b.Key != a.Key || b.Message == a.Message {
			t.Errorf("%s = %+v, %v; full %+v", status, b, report, a)
		}
	}
}
