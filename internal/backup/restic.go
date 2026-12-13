package backup

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// Repo describes a restic repository. Type is "local" or "s3";
// Location is the repository path or S3 URL. Password, AccessKey,
// SecretKey and Region are plaintext secrets: they are handed to
// restic through environment variables only, never through argv,
// errors or logs.
type Repo struct {
	Type      string
	Location  string
	Password  string
	AccessKey string
	SecretKey string
	Region    string
}

// TestOutcome classifies the result of a repository test.
type TestOutcome string

const (
	OutcomeOK             TestOutcome = "ok"
	OutcomeNotInitialised TestOutcome = "not_initialised"
	OutcomeWrongPassword  TestOutcome = "wrong_password"
	OutcomeUnreachable    TestOutcome = "unreachable"
)

// TestResult is the outcome of a repository test plus a short
// (secret-scrubbed) message.
type TestResult struct {
	Outcome TestOutcome
	Message string
}

// Restic runs the restic binary. Bin defaults to "restic" (resolved
// via PATH) when empty.
type Restic struct {
	Bin string
}

func (r Restic) bin() string {
	if r.Bin == "" {
		return "restic"
	}
	return r.Bin
}

// resticEnv builds the child environment: restic settings from the
// repo plus PATH and HOME so restic can find its cache. It is an
// allowlist, so hermes secrets and other parent-env values are never
// inherited by the child.
func resticEnv(repo Repo) []string {
	env := []string{"RESTIC_REPOSITORY=" + repo.Location}
	if repo.Password != "" {
		env = append(env, "RESTIC_PASSWORD="+repo.Password)
	}
	if repo.AccessKey != "" {
		env = append(env, "AWS_ACCESS_KEY_ID="+repo.AccessKey)
	}
	if repo.SecretKey != "" {
		env = append(env, "AWS_SECRET_ACCESS_KEY="+repo.SecretKey)
	}
	if repo.Region != "" {
		env = append(env, "AWS_DEFAULT_REGION="+repo.Region)
	}
	if path := os.Getenv("PATH"); path != "" {
		env = append(env, "PATH="+path)
	}
	if home := os.Getenv("HOME"); home != "" {
		env = append(env, "HOME="+home)
	}
	return env
}

// scrubSecrets replaces repo secret values with a redaction marker so
// they can never end up in errors or logs.
func scrubSecrets(s string, repo Repo) string {
	for _, secret := range []string{repo.Password, repo.AccessKey, repo.SecretKey} {
		if secret != "" {
			s = strings.ReplaceAll(s, secret, "[redacted]")
		}
	}
	return s
}

func (r Restic) run(ctx context.Context, repo Repo, args ...string) ([]byte, []byte, error) {
	cmd := exec.CommandContext(ctx, r.bin(), args...)
	cmd.Env = resticEnv(repo)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.Bytes(), stderr.Bytes(), err
}

// Init initialises a new restic repository.
func (r Restic) Init(ctx context.Context, repo Repo) error {
	_, stderr, err := r.run(ctx, repo, "init")
	if err == nil {
		return nil
	}
	msg := strings.TrimSpace(string(stderr))
	if msg == "" {
		msg = err.Error()
	}
	return fmt.Errorf("restic init: %s", scrubSecrets(msg, repo))
}

// Test checks reachability of the repository by running
// `restic cat config` and classifies the failure as ok, not
// initialised, wrong password or unreachable. All failures are
// reported as outcomes with a scrubbed message; the call itself does
// not fail.
func (r Restic) Test(ctx context.Context, repo Repo) TestResult {
	stdout, stderr, err := r.run(ctx, repo, "cat", "config")
	if err == nil {
		return TestResult{Outcome: OutcomeOK}
	}
	if ctx.Err() != nil {
		// Killed by the caller's deadline/cancellation.
		return TestResult{Outcome: OutcomeUnreachable, Message: ctx.Err().Error()}
	}

	combined := strings.TrimSpace(string(stderr) + string(stdout))
	outcome := OutcomeUnreachable
	switch {
	case strings.Contains(combined, "wrong password") || strings.Contains(combined, "no key found"):
		outcome = OutcomeWrongPassword
	case strings.Contains(combined, "is not a repository") ||
		strings.Contains(combined, "unable to open config") ||
		strings.Contains(combined, "no such file or directory"):
		outcome = OutcomeNotInitialised
	}
	if combined == "" {
		combined = err.Error()
	}
	return TestResult{Outcome: outcome, Message: scrubSecrets(combined, repo)}
}
