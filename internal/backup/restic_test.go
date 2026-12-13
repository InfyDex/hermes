package backup_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hermes-scheduler/hermes/internal/backup"
)

const (
	testPassword  = "repo-password-value"
	testAccessKey = "access-key-value"
	testSecretKey = "secret-key-value"
)

func testRepo() backup.Repo {
	return backup.Repo{
		Type:      "s3",
		Location:  "s3:https://s3.example/repo",
		Password:  testPassword,
		AccessKey: testAccessKey,
		SecretKey: testSecretKey,
		Region:    "us-east-1",
	}
}

// writeFakeRestic writes a fake restic into dir that appends its argv
// and environment to dir/argv and dir/env, prints message to stderr
// and exits with exitCode.
func writeFakeRestic(t *testing.T, dir, exitCode, message string) string {
	t.Helper()
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$@\" >> \"" + dir + "/argv\"\n" +
		"env >> \"" + dir + "/env\"\n" +
		"printf '%s\\n' \"" + message + "\" >&2\n" +
		"exit " + exitCode + "\n"
	path := filepath.Join(dir, "restic")
	if err := os.WriteFile(path, []byte(script), 0755); err != nil {
		t.Fatalf("write fake restic: %v", err)
	}
	return path
}

func readFileOrFatal(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

func assertNoSecrets(t *testing.T, what, s string) {
	t.Helper()
	for name, secret := range map[string]string{
		"password":  testPassword,
		"accessKey": testAccessKey,
		"secretKey": testSecretKey,
	} {
		if strings.Contains(s, secret) {
			t.Errorf("%s leaks %s", what, name)
		}
	}
}

func TestResticInitSuccess(t *testing.T) {
	dir := t.TempDir()
	bin := writeFakeRestic(t, dir, "0", "")
	r := backup.Restic{Bin: bin}
	repo := testRepo()

	if err := r.Init(context.Background(), repo); err != nil {
		t.Fatalf("Init: %v", err)
	}

	argv := readFileOrFatal(t, filepath.Join(dir, "argv"))
	if strings.TrimSpace(argv) != "init" {
		t.Fatalf("argv = %q, want just \"init\"", argv)
	}
	assertNoSecrets(t, "argv", argv)

	env := readFileOrFatal(t, filepath.Join(dir, "env"))
	for _, want := range []string{
		"RESTIC_REPOSITORY=" + repo.Location,
		"RESTIC_PASSWORD=" + testPassword,
		"AWS_ACCESS_KEY_ID=" + testAccessKey,
		"AWS_SECRET_ACCESS_KEY=" + testSecretKey,
		"AWS_DEFAULT_REGION=" + repo.Region,
	} {
		if !strings.Contains(env, want) {
			t.Errorf("restic env missing %s", want)
		}
	}
}

func TestResticInitFailureScrubsSecrets(t *testing.T) {
	dir := t.TempDir()
	// Simulate restic echoing the password back in its error output.
	bin := writeFakeRestic(t, dir, "1", "Fatal: wrong password or no key found (was: "+testPassword+")")
	r := backup.Restic{Bin: bin}

	err := r.Init(context.Background(), testRepo())
	if err == nil {
		t.Fatal("expected error from Init")
	}
	msg := err.Error()
	assertNoSecrets(t, "Init error", msg)
	if !strings.Contains(msg, "[redacted]") {
		t.Fatalf("Init error not scrubbed: %s", msg)
	}
}

func TestResticTestOutcomes(t *testing.T) {
	cases := []struct {
		name     string
		exitCode string
		message  string
		want     backup.TestOutcome
	}{
		{"ok", "0", "", backup.OutcomeOK},
		{
			"not initialised", "1",
			"Fatal: unable to open config file: stat /repo/config: no such file or directory",
			backup.OutcomeNotInitialised,
		},
		{"wrong password", "1", "Fatal: wrong password or no key found", backup.OutcomeWrongPassword},
		{
			"unreachable", "1",
			"Fatal: Unable to open list: dial tcp: lookup s3.example: no such host",
			backup.OutcomeUnreachable,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			bin := writeFakeRestic(t, dir, tc.exitCode, tc.message)
			r := backup.Restic{Bin: bin}
			repo := testRepo()

			got := r.Test(context.Background(), repo)
			if got.Outcome != tc.want {
				t.Fatalf("outcome = %q, want %q (message %q)", got.Outcome, tc.want, got.Message)
			}

			argv := readFileOrFatal(t, filepath.Join(dir, "argv"))
			if strings.TrimSpace(argv) != "cat\nconfig" {
				t.Fatalf("argv = %q, want \"cat\\nconfig\"", argv)
			}
			assertNoSecrets(t, "argv", argv)

			env := readFileOrFatal(t, filepath.Join(dir, "env"))
			if !strings.Contains(env, "RESTIC_REPOSITORY="+repo.Location) {
				t.Errorf("restic env missing RESTIC_REPOSITORY")
			}

			if tc.want == backup.OutcomeOK {
				if got.Message != "" {
					t.Fatalf("ok outcome has message %q", got.Message)
				}
				return
			}
			if got.Message == "" {
				t.Fatal("failure outcome has empty message")
			}
			assertNoSecrets(t, "Test message", got.Message)
		})
	}
}

func TestResticTestTimeoutIsUnreachable(t *testing.T) {
	dir := t.TempDir()
	// exec so the fake becomes sleep itself and the context kill is
	// immediate instead of waiting out an orphaned child.
	script := "#!/bin/sh\nexec sleep 5\n"
	bin := filepath.Join(dir, "restic")
	if err := os.WriteFile(bin, []byte(script), 0755); err != nil {
		t.Fatalf("write fake restic: %v", err)
	}
	r := backup.Restic{Bin: bin}

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	got := r.Test(ctx, testRepo())
	if got.Outcome != backup.OutcomeUnreachable {
		t.Fatalf("outcome = %q, want unreachable", got.Outcome)
	}
	if !strings.Contains(got.Message, "deadline exceeded") {
		t.Fatalf("message = %q, want deadline exceeded", got.Message)
	}
}

func TestResticTestScrubsSecretsFromMessage(t *testing.T) {
	dir := t.TempDir()
	message := "Fatal: auth failed key=" + testSecretKey + " pass=" + testPassword + " id=" + testAccessKey
	bin := writeFakeRestic(t, dir, "1", message)
	r := backup.Restic{Bin: bin}

	got := r.Test(context.Background(), testRepo())
	if got.Outcome != backup.OutcomeUnreachable {
		t.Fatalf("outcome = %q, want unreachable", got.Outcome)
	}
	assertNoSecrets(t, "Test message", got.Message)
	if !strings.Contains(got.Message, "[redacted]") {
		t.Fatalf("message not scrubbed: %q", got.Message)
	}
}

func TestResticEnvDoesNotInheritHermesSecrets(t *testing.T) {
	t.Setenv("HERMES_SESSION_SECRET", "parent-session-secret")
	t.Setenv("HERMES_BACKUP_KEY", "parent-backup-key")
	t.Setenv("HERMES_PASSWORD", "parent-password")

	dir := t.TempDir()
	bin := writeFakeRestic(t, dir, "0", "")
	r := backup.Restic{Bin: bin}

	if err := r.Init(context.Background(), testRepo()); err != nil {
		t.Fatalf("Init: %v", err)
	}

	env := readFileOrFatal(t, filepath.Join(dir, "env"))
	for _, leaked := range []string{"parent-session-secret", "parent-backup-key", "parent-password"} {
		if strings.Contains(env, leaked) {
			t.Fatalf("hermes secret %q leaked into restic child env", leaked)
		}
	}
	if !strings.Contains(env, "PATH=") {
		t.Fatal("PATH missing from restic child env")
	}
}
