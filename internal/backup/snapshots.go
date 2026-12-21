package backup

import (
	"context"
	"encoding/json"
	"fmt"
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
	SnapshotID string    `json:"snapshot_id"`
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
	stdout, stderr, err := r.run(ctx, repo, args...)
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
