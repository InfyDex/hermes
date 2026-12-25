package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/hermes-scheduler/hermes/internal/models"
)

// staleLockAge is the age from which restic considers a lock abandoned;
// a live restic refreshes its lock every few minutes.
const staleLockAge = 30 * time.Minute

var repoFileName = regexp.MustCompile(`^[0-9a-f]{64}$`)

// verifyFiles checks a repository without its password, reading only: restic names
// every file but config after the SHA-256 of its content, so damaged or
// altered files show up. It cannot tell that a file is missing, apart
// from the config and keys a repository cannot do without.
func verifyFiles(ctx context.Context, dir string) (status, message string) {
	locks, err := os.ReadDir(filepath.Join(dir, "locks"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return models.ReceiveCheckFailed, fmt.Sprintf("The locks cannot be read: %v", err)
	}
	for _, lock := range locks {
		if info, err := lock.Info(); err == nil && time.Since(info.ModTime()) < staleLockAge {
			return models.ReceiveCheckLocked, "The repository is in use."
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "config")); err != nil {
		return models.ReceiveCheckFailed, "The repository config is missing or cannot be read."
	}

	var damaged []string
	count, keys := 0, 0
	for _, sub := range []string{"keys", "snapshots", "index", "data"} {
		err := filepath.WalkDir(filepath.Join(dir, sub), func(path string, d fs.DirEntry, err error) error {
			if err == nil {
				err = ctx.Err()
			}
			// Other names are uploads in progress, not repository files.
			if err != nil || !d.Type().IsRegular() || !repoFileName.MatchString(d.Name()) {
				return err
			}
			sum, err := hashFile(path)
			if errors.Is(err, fs.ErrNotExist) {
				return nil // removed by the peer's restic meanwhile
			}
			if err != nil {
				return err
			}
			count++
			if sub == "keys" {
				keys++
			}
			if sum != d.Name() {
				damaged = append(damaged, sub+"/"+d.Name()[:8])
			}
			return nil
		})
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return models.ReceiveCheckFailed, fmt.Sprintf("The repository files cannot be read: %v", err)
		}
	}
	switch {
	case len(damaged) > 0:
		shown := damaged
		if len(shown) > 5 {
			shown = shown[:5]
		}
		return models.ReceiveCheckFailed, fmt.Sprintf("%d damaged files, such as %s.", len(damaged), strings.Join(shown, ", "))
	case keys == 0:
		return models.ReceiveCheckFailed, "The repository has no key."
	}
	return models.ReceiveCheckOK, fmt.Sprintf("%d files match their checksums; no password is shared, so missing files are not detected.", count)
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
