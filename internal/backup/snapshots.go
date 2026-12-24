package backup

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Snapshot is one entry of a repository's snapshot list, as reported
// by `restic snapshots --json`.
type Snapshot struct {
	ID       string    `json:"id"`
	ShortID  string    `json:"short_id"`
	Time     time.Time `json:"time"`
	Hostname string    `json:"hostname"`
	Paths    []string  `json:"paths"`
	Tags     []string  `json:"tags"`
}

// SnapshotFilter narrows a snapshots listing. Zero values impose no
// constraint: Tag asks restic for snapshots carrying that tag, Host
// for the snapshots taken by one host. Both are handed to restic,
// which does the filtering; neither may carry repository secrets.
type SnapshotFilter struct {
	Tag  string
	Host string
}

// resticSnapshot is the wire shape of one element of
// `restic snapshots --json`.
type resticSnapshot struct {
	SnapshotID string    `json:"id"`
	ShortID    string    `json:"short_id"`
	Time       time.Time `json:"time"`
	Hostname   string    `json:"hostname"`
	Paths      []string  `json:"paths"`
	Tags       []string  `json:"tags"`
}

// Snapshots lists the repository's snapshots with
// `restic snapshots --json`, narrowed by the filter: Tag asks restic
// for the tag's snapshots, Host for one host. A repository without
// snapshots yields an empty list, not an error. Failures are reported
// with the repository secrets scrubbed, like Init, Test, Backup and
// Forget; a context that fires while restic runs is wrapped into the
// error.
func (r Restic) Snapshots(ctx context.Context, repo Repo, filter SnapshotFilter) ([]Snapshot, error) {
	args := []string{"snapshots", "--json"}
	if filter.Tag != "" {
		args = append(args, "--tag", filter.Tag)
	}
	if filter.Host != "" {
		args = append(args, "--host", filter.Host)
	}
	stdout, stderr, err := r.run(ctx, repo, readArgs(repo, args...)...)
	if err != nil {
		return nil, runErr(ctx, "snapshots", stderr, err, repo)
	}
	var wire []resticSnapshot
	if err := json.Unmarshal(stdout, &wire); err != nil {
		return nil, fmt.Errorf("backup: parse restic snapshots output: %s", scrubSecrets(err.Error(), repo))
	}
	snapshots := make([]Snapshot, 0, len(wire))
	for _, s := range wire {
		snapshots = append(snapshots, Snapshot{
			ID:       s.SnapshotID,
			ShortID:  s.ShortID,
			Time:     s.Time,
			Hostname: s.Hostname,
			Paths:    s.Paths,
			Tags:     s.Tags,
		})
	}
	return snapshots, nil
}

// Entry is one directory entry of a snapshot, as listed by
// `restic ls --json` — one level, non-recursive. Type is restic's
// node type ("file", "dir" or "symlink").
type Entry struct {
	Name  string    `json:"name"`
	Path  string    `json:"path"`
	Type  string    `json:"type"`
	Size  int64     `json:"size"`
	Mtime time.Time `json:"mtime"`
}

// resticLsEntry is the wire shape of one line of `restic ls --json`.
// Node lines carry no parent field; ListFiles derives the parent
// from Path. StructType is restic's struct type — only "node" lines
// are directory entries; other structs are ignored.
type resticLsEntry struct {
	Name       string    `json:"name"`
	Type       string    `json:"type"`
	Path       string    `json:"path"`
	Size       int64     `json:"size"`
	Mtime      time.Time `json:"mtime"`
	StructType string    `json:"struct_type"`
}

// snapshotIDPattern matches a full or short restic snapshot id: 8 to
// 64 lowercase hex characters. "latest" is accepted alongside it.
var snapshotIDPattern = regexp.MustCompile(`^[0-9a-f]{8,64}$`)

// ListFiles lists one directory level of a snapshot with
// `restic ls --json` — non-recursive, so the result holds the entries
// of dir only, not of its subdirectories. restic prints one JSON
// object per line: the first line describes the snapshot itself and
// is skipped; the remaining lines are directory entries, and only
// those whose path's parent directory is dir are kept. snapshotID
// must be a full or short hex snapshot id (8 to 64 lowercase hex
// characters) or "latest"; dir must be an absolute path without NUL
// bytes. The "--" ends restic's flag parsing, so dir can never be
// mistaken for a flag. Failures are reported with the repository
// secrets scrubbed; a context that fires while restic runs is wrapped
// into the error.
func (r Restic) ListFiles(ctx context.Context, repo Repo, snapshotID, dir string) ([]Entry, error) {
	if snapshotID != "latest" && !snapshotIDPattern.MatchString(snapshotID) {
		return nil, fmt.Errorf("backup: snapshot id %q is not 8-64 hex characters or \"latest\"", snapshotID)
	}
	if !filepath.IsAbs(dir) || strings.ContainsRune(dir, 0) {
		return nil, fmt.Errorf("backup: directory %q is not an absolute path without NUL bytes", dir)
	}
	args := []string{"ls", "--json", snapshotID, "--", dir}
	stdout, stderr, err := r.run(ctx, repo, readArgs(repo, args...)...)
	if err != nil {
		return nil, runErr(ctx, "ls", stderr, err, repo)
	}
	return parseLsOutput(stdout, dir, repo)
}

// parseLsOutput turns the line-per-object output of `restic ls
// --json` into the entries of dir: the first non-empty line is the
// snapshot object and is skipped; every later line that parses becomes
// an Entry when it is a node struct (struct_type "node" or absent)
// and its path's parent directory is dir — restic node lines carry no
// parent field, so the parent is derived from the path. An
// unparseable line is an error with the repository secrets scrubbed.
func parseLsOutput(stdout []byte, dir string, repo Repo) ([]Entry, error) {
	entries := make([]Entry, 0)
	want := path.Clean(dir)
	seenSnapshot := false
	for _, line := range strings.Split(string(stdout), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if !seenSnapshot {
			seenSnapshot = true
			continue
		}
		var e resticLsEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			return nil, fmt.Errorf("backup: parse restic ls output: %s", scrubSecrets(err.Error(), repo))
		}
		if e.StructType != "" && e.StructType != "node" {
			continue
		}
		if path.Dir(e.Path) != want {
			continue
		}
		entries = append(entries, Entry{
			Name:  e.Name,
			Path:  e.Path,
			Type:  e.Type,
			Size:  e.Size,
			Mtime: e.Mtime,
		})
	}
	return entries, nil
}
