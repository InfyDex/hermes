package database_test

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hermes-scheduler/hermes/internal/database"
	"github.com/hermes-scheduler/hermes/internal/models"
	"github.com/hermes-scheduler/hermes/internal/testutil"
)

func TestBackupDestinationCRUD(t *testing.T) {
	db := testutil.TestDB(t)

	d := &models.BackupDestination{
		Name: "nightly", Type: "local", Location: "/data/backups",
		SealedPassword: "v1:sealedpw",
	}
	if err := db.CreateBackupDestination(d); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if d.ID == 0 {
		t.Fatal("expected ID to be set")
	}
	if d.CreatedAt.IsZero() || d.UpdatedAt.IsZero() {
		t.Fatalf("timestamps not set: %+v", d)
	}

	got, err := db.GetBackupDestination(d.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got == nil {
		t.Fatal("Get returned nil")
	}
	if got.Name != "nightly" || got.Type != "local" || got.Location != "/data/backups" || got.SealedPassword != "v1:sealedpw" {
		t.Fatalf("got = %+v", got)
	}
	if got.LastTestAt != nil || got.LastTestOK || got.LastTestMessage != "" {
		t.Fatalf("unexpected initial test-result state: %+v", got)
	}

	missing, err := db.GetBackupDestination(9999)
	if err != nil || missing != nil {
		t.Fatalf("Get missing = (%v, %v), want (nil, nil)", missing, err)
	}

	time.Sleep(time.Millisecond)
	createdUpdatedAt := got.UpdatedAt
	got.Name = "nightly-v2"
	got.Type = "s3"
	got.Location = "s3:https://example/repo"
	got.SealedAccessKey = "v1:ak"
	got.SealedSecretKey = "v1:sk"
	got.Region = "us-east-1"
	if err := db.UpdateBackupDestination(got); err != nil {
		t.Fatalf("Update: %v", err)
	}
	updated, err := db.GetBackupDestination(d.ID)
	if err != nil {
		t.Fatalf("Get after update: %v", err)
	}
	if updated.Name != "nightly-v2" || updated.Type != "s3" || updated.Location != "s3:https://example/repo" ||
		updated.SealedAccessKey != "v1:ak" || updated.SealedSecretKey != "v1:sk" || updated.Region != "us-east-1" {
		t.Fatalf("updated = %+v", updated)
	}
	if !updated.UpdatedAt.After(createdUpdatedAt) {
		t.Fatalf("UpdatedAt not bumped: %v -> %v", createdUpdatedAt, updated.UpdatedAt)
	}

	if err := db.SetBackupDestinationTestResult(d.ID, true, "ok"); err != nil {
		t.Fatalf("SetTestResult: %v", err)
	}
	tested, err := db.GetBackupDestination(d.ID)
	if err != nil {
		t.Fatalf("Get after test result: %v", err)
	}
	if tested.LastTestAt == nil {
		t.Fatal("LastTestAt not set")
	}
	if !tested.LastTestOK || tested.LastTestMessage != "ok" {
		t.Fatalf("test result = %+v", tested)
	}

	if err := db.SetBackupDestinationTestResult(d.ID, false, "connection refused"); err != nil {
		t.Fatalf("SetTestResult: %v", err)
	}
	tested, err = db.GetBackupDestination(d.ID)
	if err != nil {
		t.Fatalf("Get after failed test result: %v", err)
	}
	if tested.LastTestOK || tested.LastTestMessage != "connection refused" {
		t.Fatalf("test result after failure = %+v", tested)
	}

	if err := db.ClearBackupDestinationTestResult(d.ID); err != nil {
		t.Fatalf("ClearTestResult: %v", err)
	}
	cleared, err := db.GetBackupDestination(d.ID)
	if err != nil {
		t.Fatalf("Get after clear: %v", err)
	}
	if cleared.LastTestAt != nil || cleared.LastTestOK || cleared.LastTestMessage != "" {
		t.Fatalf("test result not cleared: %+v", cleared)
	}

	if err := db.DeleteBackupDestination(d.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	gone, err := db.GetBackupDestination(d.ID)
	if err != nil || gone != nil {
		t.Fatalf("Get after delete = (%v, %v), want (nil, nil)", gone, err)
	}
	if err := db.DeleteBackupDestination(d.ID); err == nil {
		t.Fatal("expected error deleting a missing destination")
	}

	// UNIQUE name rejects duplicates.
	other := &models.BackupDestination{Name: "nightly-v2", Type: "local", Location: "/x"}
	if err := db.CreateBackupDestination(other); err != nil {
		t.Fatalf("Create: %v", err)
	}
	dup := &models.BackupDestination{Name: "nightly-v2", Type: "local", Location: "/y"}
	if err := db.CreateBackupDestination(dup); err == nil {
		t.Fatal("expected error for duplicate name")
	}
}

func TestListBackupDestinationsOrderedByName(t *testing.T) {
	db := testutil.TestDB(t)

	empty, err := db.ListBackupDestinations()
	if err != nil || len(empty) != 0 {
		t.Fatalf("empty list = (%v, %v), want (nil/empty, nil)", empty, err)
	}

	for _, name := range []string{"zeta", "alpha", "mid"} {
		if err := db.CreateBackupDestination(&models.BackupDestination{
			Name: name, Type: "local", Location: "/data",
		}); err != nil {
			t.Fatalf("Create %s: %v", name, err)
		}
	}

	list, err := db.ListBackupDestinations()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 3 {
		t.Fatalf("list len = %d, want 3", len(list))
	}
	for i, want := range []string{"alpha", "mid", "zeta"} {
		if list[i].Name != want {
			t.Fatalf("list[%d].Name = %q, want %q", i, list[i].Name, want)
		}
	}
}

func TestBackupDestinationSealedFieldsNotMarshaled(t *testing.T) {
	db := testutil.TestDB(t)

	d := &models.BackupDestination{
		Name: "secrets", Type: "s3", Location: "s3:https://repo",
		SealedPassword:  "v1:sealed-password-value",
		SealedAccessKey: "v1:sealed-access-key-value",
		SealedSecretKey: "v1:sealed-secret-key-value",
		Region:          "eu-central-1",
	}
	if err := db.CreateBackupDestination(d); err != nil {
		t.Fatalf("Create: %v", err)
	}

	out, err := json.Marshal(d)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	body := string(out)
	for _, leak := range []string{
		"sealed-password-value", "sealed-access-key-value", "sealed-secret-key-value",
		"sealed_password", "sealed_access_key", "sealed_secret_key",
	} {
		if strings.Contains(body, leak) {
			t.Fatalf("sealed field %q leaked in JSON: %s", leak, body)
		}
	}
	for _, want := range []string{`"name":"secrets"`, `"type":"s3"`, `"region":"eu-central-1"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("JSON missing %s: %s", want, body)
		}
	}

	list, err := db.ListBackupDestinations()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	out, err = json.Marshal(list)
	if err != nil {
		t.Fatalf("Marshal list: %v", err)
	}
	if strings.Contains(string(out), "sealed-") {
		t.Fatalf("sealed value leaked in list JSON: %s", out)
	}
}

func TestBackupMigrationRunsTwiceSafely(t *testing.T) {
	path := filepath.Join(t.TempDir(), "backups.db")

	db1, err := database.New(path)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	d := &models.BackupDestination{
		Name: "persist", Type: "s3", Location: "s3:repo",
		SealedPassword: "v1:x", Region: "us-east-1",
	}
	if err := db1.CreateBackupDestination(d); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := db1.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopening runs the migrations again over the existing schema.
	db2, err := database.New(path)
	if err != nil {
		t.Fatalf("New (second run): %v", err)
	}
	t.Cleanup(func() { _ = db2.Close() })

	got, err := db2.GetBackupDestination(d.ID)
	if err != nil {
		t.Fatalf("Get after migration re-run: %v", err)
	}
	if got == nil || got.Name != "persist" || got.SealedPassword != "v1:x" || got.Region != "us-east-1" {
		t.Fatalf("destination lost across migration re-run: %+v", got)
	}
}

func TestBackupDestinationPrune(t *testing.T) {
	db := testutil.TestDB(t)

	d := &models.BackupDestination{
		Name: "prune", Type: "local", Location: t.TempDir(),
		// A model built from user input never sets the flag; its zero
		// value must not turn pruning off.
		Prune: false,
	}
	if err := db.CreateBackupDestination(d); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if !d.Prune {
		t.Error("Create did not report the stored prune default back")
	}

	got, err := db.GetBackupDestination(d.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !got.Prune {
		t.Error("a new destination must default to prune enabled")
	}

	if err := db.SetBackupDestinationPrune(d.ID, false); err != nil {
		t.Fatalf("SetBackupDestinationPrune(false): %v", err)
	}
	got, err = db.GetBackupDestination(d.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Prune {
		t.Error("prune stayed enabled after flagging the repository append-only")
	}
	list, err := db.ListBackupDestinations()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 1 || list[0].Prune {
		t.Errorf("List did not read prune back: %+v", list)
	}

	// Editing a destination keeps the flag: a caller holding a stale
	// model must not flip it in either direction.
	edited := models.BackupDestination{
		ID: d.ID, Name: "prune-renamed", Type: "local", Location: got.Location, Prune: true,
	}
	if err := db.UpdateBackupDestination(&edited); err != nil {
		t.Fatalf("Update: %v", err)
	}
	got, err = db.GetBackupDestination(d.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Prune {
		t.Error("UpdateBackupDestination flipped prune back on")
	}
	if got.Name != "prune-renamed" {
		t.Errorf("name = %q, want the update to have been applied", got.Name)
	}
}
