package database_test

import (
	"errors"
	"testing"
	"time"

	"github.com/hermes-scheduler/hermes/internal/database"
	"github.com/hermes-scheduler/hermes/internal/models"
	"github.com/hermes-scheduler/hermes/internal/testutil"
)

// seedPlanDestination creates a backup destination row and returns
// its id; plans may only reference existing destinations.
func seedPlanDestination(t *testing.T, db *database.DB) int64 {
	t.Helper()
	d := &models.BackupDestination{
		Name:     "seed-dest",
		Type:     "local",
		Location: t.TempDir(),
	}
	if err := db.CreateBackupDestination(d); err != nil {
		t.Fatalf("seed destination: %v", err)
	}
	return d.ID
}

func validBackupPlanRow() *models.BackupPlan {
	return &models.BackupPlan{
		Name:              "nightly",
		DestinationID:     7,
		Sources:           []string{"/srv/data", "/etc"},
		Excludes:          []string{"/srv/data/cache"},
		ExcludePresets:    []string{"node_modules", ".git"},
		CronExpr:          "0 30 2 * * *",
		Enabled:           true,
		BandwidthUpKbps:   512,
		BandwidthDownKbps: 2048,
		WindowStart:       "01:00",
		WindowEnd:         "05:00",
		Retention:         models.BackupRetention{KeepLast: 7, KeepDaily: 14, KeepWeekly: 8, KeepMonthly: 6, KeepYearly: 2},
	}
}

func TestBackupPlanCRUD(t *testing.T) {
	db := testutil.TestDB(t)

	p := validBackupPlanRow()
	p.DestinationID = seedPlanDestination(t, db)
	if err := db.CreateBackupPlan(p); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if p.ID == 0 {
		t.Fatal("expected ID to be set")
	}
	if p.CreatedAt.IsZero() || p.UpdatedAt.IsZero() {
		t.Fatalf("timestamps not set: %+v", p)
	}

	got, err := db.GetBackupPlan(p.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got == nil {
		t.Fatal("Get returned nil")
	}
	if got.Name != "nightly" || got.DestinationID != p.DestinationID || got.CronExpr != "0 30 2 * * *" || !got.Enabled {
		t.Fatalf("got = %+v", got)
	}
	if len(got.Sources) != 2 || got.Sources[0] != "/srv/data" || got.Sources[1] != "/etc" {
		t.Fatalf("sources = %v", got.Sources)
	}
	if len(got.Excludes) != 1 || got.Excludes[0] != "/srv/data/cache" {
		t.Fatalf("excludes = %v", got.Excludes)
	}
	if len(got.ExcludePresets) != 2 || got.ExcludePresets[0] != "node_modules" || got.ExcludePresets[1] != ".git" {
		t.Fatalf("exclude_presets = %v", got.ExcludePresets)
	}
	if got.BandwidthUpKbps != 512 || got.BandwidthDownKbps != 2048 {
		t.Fatalf("bandwidth = %d/%d", got.BandwidthUpKbps, got.BandwidthDownKbps)
	}
	if got.WindowStart != "01:00" || got.WindowEnd != "05:00" {
		t.Fatalf("window = %q/%q", got.WindowStart, got.WindowEnd)
	}
	wantRetention := models.BackupRetention{KeepLast: 7, KeepDaily: 14, KeepWeekly: 8, KeepMonthly: 6, KeepYearly: 2}
	if got.Retention != wantRetention {
		t.Fatalf("retention = %+v, want %+v", got.Retention, wantRetention)
	}

	missing, err := db.GetBackupPlan(9999)
	if err != nil || missing != nil {
		t.Fatalf("Get missing = (%v, %v), want (nil, nil)", missing, err)
	}

	time.Sleep(time.Millisecond)
	createdUpdatedAt := got.UpdatedAt
	got.Name = "nightly-v2"
	got.Sources = []string{"/srv/other"}
	got.Excludes = nil
	got.ExcludePresets = []string{".git"}
	got.CronExpr = "0 0 4 * * *"
	got.Enabled = false
	got.BandwidthUpKbps = 0
	got.BandwidthDownKbps = 0
	got.WindowStart = ""
	got.WindowEnd = ""
	got.Retention = models.BackupRetention{KeepLast: 3}
	if err := db.UpdateBackupPlan(got); err != nil {
		t.Fatalf("Update: %v", err)
	}
	updated, err := db.GetBackupPlan(p.ID)
	if err != nil {
		t.Fatalf("Get after update: %v", err)
	}
	if updated.Name != "nightly-v2" || updated.CronExpr != "0 0 4 * * *" || updated.Enabled {
		t.Fatalf("updated = %+v", updated)
	}
	if len(updated.Sources) != 1 || updated.Sources[0] != "/srv/other" {
		t.Fatalf("updated sources = %v", updated.Sources)
	}
	if len(updated.Excludes) != 0 {
		t.Fatalf("updated excludes = %v, want empty", updated.Excludes)
	}
	if len(updated.ExcludePresets) != 1 || updated.ExcludePresets[0] != ".git" {
		t.Fatalf("updated presets = %v", updated.ExcludePresets)
	}
	if updated.WindowStart != "" || updated.WindowEnd != "" {
		t.Fatalf("updated window = %q/%q", updated.WindowStart, updated.WindowEnd)
	}
	if updated.Retention != (models.BackupRetention{KeepLast: 3}) {
		t.Fatalf("updated retention = %+v", updated.Retention)
	}
	if !updated.UpdatedAt.After(createdUpdatedAt) {
		t.Fatalf("UpdatedAt not bumped: %v -> %v", createdUpdatedAt, updated.UpdatedAt)
	}

	if err := db.DeleteBackupPlan(p.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	gone, err := db.GetBackupPlan(p.ID)
	if err != nil || gone != nil {
		t.Fatalf("Get after delete = (%v, %v), want (nil, nil)", gone, err)
	}
	if err := db.DeleteBackupPlan(p.ID); err == nil {
		t.Fatal("expected error deleting a missing plan")
	}

	// UNIQUE name rejects duplicates with a typed error.
	other := validBackupPlanRow()
	other.Name = "weekly"
	other.DestinationID = p.DestinationID
	if err := db.CreateBackupPlan(other); err != nil {
		t.Fatalf("Create other: %v", err)
	}
	dup := validBackupPlanRow()
	dup.Name = "weekly"
	dup.DestinationID = p.DestinationID
	if err := db.CreateBackupPlan(dup); !errors.Is(err, database.ErrDuplicateName) {
		t.Fatalf("duplicate create = %v, want ErrDuplicateName", err)
	}

	// Renaming onto an existing name is rejected the same way.
	fresh := validBackupPlanRow()
	fresh.DestinationID = p.DestinationID
	if err := db.CreateBackupPlan(fresh); err != nil {
		t.Fatalf("Create fresh: %v", err)
	}
	fresh.Name = "weekly"
	if err := db.UpdateBackupPlan(fresh); !errors.Is(err, database.ErrDuplicateName) {
		t.Fatalf("duplicate rename = %v, want ErrDuplicateName", err)
	}

	// Updating a missing plan id reports ErrPlanNotFound.
	ghost := validBackupPlanRow()
	ghost.ID = 9999
	ghost.DestinationID = p.DestinationID
	if err := db.UpdateBackupPlan(ghost); !errors.Is(err, database.ErrPlanNotFound) {
		t.Fatalf("update missing = %v, want ErrPlanNotFound", err)
	}
}

func TestBackupPlanPreStepsRoundTrip(t *testing.T) {
	db := testutil.TestDB(t)

	p := validBackupPlanRow()
	p.DestinationID = seedPlanDestination(t, db)
	p.PreSteps = []models.BackupPreStep{
		{Type: models.PreStepTypePGDumpAll, Container: "pg", User: "postgres", OutputFile: "pg.sql"},
		{Type: models.PreStepTypeCustom, Command: "echo dump", OutputFile: "custom.out"},
	}
	if err := db.CreateBackupPlan(p); err != nil {
		t.Fatalf("Create: %v", err)
	}

	got, err := db.GetBackupPlan(p.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if len(got.PreSteps) != 2 {
		t.Fatalf("pre-steps = %+v, want 2", got.PreSteps)
	}
	if got.PreSteps[0] != (models.BackupPreStep{Type: models.PreStepTypePGDumpAll, Container: "pg", User: "postgres", OutputFile: "pg.sql"}) {
		t.Fatalf("pre-step 0 = %+v", got.PreSteps[0])
	}
	if got.PreSteps[1] != (models.BackupPreStep{Type: models.PreStepTypeCustom, Command: "echo dump", OutputFile: "custom.out"}) {
		t.Fatalf("pre-step 1 = %+v", got.PreSteps[1])
	}

	// Clearing pre-steps stores an empty list, not null.
	got.PreSteps = nil
	if err := db.UpdateBackupPlan(got); err != nil {
		t.Fatalf("Update: %v", err)
	}
	cleared, err := db.GetBackupPlan(p.ID)
	if err != nil {
		t.Fatalf("Get after clear: %v", err)
	}
	if len(cleared.PreSteps) != 0 {
		t.Fatalf("pre-steps after clear = %+v, want empty", cleared.PreSteps)
	}
}

func TestBackupPlanStoreRejectsInvalid(t *testing.T) {
	db := testutil.TestDB(t)

	cases := []struct {
		name   string
		mutate func(*models.BackupPlan)
	}{
		{"empty name", func(p *models.BackupPlan) { p.Name = "" }},
		{"no sources", func(p *models.BackupPlan) { p.Sources = nil }},
		{"relative source", func(p *models.BackupPlan) { p.Sources = []string{"data"} }},
		{"five-field cron", func(p *models.BackupPlan) { p.CronExpr = "30 2 * * *" }},
		{"window start only", func(p *models.BackupPlan) { p.WindowEnd = "" }},
		{"negative bandwidth", func(p *models.BackupPlan) { p.BandwidthUpKbps = -5 }},
		{"negative retention", func(p *models.BackupPlan) { p.Retention.KeepDaily = -1 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := validBackupPlanRow()
			tc.mutate(p)
			if err := db.CreateBackupPlan(p); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
	if plans, err := db.ListBackupPlans(); err != nil || len(plans) != 0 {
		t.Fatalf("invalid creates stored rows: list=%v err=%v", plans, err)
	}

	p := validBackupPlanRow()
	p.DestinationID = seedPlanDestination(t, db)
	if err := db.CreateBackupPlan(p); err != nil {
		t.Fatalf("Create: %v", err)
	}
	p.Name = ""
	if err := db.UpdateBackupPlan(p); err == nil {
		t.Fatal("expected validation error on update")
	}
	stored, err := db.GetBackupPlan(p.ID)
	if err != nil || stored == nil || stored.Name != "nightly" {
		t.Fatalf("stored after rejected update = %+v (err %v)", stored, err)
	}
}

func TestBackupPlanRequiresExistingDestination(t *testing.T) {
	db := testutil.TestDB(t)

	// Creating with a nonexistent destination is rejected.
	p := validBackupPlanRow()
	p.DestinationID = 4242
	if err := db.CreateBackupPlan(p); !errors.Is(err, database.ErrDestinationNotFound) {
		t.Fatalf("create with missing destination = %v, want ErrDestinationNotFound", err)
	}

	destID := seedPlanDestination(t, db)
	q := validBackupPlanRow()
	q.Name = "second"
	q.DestinationID = destID
	if err := db.CreateBackupPlan(q); err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Repointing at a nonexistent destination is rejected.
	q.DestinationID = 4243
	if err := db.UpdateBackupPlan(q); !errors.Is(err, database.ErrDestinationNotFound) {
		t.Fatalf("update with missing destination = %v, want ErrDestinationNotFound", err)
	}
	stored, err := db.GetBackupPlan(q.ID)
	if err != nil || stored == nil || stored.DestinationID != destID {
		t.Fatalf("stored after rejected repoint = %+v (err %v)", stored, err)
	}
}

func TestDeleteBackupDestinationInUse(t *testing.T) {
	db := testutil.TestDB(t)

	destID := seedPlanDestination(t, db)
	p := validBackupPlanRow()
	p.DestinationID = destID
	if err := db.CreateBackupPlan(p); err != nil {
		t.Fatalf("Create: %v", err)
	}

	// The destination cannot be deleted while a plan references it.
	if err := db.DeleteBackupDestination(destID); !errors.Is(err, database.ErrDestinationInUse) {
		t.Fatalf("delete in-use destination = %v, want ErrDestinationInUse", err)
	}
	if _, err := db.GetBackupDestination(destID); err != nil {
		t.Fatalf("Get destination: %v", err)
	}

	// After the plan is gone the destination deletes normally.
	if err := db.DeleteBackupPlan(p.ID); err != nil {
		t.Fatalf("DeleteBackupPlan: %v", err)
	}
	if err := db.DeleteBackupDestination(destID); err != nil {
		t.Fatalf("DeleteBackupDestination after plan removal: %v", err)
	}

	// A missing destination still reports not found.
	if err := db.DeleteBackupDestination(destID); !errors.Is(err, database.ErrDestinationNotFound) {
		t.Fatalf("delete missing destination = %v, want ErrDestinationNotFound", err)
	}
}

func TestListBackupPlansOrderedByName(t *testing.T) {
	db := testutil.TestDB(t)

	empty, err := db.ListBackupPlans()
	if err != nil || len(empty) != 0 {
		t.Fatalf("empty list = (%v, %v), want (nil/empty, nil)", empty, err)
	}

	destID := seedPlanDestination(t, db)
	for _, name := range []string{"zeta", "alpha", "mid"} {
		p := validBackupPlanRow()
		p.Name = name
		p.DestinationID = destID
		if err := db.CreateBackupPlan(p); err != nil {
			t.Fatalf("Create %s: %v", name, err)
		}
	}

	plans, err := db.ListBackupPlans()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(plans) != 3 {
		t.Fatalf("list = %d plans, want 3", len(plans))
	}
	for i, want := range []string{"alpha", "mid", "zeta"} {
		if plans[i].Name != want {
			t.Fatalf("plans[%d] = %q, want %q", i, plans[i].Name, want)
		}
	}
}
