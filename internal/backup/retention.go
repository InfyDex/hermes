package backup

import (
	"context"
	"os"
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
