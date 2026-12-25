package backup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// RestoreRootEnv names the environment variable that supplies the
// restore root when the caller passes none.
const RestoreRootEnv = "HERMES_RESTORE_DIR"

// restoreWaitDelay bounds how long a restic call keeps waiting for its
// pipes after the context is done.
const restoreWaitDelay = 5 * time.Second

// RestoreResult summarises a finished restore.
type RestoreResult struct {
	Files int64
	Bytes int64
}

// resticRestoreSummary is the wire shape of the summary line of
// `restic restore --json`.
type resticRestoreSummary struct {
	MessageType   string `json:"message_type"`
	TotalFiles    int64  `json:"total_files"`
	FilesRestored int64  `json:"files_restored"`
	TotalBytes    int64  `json:"total_bytes"`
	BytesRestored int64  `json:"bytes_restored"`
}

func validateSnapshotID(id string) error {
	if id != "latest" && !snapshotIDPattern.MatchString(id) {
		return fmt.Errorf("backup: snapshot id %q is not 8-64 hex characters or \"latest\"", id)
	}
	return nil
}

// validateAbsPath checks an absolute, NUL-free path without ".."
// elements.
func validateAbsPath(what, p string) error {
	if strings.ContainsRune(p, 0) || !filepath.IsAbs(p) {
		return fmt.Errorf("backup: %s %q is not an absolute path without NUL bytes", what, p)
	}
	for _, part := range strings.Split(p, "/") {
		if part == ".." {
			return fmt.Errorf("backup: %s %q contains \"..\"", what, p)
		}
	}
	return nil
}

// within reports whether p is root or lies below it.
func within(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, "../"))
}

// confineTarget validates targetDir against the restore root (the
// restoreRoot argument, else HERMES_RESTORE_DIR) and returns the cleaned
// target. The target must lie inside the root and may not be "/".
func confineTarget(targetDir, restoreRoot string) (string, error) {
	if err := validateAbsPath("target directory", targetDir); err != nil {
		return "", err
	}
	target := path.Clean(targetDir)
	if target == "/" {
		return "", errors.New("backup: target directory must not be \"/\"")
	}
	if restoreRoot == "" {
		restoreRoot = os.Getenv(RestoreRootEnv)
	}
	if restoreRoot == "" {
		return "", errors.New("backup: no restore root configured")
	}
	if err := validateAbsPath("restore root", restoreRoot); err != nil {
		return "", err
	}
	root := path.Clean(restoreRoot)
	if !within(root, target) {
		return "", fmt.Errorf("backup: target directory %q is outside the restore root", target)
	}
	return target, nil
}

// globEscaper makes a literal path safe as a restic include or exclude
// pattern, which would otherwise read *, ?, [ and \ as glob syntax and silently
// restore nothing for a file such as "a[1].txt".
var globEscaper = strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`)

// Restore runs `restic restore <id> --target <targetDir> [--include p...]
// --json`. targetDir must be absolute, not "/", and inside the restore
// root (restoreRoot, else HERMES_RESTORE_DIR); it is created 0700 when
// missing. includes must be absolute paths without NUL or "..". The
// restic summary line supplies the counts; a missing or unparseable
// summary leaves them zero. Failures carry the scrubbed stderr.
func (r Restic) Restore(ctx context.Context, repo Repo, snapshotID string, includes []string, targetDir, restoreRoot string) (RestoreResult, error) {
	if err := validateSnapshotID(snapshotID); err != nil {
		return RestoreResult{}, err
	}
	for _, inc := range includes {
		if err := validateAbsPath("include", inc); err != nil {
			return RestoreResult{}, err
		}
	}
	target, err := confineTarget(targetDir, restoreRoot)
	if err != nil {
		return RestoreResult{}, err
	}
	if err := os.MkdirAll(target, 0o700); err != nil {
		return RestoreResult{}, fmt.Errorf("backup: create target directory: %w", err)
	}
	// Re-check after symlink resolution so a link inside the root cannot
	// lead the restore elsewhere.
	root := restoreRoot
	if root == "" {
		root = os.Getenv(RestoreRootEnv)
	}
	realTarget, err1 := filepath.EvalSymlinks(target)
	realRoot, err2 := filepath.EvalSymlinks(path.Clean(root))
	if err1 != nil || err2 != nil || !within(realRoot, realTarget) {
		return RestoreResult{}, fmt.Errorf("backup: target directory %q is outside the restore root", target)
	}

	args := []string{"restore", snapshotID, "--target", realTarget, "--json"}
	for _, inc := range includes {
		args = append(args, "--include", globEscaper.Replace(inc))
	}
	var stdout bytes.Buffer
	stderr, err := r.runGroup(ctx, repo, &stdout, readArgs(repo, args...)...)
	if err != nil {
		return RestoreResult{}, runErr(ctx, "restore", stderr, err, repo)
	}
	return parseRestoreSummary(stdout.Bytes()), nil
}

// parseRestoreSummary extracts the counts from the summary line; any
// line that is not a summary, or does not parse, is ignored.
func parseRestoreSummary(stdout []byte) RestoreResult {
	var res RestoreResult
	for _, line := range strings.Split(string(stdout), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var s resticRestoreSummary
		if json.Unmarshal([]byte(line), &s) != nil || s.MessageType != "summary" {
			continue
		}
		res = RestoreResult{Files: s.FilesRestored, Bytes: s.BytesRestored}
		if res.Files == 0 {
			res.Files = s.TotalFiles
		}
		if res.Bytes == 0 {
			res.Bytes = s.TotalBytes
		}
	}
	return res
}

// Dump runs `restic dump <id> -- <filePath>` and streams its stdout to
// w. For a directory (isDir) restic is asked for a tar archive. Same
// snapshot id and path validation as Restore.
func (r Restic) Dump(ctx context.Context, repo Repo, snapshotID, filePath string, isDir bool, w io.Writer) error {
	if err := validateSnapshotID(snapshotID); err != nil {
		return err
	}
	if err := validateAbsPath("file path", filePath); err != nil {
		return err
	}
	args := []string{"dump"}
	if isDir {
		args = append(args, "--archive", "tar")
	}
	args = append(args, snapshotID, "--", filePath)
	stderr, err := r.runGroup(ctx, repo, w, readArgs(repo, args...)...)
	if err != nil {
		return runErr(ctx, "dump", stderr, err, repo)
	}
	return nil
}

// runGroup runs restic with stdout streamed to w, in its own process
// group so a firing context kills restic and any helper it spawned.
// It returns the captured stderr.
func (r Restic) runGroup(ctx context.Context, repo Repo, w io.Writer, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, r.bin(), args...)
	cmd.Env = resticEnv(repo, r.CacheDir)
	cmd.Stdout = w
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
			if errors.Is(err, syscall.ESRCH) {
				return os.ErrProcessDone
			}
			return err
		}
		return nil
	}
	cmd.WaitDelay = restoreWaitDelay
	err := cmd.Run()
	return stderr.Bytes(), err
}
