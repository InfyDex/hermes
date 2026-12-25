package backup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/hermes-scheduler/hermes/internal/models"
)

// PreStepRunner executes one pre-step command. argv is the full
// command line (argv[0] is the binary); the runner must capture the
// command's stdout into outFile, which lives inside the run's staging
// directory. Implementations must never put secrets in argv or log
// them; the command itself is user configuration, so error messages
// should carry only the step description and a bounded stderr tail.
type PreStepRunner interface {
	Run(ctx context.Context, argv []string, outFile string) error
}

// BuildPreStepCommand builds the argv for one pre-step as a pure
// function, so it can be tested without Docker. The dump types run
// their tool inside the step's container via `docker exec`; the custom
// type runs `sh -c <command>` inside the container, or — when Container
// is empty — directly on the host. The dump tools write to stdout; the
// runner stores that output under the step's OutputFile. Secrets are
// never placed in argv.
//
// TODO: injecting secrets into the step environment (e.g. `docker
// exec -e` from encrypted settings) is not implemented; until it is,
// pre-steps must not need credentials beyond what their container or
// the host already provides.
func BuildPreStepCommand(step models.BackupPreStep) ([]string, error) {
	if err := checkPreStepTarget(step); err != nil {
		return nil, err
	}
	var inner []string
	switch step.Type {
	case models.PreStepTypePGDumpAll:
		inner = []string{"pg_dumpall"}
	case models.PreStepTypeMySQL:
		inner = []string{"mysqldump", "--all-databases"}
	case models.PreStepTypeMongoDump:
		inner = []string{"mongodump", "--archive"}
	case models.PreStepTypeCustom:
		if strings.TrimSpace(step.Command) == "" {
			return nil, errors.New("backup: custom pre-step requires a command")
		}
		inner = []string{"sh", "-c", step.Command}
	default:
		return nil, fmt.Errorf("backup: pre-step has unknown type %q", step.Type)
	}
	if step.Container == "" {
		if step.Type != models.PreStepTypeCustom {
			return nil, fmt.Errorf("backup: %s pre-step requires a container", step.Type)
		}
		return inner, nil
	}
	argv := []string{"docker", "exec"}
	if step.User != "" {
		argv = append(argv, "-u", step.User)
	}
	argv = append(argv, step.Container)
	return append(argv, inner...), nil
}

// preStepContainerPattern matches Docker container names: they must
// start with an alphanumeric and contain only alphanumerics, dots,
// underscores and hyphens. A value starting with "-" (e.g.
// "--privileged") would be parsed as a docker exec option instead of a
// container name, so only this charset is accepted.
var preStepContainerPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

// checkPreStepTarget is the runner-side defense in depth against
// docker exec option injection: plan validation (models) rejects these
// at save time, but BuildPreStepCommand must also refuse to build a
// dangerous argv for unvalidated input (older rows, direct database
// edits). The user is only checked for a leading "-": it reaches
// docker as the value of -u, where a dash-led value could be parsed as
// an option.
func checkPreStepTarget(step models.BackupPreStep) error {
	if step.Container != "" && !preStepContainerPattern.MatchString(step.Container) {
		return fmt.Errorf("backup: pre-step container %q is not a valid container name", step.Container)
	}
	if strings.HasPrefix(step.User, "-") {
		return errors.New(`backup: pre-step user must not start with "-"`)
	}
	return nil
}

// preStepPassthroughEnv lists the parent-environment variables a
// pre-step command may need: PATH/HOME plus the Docker client
// settings that tell it which daemon to talk to. Everything else in
// the parent environment (in particular hermes secrets) is not passed
// to the child.
var preStepPassthroughEnv = []string{
	"PATH",
	"HOME",
	"DOCKER_HOST",
	"DOCKER_CONTEXT",
	"DOCKER_CONFIG",
	"DOCKER_CERT_PATH",
	"DOCKER_TLS_DIR",
	"DOCKER_API_VERSION",
	"DOCKER_CLIENT_TIMEOUT",
}

// preStepEnv builds the child environment: an allowlist of parent
// settings, so hermes secrets are never inherited by the command.
func preStepEnv() []string {
	env := make([]string, 0, len(preStepPassthroughEnv))
	for _, name := range preStepPassthroughEnv {
		if value, ok := os.LookupEnv(name); ok && value != "" {
			env = append(env, name+"="+value)
		}
	}
	return env
}

// preStepStderrTail returns the last stderrTailMax runes of the
// command's stderr, for folding into an error message. Callers must
// treat the result as potentially sensitive: a custom pre-step command
// can echo credentials or other secrets to stderr, and the tail ends
// up in run logs and notifications.
func preStepStderrTail(stderr *bytes.Buffer) string {
	runes := []rune(stderr.String())
	if len(runes) > stderrTailMax {
		runes = runes[len(runes)-stderrTailMax:]
	}
	return strings.TrimSpace(string(runes))
}

// preStepWaitDelay bounds how long cmd.Run keeps waiting after the
// context is done or the command exits, for children that escaped the
// process-group kill (e.g. by calling setsid): the command and its I/O
// pipes are then shut down instead of waited on forever.
const preStepWaitDelay = 5 * time.Second

// DockerPreStepRunner runs pre-step commands with exec.CommandContext,
// capturing stdout into the given output file (created or truncated,
// mode 0600) and folding a bounded stderr tail into errors. It is the
// default runner for PreStepExecutor.
//
// The command runs in its own process group and the whole group is
// killed when the context is done, so a command that leaves background
// children behind (e.g. `sh -c "sleep 8 & sleep 8"`) cannot keep the
// step running past its deadline. A command that exits successfully
// but leaves a child holding the output pipes open fails with
// os/exec.ErrWaitDelay after preStepWaitDelay instead of hanging.
type DockerPreStepRunner struct{}

// Run executes argv and stores the command's stdout in outFile.
func (DockerPreStepRunner) Run(ctx context.Context, argv []string, outFile string) error {
	if len(argv) == 0 {
		return errors.New("backup: pre-step command is empty")
	}
	f, err := os.OpenFile(outFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("backup: pre-step: create output file: %w", err)
	}
	defer f.Close()

	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = preStepEnv()
	cmd.Stdout = f
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	// Kill the whole process group, not just the direct child: a custom
	// command's background grandchildren inherit the output pipes, and
	// killing only the direct child would leave cmd.Run blocked until
	// those grandchildren exit on their own (blowing the deadline).
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		// A negative pid signals the whole process group.
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
			if errors.Is(err, syscall.ESRCH) {
				// The group is already gone; let Wait report the
				// command's own exit status.
				return os.ErrProcessDone
			}
			return err
		}
		return nil
	}
	// Backstop for children that escaped the group: shut the command and
	// its pipes down shortly after the context is done instead of
	// waiting forever.
	cmd.WaitDelay = preStepWaitDelay
	if err := cmd.Run(); err != nil {
		// The command may be a user-supplied custom command that could
		// contain secrets, so argv is deliberately not included here.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("backup: pre-step: %w: %s", ctxErr, preStepStderrTail(&stderr))
		}
		if tail := preStepStderrTail(&stderr); tail != "" {
			return fmt.Errorf("backup: pre-step: %w: %s", err, tail)
		}
		return fmt.Errorf("backup: pre-step: %w", err)
	}
	return nil
}

// stagingDirPrefix is the name prefix of every per-run staging
// directory. SweepStaleStaging uses it to tell crash leftovers from
// anything else that may sit in the staging base.
const stagingDirPrefix = "plan-"

// StagingDirFor returns the staging directory path of a plan:
// <base>/plan-<id>. It does not create the directory. The path is the
// same for every run, so restic finds the previous snapshot (same host
// and paths) as parent. Runs of one plan must therefore never overlap;
// RunPlan guarantees that.
func StagingDirFor(base string, planID int64) string {
	return filepath.Join(base, fmt.Sprintf("%s%d", stagingDirPrefix, planID))
}

// createStagingDir makes stagingDir an empty directory with mode 0700,
// removing whatever a crashed run left there.
func createStagingDir(stagingDir string) error {
	if err := Cleanup(stagingDir); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(stagingDir), 0o700); err != nil {
		return err
	}
	return os.Mkdir(stagingDir, 0o700)
}

// Cleanup removes a staging directory and everything in it. An empty
// path is a no-op; removing a missing directory is not an error.
func Cleanup(stagingDir string) error {
	if stagingDir == "" {
		return nil
	}
	return os.RemoveAll(stagingDir)
}

// SourcesWithStaging returns sources with the staging directory
// appended, so the pre-step dumps are included in the backup. The
// staging directory is appended at most once; an empty staging
// directory returns sources unchanged.
func SourcesWithStaging(sources []string, stagingDir string) []string {
	if stagingDir == "" {
		return sources
	}
	for _, source := range sources {
		if source == stagingDir {
			return sources
		}
	}
	out := make([]string, 0, len(sources)+1)
	out = append(out, sources...)
	return append(out, stagingDir)
}

// checkStagingOutputFile re-validates a pre-step's output file name as
// defense in depth: plans are validated when saved, but the executor
// must not trust stored rows (older data, direct database edits),
// because the name is joined into the staging directory path.
func checkStagingOutputFile(name string) error {
	if strings.TrimSpace(name) == "" {
		return errors.New("backup: pre-step output file is required")
	}
	if name == "." || name == ".." || filepath.Base(name) != name || filepath.IsAbs(name) {
		return fmt.Errorf("backup: pre-step output file %q must be a plain file name", name)
	}
	if strings.ContainsAny(name, "\n\r\x00") {
		return errors.New("backup: pre-step output file must not contain newlines or NUL bytes")
	}
	return nil
}

// PreStepExecutor runs a plan's pre-steps into the plan's staging
// directory. StagingBase is the base directory (config
// HERMES_BACKUP_STAGING_DIR); Timeout, when positive, bounds each step
// whose caller's context has no deadline of its own — zero, the
// default, means no limit, as dumping a large database can take
// hours; Runner executes the commands and defaults to
// DockerPreStepRunner when nil.
//
// Staging directories left behind by a crash (the process died before
// Cleanup ran) are swept at startup by SweepStaleStaging, which the
// backup run orchestrator calls once before any run can start.
type PreStepExecutor struct {
	StagingBase string
	Timeout     time.Duration
	Runner      PreStepRunner
	// OnStep, when set, is called before each step runs.
	OnStep func(models.BackupPreStep)
}

// Run executes the pre-steps in order and returns the staging
// directory holding their output files. With no steps it returns an
// empty path and creates nothing. The directory is
// emptied first and is private (0700). Callers must not run the same
// plan concurrently. On the first failure it removes the
// staging directory and returns the error; on success it returns the
// directory and leaves cleanup to the caller, who must remove it after
// the backup run finishes.
func (e PreStepExecutor) Run(ctx context.Context, planID int64, steps []models.BackupPreStep) (string, error) {
	if len(steps) == 0 {
		return "", nil
	}
	if e.StagingBase == "" {
		return "", errors.New("backup: pre-step staging base directory is not configured")
	}
	runner := e.Runner
	if runner == nil {
		runner = DockerPreStepRunner{}
	}
	stagingDir := StagingDirFor(e.StagingBase, planID)
	if err := createStagingDir(stagingDir); err != nil {
		return "", fmt.Errorf("backup: pre-step: create staging directory: %w", err)
	}
	for i, step := range steps {
		if err := checkStagingOutputFile(step.OutputFile); err != nil {
			_ = Cleanup(stagingDir)
			return "", err
		}
		argv, err := BuildPreStepCommand(step)
		if err != nil {
			_ = Cleanup(stagingDir)
			return "", err
		}
		outFile := filepath.Join(stagingDir, step.OutputFile)
		if e.OnStep != nil {
			e.OnStep(step)
		}
		if err := e.runStep(ctx, runner, argv, outFile, i, step.Type); err != nil {
			_ = Cleanup(stagingDir)
			return "", err
		}
	}
	return stagingDir, nil
}

// runStep runs one pre-step, under the executor's Timeout when one is
// set and the caller's context carries no deadline.
func (e PreStepExecutor) runStep(ctx context.Context, runner PreStepRunner, argv []string, outFile string, index int, stepType string) error {
	if _, ok := ctx.Deadline(); !ok && e.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, e.Timeout)
		defer cancel()
	}
	if err := runner.Run(ctx, argv, outFile); err != nil {
		return fmt.Errorf("backup: pre-step %d (%s): %w", index, stepType, err)
	}
	return nil
}
