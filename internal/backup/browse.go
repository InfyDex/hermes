package backup

import (
	"context"
	"errors"
	"fmt"
)

// ErrInvalidBrowse marks a snapshot id or directory the browse calls
// reject before restic runs.
var ErrInvalidBrowse = errors.New("backup: invalid snapshot browse request")

// ErrResticFailed marks a failure of the restic call itself; the
// wrapped message is already scrubbed of repository secrets.
var ErrResticFailed = errors.New("backup: restic failed")

// repoForID loads destination id and opens its secrets.
func (s *Service) repoForID(id int64) (Repo, error) {
	if s.sealer == nil {
		return Repo{}, ErrBackupsDisabled
	}
	d, err := s.Get(id)
	if err != nil {
		return Repo{}, err
	}
	return s.repoFor(d)
}

// ListSnapshots lists the snapshots of destination id, narrowed by the
// filter. It returns ErrBackupsDisabled without a backup key,
// ErrDestinationNotFound for an unknown id, and an error wrapping
// ErrResticFailed (message scrubbed) when restic fails. TestTimeout
// applies when ctx has no deadline.
func (s *Service) ListSnapshots(ctx context.Context, id int64, filter SnapshotFilter) ([]Snapshot, error) {
	repo, err := s.repoForID(id)
	if err != nil {
		return nil, err
	}
	ctx, cancel := s.withTestTimeout(ctx)
	defer cancel()
	snaps, err := s.restic.Snapshots(ctx, repo, filter)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrResticFailed, err.Error())
	}
	return snaps, nil
}

// BrowseSnapshot lists one directory level of a snapshot of
// destination id. Errors are as for ListSnapshots, plus
// ErrInvalidBrowse for a bad snapshot id or directory.
func (s *Service) BrowseSnapshot(ctx context.Context, id int64, snapshotID, dir string) ([]Entry, error) {
	if err := validateSnapshotID(snapshotID); err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalidBrowse, err.Error())
	}
	if err := validateAbsPath("directory", dir); err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalidBrowse, err.Error())
	}
	repo, err := s.repoForID(id)
	if err != nil {
		return nil, err
	}
	ctx, cancel := s.withTestTimeout(ctx)
	defer cancel()
	entries, err := s.restic.ListFiles(ctx, repo, snapshotID, dir)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrResticFailed, err.Error())
	}
	return entries, nil
}
