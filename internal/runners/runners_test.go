package runners_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hermes-scheduler/hermes/internal/models"
	"github.com/hermes-scheduler/hermes/internal/runners"
)

func TestRegistry(t *testing.T) {
	reg := runners.NewRegistry()
	shell := runners.NewShellRunner(t.TempDir())
	reg.Register(shell)

	got, ok := reg.Get(models.RunnerTypeShell)
	if !ok || got.Type() != models.RunnerTypeShell {
		t.Fatalf("Get shell = %v, ok=%v", got, ok)
	}
	if _, ok := reg.Get(models.RunnerType("unknown")); ok {
		t.Fatal("expected unknown runner missing")
	}
}

func TestShellRunnerSuccess(t *testing.T) {
	r := runners.NewShellRunner(t.TempDir())
	job := &models.Job{Command: "echo hello"}
	var buf bytes.Buffer
	code, err := r.Execute(context.Background(), job, &buf)
	if err != nil || code != 0 {
		t.Fatalf("Execute: code=%d err=%v", code, err)
	}
	if !bytes.Contains(buf.Bytes(), []byte("hello")) {
		t.Fatalf("output = %q", buf.String())
	}
}

func TestShellRunnerFailureExitCode(t *testing.T) {
	r := runners.NewShellRunner(t.TempDir())
	job := &models.Job{Command: "exit 7"}
	var buf bytes.Buffer
	code, err := r.Execute(context.Background(), job, &buf)
	if err != nil || code != 7 {
		t.Fatalf("Execute: code=%d err=%v", code, err)
	}
}

func TestShellRunnerWithEnv(t *testing.T) {
	r := runners.NewShellRunner(t.TempDir())
	job := &models.Job{
		Command: "echo $MY_VAR",
		EnvVars: `{"MY_VAR":"hermes"}`,
	}
	var buf bytes.Buffer
	code, err := r.Execute(context.Background(), job, &buf)
	if err != nil || code != 0 {
		t.Fatalf("Execute: code=%d err=%v", code, err)
	}
	if !bytes.Contains(buf.Bytes(), []byte("hermes")) {
		t.Fatalf("output = %q", buf.String())
	}
}

func TestShellRunnerTimeout(t *testing.T) {
	r := runners.NewShellRunner(t.TempDir())
	job := &models.Job{Command: "sleep 10"}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	var buf bytes.Buffer
	code, err := r.Execute(ctx, job, &buf)
	if err == nil && code == 0 {
		t.Fatal("expected timeout or non-zero exit")
	}
}

func TestDockerRunnerEmptyCommand(t *testing.T) {
	r := runners.NewDockerRunner()
	var buf bytes.Buffer
	code, err := r.Execute(context.Background(), &models.Job{Command: ""}, &buf)
	if err != nil || code != -1 {
		t.Fatalf("code=%d err=%v", code, err)
	}
}

func TestDockerRunnerType(t *testing.T) {
	r := runners.NewDockerRunner()
	if r.Type() != models.RunnerTypeDocker {
		t.Fatalf("type = %q", r.Type())
	}
}

func TestNormalizePredefinedScript(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "job_1_script.sh")

	content := []byte{0xEF, 0xBB, 0xBF, '#', '!', '/', 'b', 'i', 'n', '/', 's', 'h', '\r', '\n', 'e', 'c', 'h', 'o', ' ', 'h', 'i', '\r', '\n'}
	if err := os.WriteFile(path, content, 0755); err != nil {
		t.Fatal(err)
	}

	job := &models.Job{
		PredefinedJobID: "docker_cleanup",
		Command:         path,
	}
	r := runners.NewShellRunner(dir)
	var buf bytes.Buffer
	code, err := r.Execute(context.Background(), job, &buf)
	if err != nil || code != 0 {
		t.Fatalf("code=%d err=%v out=%q", code, err, buf.String())
	}

	normalized, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := []byte("#!/bin/sh\necho hi\n")
	if !bytes.Equal(normalized, want) {
		t.Fatalf("normalized = %q, want %q", normalized, want)
	}
}

func TestNormalizePredefinedScriptTraversal(t *testing.T) {
	tmp := t.TempDir()
	scriptsDir := filepath.Join(tmp, "scripts")
	if err := os.MkdirAll(filepath.Join(scriptsDir, "job_x"), 0755); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(tmp, "evil_script.sh")
	content := []byte("#!/bin/sh\r\necho hi\r\n")
	if err := os.WriteFile(outside, content, 0755); err != nil {
		t.Fatal(err)
	}

	job := &models.Job{
		PredefinedJobID: "docker_cleanup",
		Command:         scriptsDir + "/job_x/../../evil_script.sh",
	}
	r := runners.NewShellRunner(scriptsDir)
	var buf bytes.Buffer
	_, _ = r.Execute(context.Background(), job, &buf)

	got, err := os.ReadFile(outside)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, content) {
		t.Fatalf("script outside scripts dir was modified via traversal: %q", got)
	}
}

func TestNormalizePredefinedScriptOutsideDir(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "job_2_script.sh")
	content := []byte("#!/bin/sh\r\necho hi\r\n")
	if err := os.WriteFile(outside, content, 0755); err != nil {
		t.Fatal(err)
	}

	job := &models.Job{
		PredefinedJobID: "docker_cleanup",
		Command:         outside,
	}
	r := runners.NewShellRunner(dir)
	var buf bytes.Buffer
	_, _ = r.Execute(context.Background(), job, &buf)

	got, err := os.ReadFile(outside)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, content) {
		t.Fatalf("script outside scripts dir was modified: %q", got)
	}
}

func TestDockerRunnerEcho(t *testing.T) {
	r := runners.NewDockerRunner()
	job := &models.Job{Command: "echo docker-test"}
	var buf bytes.Buffer
	code, err := r.Execute(context.Background(), job, &buf)
	if err != nil || code != 0 {
		t.Fatalf("code=%d err=%v out=%q", code, err, buf.String())
	}
}
