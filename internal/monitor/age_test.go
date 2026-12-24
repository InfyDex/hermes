package monitor

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/hermes-scheduler/hermes/internal/database"
	"github.com/hermes-scheduler/hermes/internal/models"
)

func addPlan(t *testing.T, db *database.DB, name string, destID int64, enabled bool) *models.BackupPlan {
	t.Helper()
	p := &models.BackupPlan{Name: name, DestinationID: destID, Sources: []string{"/src"}, CronExpr: "0 0 2 * * *", Enabled: enabled}
	if err := db.CreateBackupPlan(p); err != nil {
		t.Fatal(err)
	}
	return p
}

func addDestination(t *testing.T, db *database.DB, name, location string) int64 {
	t.Helper()
	d := &models.BackupDestination{Name: name, Type: "local", Location: location, SealedPassword: "x"}
	if err := db.CreateBackupDestination(d); err != nil {
		t.Fatal(err)
	}
	return d.ID
}

func addRun(t *testing.T, db *database.DB, planID int64, at time.Time, status models.BackupRunStatus, added int64) {
	t.Helper()
	r := &models.BackupRun{PlanID: planID, StartedAt: at, Status: models.BackupRunStatusRunning}
	if err := db.CreateBackupRun(r); err != nil {
		t.Fatal(err)
	}
	r.Status, r.BytesAdded = status, added
	r.FinishedAt.Time, r.FinishedAt.Valid = at, true
	if err := db.UpdateBackupRun(r); err != nil {
		t.Fatal(err)
	}
}

func TestBackupAge(t *testing.T) {
	db := newDB(t)
	dest := addDestination(t, db, "d", t.TempDir())
	now := time.Now().UTC().Add(100 * time.Hour) // every plan is 100h old

	fresh := addPlan(t, db, "fresh", dest, true)
	addRun(t, db, fresh.ID, now.Add(-time.Hour), models.BackupRunStatusOK, 0)
	stale := addPlan(t, db, "stale", dest, true)
	addRun(t, db, stale.ID, now.Add(-72*time.Hour), models.BackupRunStatusOK, 0)
	addRun(t, db, stale.ID, now.Add(-time.Hour), models.BackupRunStatusFailed, 0)
	never := addPlan(t, db, "never", dest, true)
	addPlan(t, db, "disabled", dest, false)
	lenient := addPlan(t, db, "lenient", dest, true)

	results, err := BackupAge{
		Store:      db,
		PlanMaxAge: map[int64]time.Duration{lenient.ID: 200 * time.Hour},
		Now:        func() time.Time { return now },
	}.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]Level{}
	for _, r := range results {
		got[r.Key] = r.Level
	}
	want := map[int64]Level{fresh.ID: OK, stale.ID: Crit, never.ID: Crit, lenient.ID: OK}
	if len(got) != len(want) {
		t.Errorf("results = %+v, the disabled plan must be absent", results)
	}
	for id, level := range want {
		key := fmt.Sprintf("backup-plan:%d:age", id)
		if got[key] != level {
			t.Errorf("%s = %q, want %q", key, got[key], level)
		}
	}
}

func TestBackupAgeNewPlanAndGlobalDefault(t *testing.T) {
	db := newDB(t)
	addPlan(t, db, "new", addDestination(t, db, "d", t.TempDir()), true)
	results, err := BackupAge{Store: db}.Run(context.Background())
	if err != nil || len(results) != 1 || results[0].Level != OK {
		t.Fatalf("new plan = %+v, %v", results, err)
	}
	results, err = BackupAge{Store: db, MaxAge: time.Nanosecond}.Run(context.Background())
	if err != nil || len(results) != 1 || results[0].Level != Crit {
		t.Fatalf("short max age = %+v, %v", results, err)
	}
	db.Close()
	if _, err := (BackupAge{Store: db}).Run(context.Background()); err == nil {
		t.Error("closed database: no error")
	}
}
