package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// ErrRestoreNotConfigured marks a restore request on a server without a
// restore root (Service.RestoreRoot and HERMES_RESTORE_DIR both unset).
var ErrRestoreNotConfigured = errors.New("backup: restore is not configured (set HERMES_RESTORE_DIR)")

// ErrPathNotFound marks a path that is not in the snapshot.
var ErrPathNotFound = errors.New("backup: path not found in snapshot")

func (s *Service) restoreRoot() string {
	if s.RestoreRoot != "" {
		return s.RestoreRoot
	}
	return os.Getenv(RestoreRootEnv)
}

// RestoreConfigured reports whether a restore root is set.
func (s *Service) RestoreConfigured() bool {
	return s.restoreRoot() != ""
}

// RestoreSnapshot restores includes (absolute snapshot paths; empty =
// everything) of a snapshot of destination id into the relative subdir
// target under the restore root. Bad input gives ErrInvalidBrowse, a
// restic or confinement failure ErrResticFailed (scrubbed).
func (s *Service) RestoreSnapshot(ctx context.Context, id int64, snapshotID string, includes []string, target string) (RestoreResult, error) {
	if err := validateSnapshotID(snapshotID); err != nil {
		return RestoreResult{}, fmt.Errorf("%w: %s", ErrInvalidBrowse, err.Error())
	}
	for _, inc := range includes {
		if err := validateAbsPath("include", inc); err != nil {
			return RestoreResult{}, fmt.Errorf("%w: %s", ErrInvalidBrowse, err.Error())
		}
	}
	if err := validateRestoreSubdir(target); err != nil {
		return RestoreResult{}, fmt.Errorf("%w: %s", ErrInvalidBrowse, err.Error())
	}
	repo, err := s.repoForID(id)
	if err != nil {
		return RestoreResult{}, err
	}
	root := s.restoreRoot()
	if root == "" {
		return RestoreResult{}, ErrRestoreNotConfigured
	}
	res, err := s.restic.Restore(ctx, repo, snapshotID, includes, filepath.Join(root, target), root)
	if err != nil {
		return RestoreResult{}, fmt.Errorf("%w: %s", ErrResticFailed, err.Error())
	}
	return res, nil
}

// validateRestoreSubdir accepts a non-empty relative path without NUL
// or ".." elements.
func validateRestoreSubdir(t string) error {
	if t == "" || strings.ContainsRune(t, 0) || strings.HasPrefix(t, "/") || strings.HasPrefix(t, `\`) {
		return fmt.Errorf("target %q must be a relative subdirectory name", t)
	}
	for _, el := range strings.FieldsFunc(t, func(r rune) bool { return r == '/' || r == '\\' }) {
		if el == ".." {
			return fmt.Errorf("target %q must not contain \"..\"", t)
		}
	}
	if path.Clean(t) == "." {
		return fmt.Errorf("target %q must name a subdirectory", t)
	}
	return nil
}

// StatSnapshotPath finds p in a snapshot of destination id by listing
// its parent directory; "/" is reported as a directory. Missing paths
// give ErrPathNotFound.
func (s *Service) StatSnapshotPath(ctx context.Context, id int64, snapshotID, p string) (Entry, error) {
	if err := validateSnapshotID(snapshotID); err != nil {
		return Entry{}, fmt.Errorf("%w: %s", ErrInvalidBrowse, err.Error())
	}
	if err := validateAbsPath("path", p); err != nil {
		return Entry{}, fmt.Errorf("%w: %s", ErrInvalidBrowse, err.Error())
	}
	p = path.Clean(p)
	if p == "/" {
		return Entry{Path: "/", Type: "dir"}, nil
	}
	entries, err := s.BrowseSnapshot(ctx, id, snapshotID, path.Dir(p))
	if err != nil {
		return Entry{}, err
	}
	for _, e := range entries {
		if e.Path == p {
			return e, nil
		}
	}
	return Entry{}, ErrPathNotFound
}

// DumpSnapshot streams p of a snapshot of destination id to w (a tar
// archive when isDir). No timeout is applied beyond ctx.
func (s *Service) DumpSnapshot(ctx context.Context, id int64, snapshotID, p string, isDir bool, w io.Writer) error {
	repo, err := s.repoForID(id)
	if err != nil {
		return err
	}
	if err := s.restic.Dump(ctx, repo, snapshotID, p, isDir, w); err != nil {
		return fmt.Errorf("%w: %s", ErrResticFailed, err.Error())
	}
	return nil
}
