package monitor_test

import (
	"testing"
	"time"

	"github.com/hermes-scheduler/hermes/internal/models"
	"github.com/hermes-scheduler/hermes/internal/monitor"
)

func TestReceiveRepoResult(t *testing.T) {
	now := time.Now()
	recent, old := now.Add(-24*time.Hour), now.Add(-15*24*time.Hour)
	repo := models.ReceiveRepo{ID: 7, CreatedAt: old}
	for name, tc := range map[string]struct {
		status string
		lastOK *time.Time
		level  monitor.Level
		report bool
	}{
		"ok":                   {models.ReceiveCheckOK, &recent, monitor.OK, true},
		"failed":               {models.ReceiveCheckFailed, &recent, monitor.Crit, true},
		"locked briefly":       {models.ReceiveCheckLocked, &recent, "", false},
		"locked for long":      {models.ReceiveCheckLocked, &old, monitor.Warn, true},
		"locked since created": {models.ReceiveCheckLocked, nil, monitor.Warn, true},
	} {
		r, report := monitor.ReceiveRepoResult("edge", repo,
			models.ReceiveMaintenance{Status: tc.status, CheckedAt: now, LastOKAt: tc.lastOK, Message: "secret detail"})
		if report != tc.report || r.Level != tc.level || r.Key != "receive-repo:7:maintenance" {
			t.Errorf("%s: %+v, report %v", name, r, report)
		}
		if r.Message == "secret detail" {
			t.Errorf("%s: the alert quotes tool output", name)
		}
	}
}
