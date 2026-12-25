package backup_test

import (
	"context"
	"strings"
	"testing"

	"github.com/hermes-scheduler/hermes/internal/models"
)

// writePartialRestic writes a fake restic whose backup exits with
// backupExit and whose other calls exit with forgetExit. It records its
// calls in dir/calls and prints dir/stdout.txt and dir/stderr.txt.
func writePartialRestic(t *testing.T, dir, backupExit, forgetExit string) string {
	t.Helper()
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$*\" >> \"" + dir + "/calls\"\n" +
		"cat \"" + dir + "/stdout.txt\"\n" +
		"cat \"" + dir + "/stderr.txt\" >&2\n" +
		"if [ \"$1\" = \"backup\" ]; then exit " + backupExit + "; fi\n" +
		"exit " + forgetExit + "\n"
	return writeScript(t, dir, "restic", script)
}

func TestRunPlanIncompleteSnapshot(t *testing.T) {
	const stderr = "error: open /srv/data/secret: permission denied " + testPassword + "\n"
	tests := []struct {
		name       string
		exit       string
		forgetExit string
		stdout     string
		wantOK     bool
		wantInWarn []string
	}{
		{"snapshot saved", "3", "0", runSummaryLine + "\n", true,
			[]string{"could not be read", "permission denied", "[redacted]"}},
		{"retention fails too", "3", "1", runSummaryLine + "\n", true,
			[]string{"could not be read", "; restic forget:"}},
		{"no summary", "3", "0", "", false, nil},
		{"summary without snapshot", "3", "0", `{"message_type":"summary","files_new":1}` + "\n", false, nil},
		{"other exit code", "1", "0", runSummaryLine + "\n", false, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			f := newRunFixture(t, dir, writePartialRestic(t, dir, tc.exit, tc.forgetExit))
			setResticOutput(t, dir, tc.stdout, stderr)
			plan := seedRunPlan(t, f, func(p *models.BackupPlan) {
				p.Retention = models.BackupRetention{KeepLast: 2}
			})

			run, err := f.svc.RunPlan(context.Background(), plan.ID)
			stored, getErr := f.db.GetBackupRun(run.ID)
			if getErr != nil {
				t.Fatalf("GetBackupRun: %v", getErr)
			}
			assertNoSecrets(t, "run error", stored.Error)
			assertNoSecrets(t, "run warning", stored.Warning)
			assertNoSecrets(t, "run log", readFileOrFatal(t, stored.LogPath))
			forgot := strings.Contains(readFileOrFatal(t, dir+"/calls"), "forget ")

			if !tc.wantOK {
				if err == nil || stored.Status != models.BackupRunStatusFailed || stored.SnapshotID != "" || forgot {
					t.Fatalf("err = %v, run = %+v, forgot = %v; want a plain failure", err, stored, forgot)
				}
				return
			}
			if err != nil || stored.Status != models.BackupRunStatusOK || stored.Error != "" {
				t.Fatalf("err = %v, run = %+v; want ok", err, stored)
			}
			if stored.SnapshotID != "ab12cd34" || stored.FilesNew != 3 || stored.BytesTotal != 204800 {
				t.Errorf("stats not recorded: %+v", stored)
			}
			if !forgot {
				t.Error("retention did not run")
			}
			for _, want := range tc.wantInWarn {
				if !strings.Contains(stored.Warning, want) {
					t.Errorf("warning = %q, want it to contain %q", stored.Warning, want)
				}
			}
		})
	}
}
