package monitor_test

import (
	"errors"
	"testing"

	"github.com/hermes-scheduler/hermes/internal/models"
	"github.com/hermes-scheduler/hermes/internal/monitor"
)

func TestBackupRunResultNamesReceiverQuota(t *testing.T) {
	run := &models.BackupRun{ID: 3, Status: models.BackupRunStatusFailed,
		Error: models.ReceiverQuotaExceeded + " (used 1.0 GiB of 1.0 GiB)"}
	plan := &models.BackupPlan{ID: 1, Name: "nightly"}
	want := "Run 3 failed: receiver quota exceeded (used 1.0 GiB of 1.0 GiB). See the run log."
	// The second call is the startup evaluation, which has no error.
	for _, runErr := range []error{errors.New(run.Error), nil} {
		got := monitor.BackupRunResult(plan, run, runErr)
		if got.Level != monitor.Crit || got.Message != want {
			t.Fatalf("result = %+v", got)
		}
	}
}
