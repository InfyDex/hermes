package runners

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/hermes-scheduler/hermes/internal/models"
)

// ShellRunner executes commands via sh -c.
type ShellRunner struct {
	scriptsDir string
}

func NewShellRunner(scriptsDir string) *ShellRunner {
	return &ShellRunner{scriptsDir: scriptsDir}
}

func (r *ShellRunner) Type() models.RunnerType { return models.RunnerTypeShell }

func (r *ShellRunner) Execute(ctx context.Context, job *models.Job, output io.Writer) (int, error) {
	normalizePredefinedScript(job, r.scriptsDir)

	cmd := exec.CommandContext(ctx, "sh", "-c", job.Command)
	if job.WorkingDir != "" {
		cmd.Dir = job.WorkingDir
	}
	applyEnv(cmd, job.EnvVars)
	cmd.Stdout = output
	cmd.Stderr = output

	err := cmd.Run()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			return exitErr.ExitCode(), nil
		}
		return -1, err
	}
	return 0, nil
}

func normalizePredefinedScript(job *models.Job, scriptsDir string) {
	if job == nil || job.PredefinedJobID == "" {
		return
	}

	path := filepath.Clean(strings.TrimSpace(job.Command))
	dir := filepath.Clean(scriptsDir)
	base := filepath.Base(path)
	if filepath.Dir(path) != dir || !strings.HasPrefix(base, "job_") || !strings.HasSuffix(base, "_script.sh") {
		return
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return
	}

	normalized := bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	normalized = bytes.ReplaceAll(normalized, []byte("\r\n"), []byte("\n"))
	normalized = bytes.ReplaceAll(normalized, []byte("\r"), []byte("\n"))
	if bytes.Equal(data, normalized) {
		return
	}

	if err := os.WriteFile(path, normalized, 0755); err == nil {
		_ = os.Chmod(path, 0755)
	}
}

// DockerRunner executes docker CLI commands directly.
type DockerRunner struct{}

func NewDockerRunner() *DockerRunner { return &DockerRunner{} }

func (r *DockerRunner) Type() models.RunnerType { return models.RunnerTypeDocker }

func (r *DockerRunner) Execute(ctx context.Context, job *models.Job, output io.Writer) (int, error) {
	parts := strings.Fields(job.Command)
	if len(parts) == 0 {
		return -1, nil
	}
	cmd := exec.CommandContext(ctx, parts[0], parts[1:]...)
	if job.WorkingDir != "" {
		cmd.Dir = job.WorkingDir
	}
	applyEnv(cmd, job.EnvVars)
	cmd.Stdout = output
	cmd.Stderr = output

	err := cmd.Run()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			return exitErr.ExitCode(), nil
		}
		return -1, err
	}
	return 0, nil
}

func applyEnv(cmd *exec.Cmd, envJSON string) {
	// Start with the parent (system) environment to preserve PATH, HOME,
	// etc., append the job's own variables, then drop the hermes secrets
	// so they can never reach the job — not via inheritance and not via
	// the job's env_vars.
	env := os.Environ()
	if envJSON != "" && envJSON != "{}" {
		var envMap map[string]string
		if err := json.Unmarshal([]byte(envJSON), &envMap); err == nil {
			for k, v := range envMap {
				env = append(env, k+"="+v)
			}
		}
	}
	cmd.Env = stripHermesSecrets(env)
}
