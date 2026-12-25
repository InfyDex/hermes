package backup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

// Repo describes a restic repository. Type is "local", "s3" or "fleet";
// Location is the repository path, S3 URL or REST URL. For fleet,
// AccessKey and SecretKey are the rest-server user and password. Password, AccessKey,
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

	// onRetry, when set, receives restic's retry messages as they
	// appear, unredacted.
	onRetry func(line string)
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
// (secret-scrubbed) one-line message. Detail is the scrubbed output of
// a failed test, for the server log only.
type TestResult struct {
	Outcome TestOutcome
	Message string
	Detail  string
}

// Restic runs the restic binary. Bin defaults to "restic" (resolved
// via PATH) when empty.
type Restic struct {
	Bin string
	// CacheDir, when set, is exported to restic as RESTIC_CACHE_DIR so
	// restic's on-disk cache lives in a known directory (under the data
	// directory) instead of depending on HOME or XDG_CACHE_HOME being
	// set and writable in the server's environment. Empty leaves the
	// cache location to restic's default resolution.
	CacheDir string
}

func (r Restic) bin() string {
	if r.Bin == "" {
		return "restic"
	}
	return r.Bin
}

// resticPassthroughEnv lists the parent-environment variables restic
// needs beyond the repository settings: proxy, TLS CA and cache
// locations. Everything else in the parent environment (in particular
// hermes secrets) is not passed to the child.
var resticPassthroughEnv = []string{
	"PATH",
	"HOME",
	"HTTP_PROXY",
	"HTTPS_PROXY",
	"NO_PROXY",
	"http_proxy",
	"https_proxy",
	"no_proxy",
	"SSL_CERT_FILE",
	"SSL_CERT_DIR",
	"XDG_CACHE_HOME",
	"RESTIC_CACHE_DIR",
	"TMPDIR",
}

// resticEnv builds the child environment: restic settings from the
// repo plus a small allowlist of parent settings. It is an allowlist,
// so hermes secrets and other parent-env values are never inherited
// by the child. When cacheDir is non-empty it is exported as
// RESTIC_CACHE_DIR and the parent's own RESTIC_CACHE_DIR is not passed
// through, so the variable is defined exactly once and restic's cache
// lands in the configured directory.
func resticEnv(repo Repo, cacheDir string) []string {
	env := make([]string, 0, len(resticPassthroughEnv)+5)
	for _, name := range resticPassthroughEnv {
		if cacheDir != "" && name == "RESTIC_CACHE_DIR" {
			continue
		}
		if value, ok := os.LookupEnv(name); ok && value != "" {
			env = append(env, name+"="+value)
		}
	}
	env = append(env, "RESTIC_REPOSITORY="+repo.Location)
	if cacheDir != "" {
		env = append(env, "RESTIC_CACHE_DIR="+cacheDir)
	}
	if repo.Password != "" {
		env = append(env, "RESTIC_PASSWORD="+repo.Password)
	}
	userVar, keyVar := "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY"
	if repo.Type == DestinationTypeFleet {
		userVar, keyVar = "RESTIC_REST_USERNAME", "RESTIC_REST_PASSWORD"
	}
	if repo.AccessKey != "" {
		env = append(env, userVar+"="+repo.AccessKey)
	}
	if repo.SecretKey != "" {
		env = append(env, keyVar+"="+repo.SecretKey)
	}
	if repo.Region != "" {
		env = append(env, "AWS_DEFAULT_REGION="+repo.Region)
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

// restic exit codes (restic >= 0.17.1): a missing or uninitialised
// repository exits 10 and a wrong password exits 12. Every other
// failure — bad S3 credentials ("Access Denied"), DNS/TLS errors, a
// missing binary — is treated as unreachable.
const (
	resticExitIncomplete     = 3
	resticExitNotInitialised = 10
	resticExitWrongPassword  = 12
)

// errIncompleteBackup marks a `restic backup` that exited 3: some source
// files could not be read, but restic still saved a snapshot of the rest.
var errIncompleteBackup = errors.New("some source files could not be read")

// stderrTailMax bounds how much of the child's output is folded into
// a message.
const stderrTailMax = 500

// scrubbedTail returns the last stderrTailMax runes of the child's
// output — stderr or stdout — with secret values scrubbed.
func scrubbedTail(output []byte, repo Repo) string {
	scrubbed := scrubSecrets(string(output), repo)
	runes := []rune(scrubbed)
	if len(runes) > stderrTailMax {
		runes = runes[len(runes)-stderrTailMax:]
	}
	return strings.TrimSpace(string(runes))
}

// readArgs builds the argv of a read-only restic command. On a fleet
// repository it adds --no-lock: rest-server refuses the lock file of a
// peer over its quota (507), and reading must keep working. args must
// start with the subcommand.
func readArgs(repo Repo, args ...string) []string {
	if repo.Type != DestinationTypeFleet {
		return args
	}
	return append([]string{args[0], "--no-lock"}, args[1:]...)
}

func (r Restic) run(ctx context.Context, repo Repo, args ...string) ([]byte, []byte, error) {
	cmd := exec.CommandContext(ctx, r.bin(), args...)
	cmd.Env = resticEnv(repo, r.CacheDir)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if repo.onRetry != nil {
		cmd.Stderr = io.MultiWriter(&stderr, newRetryLineWriter(repo.onRetry))
	}
	// Do not wait for ever on output pipes a killed restic left behind.
	cmd.WaitDelay = waitDelay
	err := cmd.Run()
	return stdout.Bytes(), stderr.Bytes(), err
}

// waitDelay is how long restic's output is still read after it exited
// or was killed.
const waitDelay = 5 * time.Second

// runErr wraps a failed restic call: the subcommand that failed, its
// scrubbed stderr (or the exit error when restic said nothing) and, when
// the caller's context fired while restic was still running, the context
// error. subcommand is the call's first argument, so the message names
// the command that failed.
func runErr(ctx context.Context, subcommand string, stderr []byte, err error, repo Repo) error {
	msg := strings.TrimSpace(string(stderr))
	if msg == "" {
		msg = err.Error()
	}
	msg = scrubSecrets(msg, repo)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("restic %s: %w: %s", subcommand, ctxErr, msg)
	}
	return fmt.Errorf("restic %s: %s", subcommand, msg)
}

// Backup runs `restic backup` with the given arguments — which must
// carry --json, the sources plus any --exclude and --limit flags.
// Status messages are passed to onStatus (which may be nil) as they
// arrive. It returns the summary message lines and, as the second
// value, everything else restic wrote as readable text, worth logging
// (scrubbed). Failures are reported with the repository secrets
// scrubbed, matching Init and Test.
func (r Restic) Backup(ctx context.Context, repo Repo, onStatus func(ResticStatus), args ...string) ([]byte, []byte, error) {
	cmd := exec.CommandContext(ctx, r.bin(), args...)
	cmd.Env = append(resticEnv(repo, r.CacheDir), "RESTIC_PROGRESS_FPS=1")
	stdoutStream := &resticStream{onStatus: onStatus, onRetry: repo.onRetry}
	stderrStream := &resticStream{onStatus: onStatus, onRetry: repo.onRetry}
	cmd.Stdout = stdoutStream
	cmd.Stderr = stderrStream
	err := cmd.Run()
	stdoutStream.flush()
	stderrStream.flush()
	stdout := append(stdoutStream.summary.Bytes(), stderrStream.summary.Bytes()...)
	stderr := append(stderrStream.text.Bytes(), stdoutStream.text.Bytes()...)
	if err == nil {
		return stdout, stderr, nil
	}
	var exitErr *exec.ExitError
	if ctx.Err() == nil && errors.As(err, &exitErr) && exitErr.ExitCode() == resticExitIncomplete {
		return stdout, stderr, fmt.Errorf("restic backup: %w: %s", errIncompleteBackup, scrubbedTail(stderr, repo))
	}
	return stdout, stderr, runErr(ctx, "backup", stderr, err, repo)
}

// Forget runs `restic forget` with the given arguments — the --keep-*
// flags built by forgetArgs — and returns its stdout and stderr. restic
// reports what it kept and removed on stdout; failures are reported
// with the repository secrets scrubbed, like Backup.
func (r Restic) Forget(ctx context.Context, repo Repo, args ...string) ([]byte, []byte, error) {
	stdout, stderr, err := r.run(ctx, repo, args...)
	if err == nil {
		return stdout, stderr, nil
	}
	return stdout, stderr, runErr(ctx, "forget", stderr, err, repo)
}

// Init initialises a new restic repository. If the context expires
// while restic is still running, the returned error wraps the context
// error.
func (r Restic) Init(ctx context.Context, repo Repo) error {
	_, stderr, err := r.run(ctx, repo, "init")
	if err == nil {
		return nil
	}
	return runErr(ctx, "init", stderr, err, repo)
}

// Test checks reachability of the repository by running
// `restic cat config` and classifies the failure as ok, not
// initialised (exit 10), wrong password (exit 12) or unreachable
// (anything else, including the caller's deadline firing while restic
// retries an unreachable backend). All failures are reported as
// outcomes with a one-line scrubbed Message and the fuller scrubbed
// Detail; the call itself does not fail.
func (r Restic) Test(ctx context.Context, repo Repo) TestResult {
	start := time.Now()
	stdout, stderr, err := r.run(ctx, repo, readArgs(repo, "cat", "config")...)
	if err == nil {
		return TestResult{Outcome: OutcomeOK}
	}

	combined := scrubSecrets(strings.TrimSpace(string(stderr)+"\n"+string(stdout)), repo)
	detail := []rune(redactURLCredentials(combined))
	if len(detail) > testDetailMax {
		detail = detail[len(detail)-testDetailMax:]
	}
	result := TestResult{Outcome: OutcomeUnreachable, Detail: err.Error() + ": " + string(detail)}

	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		switch exitErr.ExitCode() {
		case resticExitNotInitialised:
			result.Outcome, result.Message = OutcomeNotInitialised, "no repository at this location yet; initialise it"
			return result
		case resticExitWrongPassword:
			result.Outcome, result.Message = OutcomeWrongPassword, "wrong password or no key found"
			return result
		}
	}

	// Unreachable: restic retries unreachable backends, so the usual
	// signal is the deadline firing while restic is still retrying.
	var timedOut time.Duration
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		timedOut = time.Since(start).Round(100 * time.Millisecond)
	}
	result.Message = testMessage(repo, combined, scrubSecrets(err.Error(), repo), timedOut)
	return result
}
