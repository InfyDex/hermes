package backup_test

import (
	"context"
	"errors"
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
			"not initialised", "10",
			"Fatal: repository does not exist: unable to open config file: stat /repo/config: no such file or directory",
			backup.OutcomeNotInitialised,
		},
		{"wrong password", "12", "Fatal: wrong password or no key found", backup.OutcomeWrongPassword},
		{
			"unreachable", "1",
			"Fatal: Unable to open list: dial tcp: lookup s3.example: no such host",
			backup.OutcomeUnreachable,
		},
		{
			// Real restic 0.18.1: wrong S3 credentials exit 1 with an
			// "unable to open config file" message — must NOT be
			// classified as not initialised.
			"access denied", "1",
			"Fatal: unable to open config file: Stat: Access Denied.",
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
	// The fake prints the cause, then execs sleep so the fake becomes
	// sleep itself and the context kill is immediate instead of
	// waiting out an orphaned child. restic retries unreachable
	// backends, so the deadline firing is the normal unreachable case
	// and the message must carry the cause.
	script := "#!/bin/sh\nprintf '%s\\n' \"Fatal: Unable to open list: dial tcp: connection refused\" >&2\nexec sleep 5\n"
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
	if !strings.Contains(got.Message, "connection refused") {
		t.Fatalf("message = %q, want stderr tail with the cause", got.Message)
	}
}

func TestResticInitTimeoutWrapsContextError(t *testing.T) {
	dir := t.TempDir()
	script := "#!/bin/sh\nprintf '%s\\n' \"loading keys...\" >&2\nexec sleep 5\n"
	bin := filepath.Join(dir, "restic")
	if err := os.WriteFile(bin, []byte(script), 0755); err != nil {
		t.Fatalf("write fake restic: %v", err)
	}
	r := backup.Restic{Bin: bin}

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	err := r.Init(ctx, testRepo())
	if err == nil {
		t.Fatal("expected error from Init")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error does not wrap context.DeadlineExceeded: %v", err)
	}
	if !strings.Contains(err.Error(), "loading keys") {
		t.Fatalf("error missing stderr tail: %v", err)
	}
}

func TestResticEnvPassesProxyAndCacheSettings(t *testing.T) {
	// TMPDIR must be an existing dir: t.TempDir() honors it.
	tmpdir := t.TempDir()
	t.Setenv("HTTP_PROXY", "http://proxy.example:3128")
	t.Setenv("https_proxy", "http://proxy.example:3128")
	t.Setenv("NO_PROXY", "localhost,127.0.0.1")
	t.Setenv("SSL_CERT_FILE", "/etc/ssl/custom-ca.pem")
	t.Setenv("SSL_CERT_DIR", "/etc/ssl/certs")
	t.Setenv("XDG_CACHE_HOME", "/tmp/xdg-cache")
	t.Setenv("RESTIC_CACHE_DIR", "/tmp/restic-cache")
	t.Setenv("TMPDIR", tmpdir)

	dir := t.TempDir()
	bin := writeFakeRestic(t, dir, "0", "")
	r := backup.Restic{Bin: bin}

	if err := r.Init(context.Background(), testRepo()); err != nil {
		t.Fatalf("Init: %v", err)
	}

	env := readFileOrFatal(t, filepath.Join(dir, "env"))
	for _, want := range []string{
		"HTTP_PROXY=http://proxy.example:3128",
		"https_proxy=http://proxy.example:3128",
		"NO_PROXY=localhost,127.0.0.1",
		"SSL_CERT_FILE=/etc/ssl/custom-ca.pem",
		"SSL_CERT_DIR=/etc/ssl/certs",
		"XDG_CACHE_HOME=/tmp/xdg-cache",
		"RESTIC_CACHE_DIR=/tmp/restic-cache",
		"TMPDIR=" + tmpdir,
	} {
		if !strings.Contains(env, want) {
			t.Errorf("restic env missing %s", want)
		}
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

func TestResticForgetPassesArgsAndRepo(t *testing.T) {
	dir := t.TempDir()
	bin := writeFakeRestic(t, dir, "0", "")
	r := backup.Restic{Bin: bin}
	repo := testRepo()

	stdout, _, err := r.Forget(context.Background(), repo, "forget", "--keep-last", "7", "--prune")
	if err != nil {
		t.Fatalf("Forget: %v", err)
	}
	if len(stdout) != 0 {
		t.Errorf("stdout = %q, want empty", stdout)
	}

	argv := readFileOrFatal(t, filepath.Join(dir, "argv"))
	for _, want := range []string{"forget", "--keep-last", "7", "--prune"} {
		if !strings.Contains(argv, want) {
			t.Errorf("argv missing %q:\n%s", want, argv)
		}
	}
	assertNoSecrets(t, "argv", argv)

	env := readFileOrFatal(t, filepath.Join(dir, "env"))
	if !strings.Contains(env, "RESTIC_REPOSITORY="+repo.Location) {
		t.Errorf("env missing the repository:\n%s", env)
	}
	if !strings.Contains(env, "RESTIC_PASSWORD=") {
		t.Errorf("env missing the repository password:\n%s", env)
	}
}

func TestResticForgetFailureScrubsSecrets(t *testing.T) {
	dir := t.TempDir()
	// Simulate restic echoing the password back in its error output.
	bin := writeFakeRestic(t, dir, "1", "Fatal: unable to lock repository (was: "+testPassword+")")
	r := backup.Restic{Bin: bin}

	_, _, err := r.Forget(context.Background(), testRepo(), "forget", "--keep-last", "7")
	if err == nil {
		t.Fatal("expected error from Forget")
	}
	msg := err.Error()
	assertNoSecrets(t, "Forget error", msg)
	if !strings.Contains(msg, "[redacted]") {
		t.Fatalf("Forget error not scrubbed: %s", msg)
	}
	if !strings.HasPrefix(msg, "restic forget: ") {
		t.Fatalf("Forget error does not name the command: %s", msg)
	}
}

func TestResticForgetTimeoutWrapsContextError(t *testing.T) {
	dir := t.TempDir()
	script := "#!/bin/sh\nprintf '%s\\n' \"locking repository...\" >&2\nexec sleep 5\n"
	bin := filepath.Join(dir, "restic")
	if err := os.WriteFile(bin, []byte(script), 0755); err != nil {
		t.Fatalf("write fake restic: %v", err)
	}
	r := backup.Restic{Bin: bin}

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	_, _, err := r.Forget(ctx, testRepo(), "forget", "--keep-last", "7", "--prune")
	if err == nil {
		t.Fatal("expected error from Forget")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error does not wrap context.DeadlineExceeded: %v", err)
	}
	if !strings.HasPrefix(err.Error(), "restic forget: ") {
		t.Fatalf("error does not name the command: %v", err)
	}
	if !strings.Contains(err.Error(), "locking repository") {
		t.Fatalf("error missing the stderr tail: %v", err)
	}
}
