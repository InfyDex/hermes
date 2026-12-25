package backup_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/models"
)

type statusFleet struct {
	fakeFleet
	status *backup.ReceiveStatus
	err    error
}

func (f *statusFleet) ReceiveStatus(context.Context, int64) (*backup.ReceiveStatus, error) {
	return f.status, f.err
}

const refused = "Fatal: unable to save snapshot: server response unexpected: 507 Insufficient Storage (507)"

func TestRunPlanReceiverQuota(t *testing.T) {
	full := &backup.ReceiveStatus{Provisioned: true, QuotaBytes: 10 << 30, UsedBytes: 9<<30 + 1<<29}
	for name, tc := range map[string]struct {
		fleet  *statusFleet
		stderr string
		want   string
	}{
		"figures": {&statusFleet{status: full}, refused, "receiver quota exceeded (used 9.5 GiB of 10.0 GiB)"},
		"status unavailable": {&statusFleet{err: errors.New("unreachable")}, refused,
			"receiver quota exceeded"},
		"no quota set": {&statusFleet{status: &backup.ReceiveStatus{Provisioned: true}}, refused,
			"receiver quota exceeded"},
		"other failure": {&statusFleet{status: full}, "Fatal: disk on fire", "restic backup: Fatal: disk on fire"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			f := newRunFixture(t, dir, writeRecordingRestic(t, dir, 1))
			setResticOutput(t, dir, "", tc.stderr)
			f.svc.Fleet = tc.fleet
			d, err := f.svc.Create(fleetInput())
			if err != nil {
				t.Fatal(err)
			}
			plan := &models.BackupPlan{Name: "nightly", DestinationID: d.ID,
				Sources: []string{"/srv/data"}, CronExpr: "0 30 2 * * *"}
			if err := f.db.CreateBackupPlan(plan); err != nil {
				t.Fatal(err)
			}
			run, err := f.svc.RunPlan(context.Background(), plan.ID)
			if err == nil || run.Status != models.BackupRunStatusFailed || run.Error != tc.want {
				t.Fatalf("run = %+v, %v; want error %q", run, err, tc.want)
			}
			runLog := readFileOrFatal(t, run.LogPath)
			if !strings.Contains(runLog, "run failed: "+tc.want) || !strings.Contains(runLog, tc.stderr) {
				t.Fatalf("log = %s", runLog)
			}
		})
	}
}

func TestRunPlanNonFleet507IsNotAQuota(t *testing.T) {
	dir := t.TempDir()
	f := newRunFixture(t, dir, writeRecordingRestic(t, dir, 1))
	setResticOutput(t, dir, "", refused)
	plan := seedRunPlan(t, f, func(p *models.BackupPlan) { p.Sources = []string{filepath.Join(dir, "src")} })
	run, err := f.svc.RunPlan(context.Background(), plan.ID)
	if err == nil || !strings.Contains(run.Error, "507 Insufficient Storage") ||
		strings.Contains(run.Error, models.ReceiverQuotaExceeded) {
		t.Fatalf("run = %+v, %v", run, err)
	}
}
