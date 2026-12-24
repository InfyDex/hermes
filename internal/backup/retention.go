package backup

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/hermes-scheduler/hermes/internal/models"
)

// forgetArgs builds the argv of `restic forget` (without the binary) as
// a pure function: one --keep-* flag per age bucket the plan keeps a
// positive count of, in the order restic documents them, and --prune
// when the destination may be pruned.
//
// It returns nil when the plan keeps nothing in any bucket: a forget
// without a keep policy leaves the repository untouched, and one
// carrying --prune on its own would delete every snapshot the
// repository holds. The caller skips the step in that case.
func forgetArgs(retention models.BackupRetention, prune bool) []string {
	buckets := []struct {
		flag  string
		count int
	}{
		{"--keep-last", retention.KeepLast},
		{"--keep-daily", retention.KeepDaily},
		{"--keep-weekly", retention.KeepWeekly},
		{"--keep-monthly", retention.KeepMonthly},
		{"--keep-yearly", retention.KeepYearly},
	}
	args := []string{"forget"}
	kept := 0
	for _, bucket := range buckets {
		if bucket.count <= 0 {
			continue
		}
		args = append(args, bucket.flag, strconv.Itoa(bucket.count))
		kept++
	}
	if kept == 0 {
		return nil
	}
	if prune {
		args = append(args, "--prune")
	}
	return args
}

// planTagPrefix starts the restic tag every backup of a plan carries.
const planTagPrefix = "hermes-plan-"

var planTagPattern = regexp.MustCompile("^" + planTagPrefix + `\d+-\d+$`)

// planTag is what retention selects a plan's snapshots by: paths change
// with every run that has pre-steps (the staging directory) and the
// host name with every new container. The creation time keeps plans
// apart that got the same id in different databases.
func planTag(plan *models.BackupPlan) string {
	return fmt.Sprintf("%s%d-%d", planTagPrefix, plan.ID, plan.CreatedAt.Unix())
}

// planTags returns the distinct plan tags of the snapshots, sorted.
func planTags(snapshots []Snapshot) []string {
	var tags []string
	for _, snapshot := range snapshots {
		for _, tag := range snapshot.Tags {
			if planTagPattern.MatchString(tag) {
				tags = append(tags, tag)
			}
		}
	}
	slices.Sort(tags)
	return slices.Compact(tags)
}

// scopeForget limits a forget to the snapshots carrying one of the tags
// and applies the keep counts per tag, whatever their paths and host.
// Without a tag restic would select every snapshot: never call it so.
func scopeForget(args, tags []string) []string {
	for _, tag := range tags {
		args = append(args, "--tag", tag)
	}
	return append(args, "--group-by", "tags")
}

// applyRetention applies the plan's retention policy to the repository
// after a successful backup: `restic forget` with the plan's keep
// counts, pruning only when the destination is flagged as prunable. A
// repository that must not be pruned from the sender — an append-only
// one, such as a Fleet peer repository (phase 4) — is stored with the
// flag false, so the run only marks snapshots as forgotten and leaves
// the space they held to whoever may prune.
//
// A failed forget is returned as an error so the caller can record it as
// the run's warning: the backup itself succeeded, and snapshots that
// should have been forgotten are worth saying out loud without failing
// the run. A plan with no keep counts gets no forget at all.
func (s *Service) applyRetention(ctx context.Context, plan *models.BackupPlan, destination *models.BackupDestination, repo Repo, logFile *os.File) error {
	args := forgetArgs(plan.Retention, destination.Prune)
	if args == nil {
		logRunLine(logFile, "retention: the plan keeps no snapshots by age, skipping restic forget")
		return nil
	}
	args = scopeForget(args, []string{planTag(plan)})
	logRunLine(logFile, "restic %s", strings.Join(args, " "))
	stdout, stderr, err := s.restic.Forget(ctx, repo, args...)
	writeResticOutput(logFile, stderr, repo)
	if err != nil {
		return err
	}
	if summary := scrubbedTail(stdout, repo); summary != "" {
		logRunLine(logFile, "retention output:\n%s", summary)
	}
	logRunLine(logFile, "retention: forget finished")
	return nil
}
