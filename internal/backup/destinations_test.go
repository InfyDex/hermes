package backup_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/database"
	"github.com/hermes-scheduler/hermes/internal/models"
	"github.com/hermes-scheduler/hermes/internal/testutil"
)

const localLocation = "/data/backups/repo"

func newTestService(t *testing.T, sealer *backup.Sealer, bin string) (*backup.Service, *database.DB) {
	t.Helper()
	db := testutil.TestDB(t)
	return backup.NewService(db, sealer, backup.Restic{Bin: bin}), db
}

func validLocalInput() backup.DestinationInput {
	return backup.DestinationInput{
		Name:     "local-one",
		Type:     backup.DestinationTypeLocal,
		Location: localLocation,
		Password: testPassword,
	}
}

func validS3Input() backup.DestinationInput {
	return backup.DestinationInput{
		Name:      "s3-one",
		Type:      backup.DestinationTypeS3,
		Location:  "s3:https://s3.example/repo",
		Password:  testPassword,
		AccessKey: testAccessKey,
		SecretKey: testSecretKey,
		Region:    "us-east-1",
	}
}

func mutate(in backup.DestinationInput, f func(*backup.DestinationInput)) backup.DestinationInput {
	out := in
	f(&out)
	return out
}

// rawSealed reads the sealed secret columns of a destination straight
// from the SQLite file, bypassing the model layer.
func rawSealed(t *testing.T, path string, id int64) (password, accessKey, secretKey string) {
	t.Helper()
	raw, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatalf("open raw database: %v", err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	err = raw.QueryRow(`SELECT sealed_password, sealed_access_key, sealed_secret_key
		FROM backup_destinations WHERE id = ?`, id).Scan(&password, &accessKey, &secretKey)
	if err != nil {
		t.Fatalf("read raw sealed columns: %v", err)
	}
	return password, accessKey, secretKey
}

func TestServiceCreateValidation(t *testing.T) {
	sealer := newTestSealer(t, testKey)
	svc, _ := newTestService(t, sealer, "")
	local := validLocalInput()
	s3 := validS3Input()

	cases := []struct {
		name string
		in   backup.DestinationInput
	}{
		{"empty name", mutate(local, func(in *backup.DestinationInput) { in.Name = "" })},
		{"whitespace name", mutate(local, func(in *backup.DestinationInput) { in.Name = "   " })},
		{"unknown type", mutate(local, func(in *backup.DestinationInput) { in.Type = "ftp" })},
		{"empty type", mutate(local, func(in *backup.DestinationInput) { in.Type = "" })},
		{"relative local location", mutate(local, func(in *backup.DestinationInput) { in.Location = "backups" })},
		{"trailing slash local location", mutate(local, func(in *backup.DestinationInput) { in.Location += "/" })},
		{"dotdot local location", mutate(local, func(in *backup.DestinationInput) { in.Location = "/data/../backups" })},
		{"s3 without scheme", mutate(s3, func(in *backup.DestinationInput) { in.Location = "https://s3.example/repo" })},
		{"missing password", mutate(local, func(in *backup.DestinationInput) { in.Password = "" })},
		{"s3 missing access key", mutate(s3, func(in *backup.DestinationInput) { in.AccessKey = "" })},
		{"s3 missing secret key", mutate(s3, func(in *backup.DestinationInput) { in.SecretKey = "" })},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := svc.Create(tc.in); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
	if list, err := svc.List(); err != nil || len(list) != 0 {
		t.Fatalf("invalid creates stored rows: list=%v err=%v", list, err)
	}

	d, err := svc.Create(validLocalInput())
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if d.ID == 0 || d.Name != "local-one" || d.Type != backup.DestinationTypeLocal || d.Location != localLocation {
		t.Fatalf("unexpected created destination: %+v", d)
	}

	trimmed := mutate(validLocalInput(), func(in *backup.DestinationInput) { in.Name = "  spaced  " })
	d, err = svc.Create(trimmed)
	if err != nil {
		t.Fatalf("Create trimmed: %v", err)
	}
	if d.Name != "spaced" {
		t.Fatalf("name not trimmed: %q", d.Name)
	}

	if _, err := svc.Create(validLocalInput()); err == nil {
		t.Fatal("duplicate name accepted")
	}
}

func TestServiceCreateSealsSecrets(t *testing.T) {
	sealer := newTestSealer(t, testKey)
	path := filepath.Join(t.TempDir(), "test.db")
	db := testutil.TestDBAtPath(t, path)
	svc := backup.NewService(db, sealer, backup.Restic{Bin: ""})

	d, err := svc.Create(validS3Input())
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	rawPassword, rawAccess, rawSecret := rawSealed(t, path, d.ID)
	columns := []struct {
		name   string
		sealed string
		plain  string
	}{
		{"password", rawPassword, testPassword},
		{"accessKey", rawAccess, testAccessKey},
		{"secretKey", rawSecret, testSecretKey},
	}
	for _, col := range columns {
		if !strings.HasPrefix(col.sealed, "v1:") {
			t.Errorf("%s not sealed: %q", col.name, col.sealed)
		}
		if strings.Contains(col.sealed, col.plain) {
			t.Errorf("%s column leaks plaintext", col.name)
		}
		got, err := sealer.Open(col.sealed)
		if err != nil || got != col.plain {
			t.Errorf("%s round trip: got %q err %v", col.name, got, err)
		}
	}

	ld, err := svc.Create(validLocalInput())
	if err != nil {
		t.Fatalf("Create local: %v", err)
	}
	rawPassword, rawAccess, rawSecret = rawSealed(t, path, ld.ID)
	if rawAccess != "" || rawSecret != "" {
		t.Fatalf("local destination stored key material: %q %q", rawAccess, rawSecret)
	}
	if got, err := sealer.Open(rawPassword); err != nil || got != testPassword {
		t.Fatalf("local password round trip: %q %v", got, err)
	}
}

func TestServiceUpdateKeepsSecrets(t *testing.T) {
	sealer := newTestSealer(t, testKey)
	dir := t.TempDir()
	bin := writeFakeRestic(t, dir, "0", "")
	svc, db := newTestService(t, sealer, bin)

	created, err := svc.Create(validS3Input())
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	updated, err := svc.Update(created.ID, backup.DestinationInput{
		Name:     "renamed",
		Type:     backup.DestinationTypeS3,
		Location: "s3:https://s3.example/other",
		Region:   "eu-west-1",
	})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if updated.Name != "renamed" || updated.Location != "s3:https://s3.example/other" || updated.Region != "eu-west-1" {
		t.Fatalf("unexpected updated destination: %+v", updated)
	}

	if _, err := svc.Test(context.Background(), created.ID); err != nil {
		t.Fatalf("Test: %v", err)
	}
	env := readFileOrFatal(t, filepath.Join(dir, "env"))
	for _, want := range []string{
		"RESTIC_REPOSITORY=s3:https://s3.example/other",
		"RESTIC_PASSWORD=" + testPassword,
		"AWS_ACCESS_KEY_ID=" + testAccessKey,
		"AWS_SECRET_ACCESS_KEY=" + testSecretKey,
		"AWS_DEFAULT_REGION=eu-west-1",
	} {
		if !strings.Contains(env, want) {
			t.Errorf("restic env missing %s (kept secret not passed through)", want)
		}
	}

	// Rotating only the password keeps the stored keys.
	newPassword := "rotated-password-value"
	_, err = svc.Update(created.ID, backup.DestinationInput{
		Name:     "renamed",
		Type:     backup.DestinationTypeS3,
		Location: "s3:https://s3.example/other",
		Password: newPassword,
		Region:   "eu-west-1",
	})
	if err != nil {
		t.Fatalf("Update rotate: %v", err)
	}
	dir2 := t.TempDir()
	bin2 := writeFakeRestic(t, dir2, "0", "")
	svc2 := backup.NewService(db, sealer, backup.Restic{Bin: bin2})
	if _, err := svc2.Test(context.Background(), created.ID); err != nil {
		t.Fatalf("Test rotated: %v", err)
	}
	env2 := readFileOrFatal(t, filepath.Join(dir2, "env"))
	for _, want := range []string{
		"RESTIC_PASSWORD=" + newPassword,
		"AWS_ACCESS_KEY_ID=" + testAccessKey,
		"AWS_SECRET_ACCESS_KEY=" + testSecretKey,
	} {
		if !strings.Contains(env2, want) {
			t.Errorf("restic env missing %s after rotation", want)
		}
	}
}

func TestServiceUpdateValidation(t *testing.T) {
	sealer := newTestSealer(t, testKey)
	svc, _ := newTestService(t, sealer, "")

	created, err := svc.Create(validS3Input())
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	localCreated, err := svc.Create(validLocalInput())
	if err != nil {
		t.Fatalf("Create local: %v", err)
	}

	cases := []struct {
		name string
		id   int64
		in   backup.DestinationInput
	}{
		{"unknown type", created.ID, mutate(validS3Input(), func(in *backup.DestinationInput) { in.Type = "ftp" })},
		{"empty name", created.ID, mutate(validS3Input(), func(in *backup.DestinationInput) { in.Name = "" })},
		{"relative local location", created.ID, mutate(validS3Input(), func(in *backup.DestinationInput) {
			in.Type = backup.DestinationTypeLocal
			in.Location = "backups"
		})},
		{
			// Promoting a local destination (no stored keys) to s3
			// without supplying keys must fail the s3 key rule.
			"s3 update without keys", localCreated.ID, backup.DestinationInput{
				Name:     "promoted",
				Type:     backup.DestinationTypeS3,
				Location: "s3:https://s3.example/repo",
				Password: testPassword,
				Region:   "us-east-1",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := svc.Update(tc.id, tc.in); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}

	if _, err := svc.Update(999, validS3Input()); !errors.Is(err, backup.ErrDestinationNotFound) {
		t.Fatalf("Update missing = %v, want ErrDestinationNotFound", err)
	}

	got, err := svc.Get(created.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Name != "s3-one" || got.Location != "s3:https://s3.example/repo" {
		t.Fatalf("failed updates changed the row: %+v", got)
	}
}

func TestServiceDisabled(t *testing.T) {
	svc, db := newTestService(t, nil, "")

	seed := &models.BackupDestination{
		Name:           "seeded",
		Type:           backup.DestinationTypeLocal,
		Location:       localLocation,
		SealedPassword: "v1:seeded-ciphertext",
	}
	if err := db.CreateBackupDestination(seed); err != nil {
		t.Fatalf("seed: %v", err)
	}

	if _, err := svc.Create(validLocalInput()); !errors.Is(err, backup.ErrBackupsDisabled) {
		t.Errorf("Create = %v, want ErrBackupsDisabled", err)
	}
	if _, err := svc.Update(seed.ID, validLocalInput()); !errors.Is(err, backup.ErrBackupsDisabled) {
		t.Errorf("Update = %v, want ErrBackupsDisabled", err)
	}
	if _, err := svc.Test(context.Background(), seed.ID); !errors.Is(err, backup.ErrBackupsDisabled) {
		t.Errorf("Test = %v, want ErrBackupsDisabled", err)
	}
	if err := svc.Init(context.Background(), seed.ID); !errors.Is(err, backup.ErrBackupsDisabled) {
		t.Errorf("Init = %v, want ErrBackupsDisabled", err)
	}

	got, err := svc.Get(seed.ID)
	if err != nil || got.Name != "seeded" {
		t.Fatalf("Get while disabled: %v %+v", err, got)
	}
	if list, err := svc.List(); err != nil || len(list) != 1 {
		t.Fatalf("List while disabled: %v %v", list, err)
	}
	if err := svc.Delete(seed.ID); err != nil {
		t.Fatalf("Delete while disabled: %v", err)
	}
	if _, err := svc.Get(seed.ID); !errors.Is(err, backup.ErrDestinationNotFound) {
		t.Fatalf("Get after delete = %v, want ErrDestinationNotFound", err)
	}
	if err := svc.Delete(seed.ID); !errors.Is(err, backup.ErrDestinationNotFound) {
		t.Fatalf("Delete missing = %v, want ErrDestinationNotFound", err)
	}
}

func TestServiceTestRecordsResult(t *testing.T) {
	sealer := newTestSealer(t, testKey)

	cases := []struct {
		name     string
		exitCode string
		message  string
		outcome  backup.TestOutcome
		ok       bool
	}{
		{"ok", "0", "", backup.OutcomeOK, true},
		{
			"wrong password", "12", "Fatal: wrong password or no key found",
			backup.OutcomeWrongPassword, false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			bin := writeFakeRestic(t, dir, tc.exitCode, tc.message)
			svc, _ := newTestService(t, sealer, bin)

			d, err := svc.Create(validLocalInput())
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			result, err := svc.Test(context.Background(), d.ID)
			if err != nil {
				t.Fatalf("Test: %v", err)
			}
			if result.Outcome != tc.outcome {
				t.Fatalf("outcome = %q, want %q", result.Outcome, tc.outcome)
			}

			got, err := svc.Get(d.ID)
			if err != nil {
				t.Fatalf("Get: %v", err)
			}
			if got.LastTestAt == nil {
				t.Fatal("last_test_at not recorded")
			}
			if got.LastTestOK != tc.ok {
				t.Fatalf("last_test_ok = %v, want %v", got.LastTestOK, tc.ok)
			}
			if tc.ok {
				if got.LastTestMessage != "" {
					t.Fatalf("last_test_message = %q, want empty", got.LastTestMessage)
				}
				return
			}
			if got.LastTestMessage != result.Message || got.LastTestMessage == "" {
				t.Fatalf("last_test_message = %q, want %q", got.LastTestMessage, result.Message)
			}

			// The fake must have received the unsealed password.
			env := readFileOrFatal(t, filepath.Join(dir, "env"))
			if !strings.Contains(env, "RESTIC_PASSWORD="+testPassword) {
				t.Error("restic env missing unsealed password")
			}
		})
	}
}

func TestServiceInit(t *testing.T) {
	sealer := newTestSealer(t, testKey)

	t.Run("success", func(t *testing.T) {
		dir := t.TempDir()
		bin := writeFakeRestic(t, dir, "0", "")
		svc, _ := newTestService(t, sealer, bin)
		d, err := svc.Create(validS3Input())
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		if err := svc.Init(context.Background(), d.ID); err != nil {
			t.Fatalf("Init: %v", err)
		}
		argv := readFileOrFatal(t, filepath.Join(dir, "argv"))
		if strings.TrimSpace(argv) != "init" {
			t.Fatalf("argv = %q, want \"init\"", argv)
		}
		env := readFileOrFatal(t, filepath.Join(dir, "env"))
		for _, want := range []string{
			"RESTIC_PASSWORD=" + testPassword,
			"AWS_ACCESS_KEY_ID=" + testAccessKey,
			"AWS_SECRET_ACCESS_KEY=" + testSecretKey,
		} {
			if !strings.Contains(env, want) {
				t.Errorf("restic env missing %s", want)
			}
		}
	})

	t.Run("failure propagates scrubbed", func(t *testing.T) {
		dir := t.TempDir()
		bin := writeFakeRestic(t, dir, "1", "Fatal: unable to open config file (was: "+testPassword+")")
		svc, _ := newTestService(t, sealer, bin)
		d, err := svc.Create(validS3Input())
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		err = svc.Init(context.Background(), d.ID)
		if err == nil {
			t.Fatal("expected error from Init")
		}
		assertNoSecrets(t, "Init error", err.Error())
		if !strings.Contains(err.Error(), "[redacted]") {
			t.Fatalf("Init error not scrubbed: %v", err)
		}
	})

	t.Run("not found", func(t *testing.T) {
		svc, _ := newTestService(t, sealer, "")
		if err := svc.Init(context.Background(), 999); !errors.Is(err, backup.ErrDestinationNotFound) {
			t.Fatalf("Init missing = %v, want ErrDestinationNotFound", err)
		}
	})
}

func TestServiceTestWrongKey(t *testing.T) {
	sealer := newTestSealer(t, testKey)
	svc, db := newTestService(t, sealer, "")

	d, err := svc.Create(validLocalInput())
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Simulate a key rotation: re-seal the password with a different
	// key so the service can no longer open it.
	other := newTestSealer(t, "other-key-must-be-at-least-32-bytes-long!")
	sealed, err := other.Seal(testPassword)
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if err := db.UpdateBackupDestination(&models.BackupDestination{
		ID:             d.ID,
		Name:           d.Name,
		Type:           d.Type,
		Location:       d.Location,
		SealedPassword: sealed,
	}); err != nil {
		t.Fatalf("re-seal: %v", err)
	}

	if _, err := svc.Test(context.Background(), d.ID); err == nil {
		t.Fatal("expected error opening stored secrets")
	} else if !strings.Contains(err.Error(), "open password") {
		t.Fatalf("error = %v, want open-password failure", err)
	}
	if err := svc.Init(context.Background(), d.ID); err == nil {
		t.Fatal("expected error opening stored secrets")
	}
}
