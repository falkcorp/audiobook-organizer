// file: internal/maintenance/jobs/retention_and_hygiene.go
// guid: e7c9d4a2-f1b3-49a8-8c4f-7d2e5a1f3c9e

package jobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/maintenance"
)

func init() { maintenance.Register(&retentionAndHygieneJob{}) }

type retentionAndHygieneJob struct{}

func (j *retentionAndHygieneJob) ID() string       { return "retention-and-hygiene" }
func (j *retentionAndHygieneJob) Name() string     { return "Retention & Dead-Prefix Hygiene" }
func (j *retentionAndHygieneJob) Category() string { return "maintenance" }
func (j *retentionAndHygieneJob) DefaultParams() any {
	return struct {
		DryRun bool `json:"dry_run"`
	}{DryRun: true}
}
func (j *retentionAndHygieneJob) Description() string {
	return "Delete stale operation logs, purge old operation records, and clean dead prefixes (one-off book:series:, book:author:)"
}
func (j *retentionAndHygieneJob) CanResume() bool { return true }

func (j *retentionAndHygieneJob) Run(ctx context.Context, store maintenance.JobStore, reporter maintenance.ProgressReporter, dryRun bool) error {
	slog.Info("retention-and-hygiene job starting", "dry_run", dryRun)

	// (1) Operation/OperationLog retention sweep: delete older than N days (default 90).
	operationRetentionDays := config.AppConfig.OperationLogRetentionDays
	if operationRetentionDays <= 0 {
		operationRetentionDays = 90
	}
	cutoffTime := time.Now().AddDate(0, 0, -operationRetentionDays)

	slog.Info("retention-and-hygiene: operation log retention",
		"retention_days", operationRetentionDays,
		"cutoff_time", cutoffTime)

	// Phase (1) is three steps: one listing call, a pure decision over the rows
	// it returned, and — only outside a dry run — the deletion. dryRun is
	// branched on here instead of being threaded down, so neither the selection
	// nor the deletion has a mode it could get wrong.
	expired, err := expiredOperationIDs(ctx, store, cutoffTime)
	if err != nil {
		slog.Error("retention-and-hygiene: operation scan failed", "error", err)
		return fmt.Errorf("operation retention sweep: %w", err)
	}

	operationsCut := len(expired)
	if dryRun {
		for _, id := range expired {
			slog.Debug("dry-run: would delete operation", "op_id", id)
		}
	} else {
		operationsCut, err = deleteOperations(ctx, store, expired)
		if err != nil {
			slog.Error("retention-and-hygiene: operation deletion failed", "error", err)
			return fmt.Errorf("operation retention sweep: %w", err)
		}
	}
	slog.Info("retention-and-hygiene: operations processed",
		"count", operationsCut, "dry_run", dryRun)

	// (2) Dead-prefix sweep: one-off cleanup of residual book:series: and book:author: keys.
	// These prefix indexes were removed in Task 3.4 (replaced by memdb queries) but may
	// still exist in production databases that pre-date the removal.
	// Guard with versioned flag to prevent re-running on every maintenance cycle.
	flagName := "dead_prefix_sweep_v1_done"
	done, err := isDeadPrefixSweepDone(store, flagName)
	if err != nil {
		slog.Warn("retention-and-hygiene: dead-prefix flag check failed", "error", err)
		// Continue anyway — don't fail the whole job for a flag check.
	} else if done {
		slog.Info("retention-and-hygiene: dead-prefix sweep already completed (flag set)")
	} else {
		prefixCount, sweepErr := deleteDeadPrefixes(ctx, store, dryRun)
		if sweepErr != nil {
			slog.Error("retention-and-hygiene: dead-prefix deletion failed", "error", sweepErr)
			return fmt.Errorf("dead-prefix sweep: %w", sweepErr)
		}
		slog.Info("retention-and-hygiene: dead prefixes deleted",
			"count", prefixCount, "dry_run", dryRun)

		// Mark the sweep as done only after a real (non-dry-run) execution that
		// succeeded. Setting the flag on a dry-run would suppress the actual
		// deletion on the next real run — defeating the purpose of the guard.
		if !dryRun {
			if err := setDeadPrefixSweepDone(store, flagName); err != nil {
				slog.Warn("retention-and-hygiene: failed to set completion flag", "error", err)
				// Don't fail the job — the flag is just a guard to avoid redundant runs.
			}
		}
	}

	// There is no run-state sweep: a run's state lives in core checkpoints,
	// which core deletes with the run (TASK-08i retired opstate: and
	// taskstate:).
	slog.Info("retention-and-hygiene job complete",
		"operations_deleted", operationsCut, "dry_run", dryRun)
	return nil
}

// operationsOlderThan returns the IDs of every operation created strictly
// before cutoff, in the order the listing gave them.
//
// This is the whole decision the retention sweep makes, and it is a pure
// function of two values: no store, no context, no dry-run mode. A test states
// it with a slice literal and reads the answer — including the boundary, where
// an operation whose CreatedAt equals cutoff is RETAINED, because Before is
// strict. That case is one line here and needs a fake with hand-built
// timestamps anywhere else.
//
// Everything the caller does with the result — count it for a dry run, or feed
// it to deleteOperations — is a choice made above this function, not a flag
// passed into it.
func operationsOlderThan(ops []database.Operation, cutoff time.Time) []string {
	var expired []string
	for _, op := range ops {
		if op.CreatedAt.Before(cutoff) {
			expired = append(expired, op.ID)
		}
	}
	return expired
}

// expiredOperationIDs reads the operation listing once and applies
// operationsOlderThan to it.
//
// The listing is taken in ONE call, which is what "a single pass" has always
// meant here. This used to walk the listing in 500-row pages, and because
// ListOperations reads and sorts the entire "operation:" prefix on every call,
// each page paid for a full scan: N/500 scans of N rows. At the 10,163
// operations production held when this was written that was 21 full scans, and
// it grows quadratically.
//
// Paging also had a correctness cost. The listing is newest-first, so an
// operation created by anything else mid-scan shifted every existing row to a
// HIGHER index; reading a fixed, increasing offset sequence over a
// right-shifting slice re-read rows and put the same ID in the result twice.
// Deleting an already-deleted key is a no-op, so nothing was lost, but the
// count counted it twice and the job then reported more deletions than it made.
// One call takes one snapshot, so neither the amplification nor the
// double-count is reachable.
//
// Collecting the whole set before deleting any of it also rules out the mirror
// hazard: PebbleStore.ListOperations slices an in-memory snapshot by offset, so
// deleting during iteration would advance the same offset past fewer rows and
// silently skip records.
func expiredOperationIDs(ctx context.Context, store operationLister, cutoff time.Time) ([]string, error) {
	slog.Info("expiredOperationIDs: scanning operations", "cutoff_time", cutoff)

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	// limit <= 0 means "no limit" — see PebbleStore.ListOperations.
	ops, _, err := store.ListOperations(0, 0)
	if err != nil {
		return nil, fmt.Errorf("list operations: %w", err)
	}

	expired := operationsOlderThan(ops, cutoff)
	slog.Info("expiredOperationIDs: scan complete", "eligible", len(expired))
	return expired, nil
}

// deleteOperations removes each listed operation and its log lines, returning
// the number actually deleted.
//
// DeleteOperationWithLogs drops the operation key and every operationlog:*
// entry in a single Pebble batch, so a partial delete cannot leave orphaned log
// lines behind. On error the count returned is the number that did succeed, so
// a caller reporting it never claims more deletions than it made.
func deleteOperations(ctx context.Context, store operationDeleter, ids []string) (int, error) {
	count := 0
	for _, id := range ids {
		if ctx.Err() != nil {
			return count, ctx.Err()
		}
		slog.Debug("deleting operation with logs", "op_id", id)
		if err := store.DeleteOperationWithLogs(id); err != nil {
			return count, fmt.Errorf("delete operation %s: %w", id, err)
		}
		count++
	}
	return count, nil
}

// deleteDeadPrefixes deletes residual book:series: and book:author: keys that were
// written by the old secondary-index layer (removed in Task 3.4).
//
// Zero live code reads these prefixes — a grep audit confirmed no reader outside this
// file references them (see PR description). Removing them reclaims disk space and
// eliminates confusion for future readers of the key schema.
//
// Returns the total number of keys deleted across both prefixes.
func deleteDeadPrefixes(ctx context.Context, store retentionKVStore, dryRun bool) (int, error) {
	deadPrefixes := []string{"book:series:", "book:author:"}
	slog.Info("deleteDeadPrefixes: starting sweep",
		"prefixes", deadPrefixes, "dry_run", dryRun)

	total := 0
	for _, prefix := range deadPrefixes {
		if ctx.Err() != nil {
			return total, ctx.Err()
		}

		pairs, err := store.ScanPrefix(prefix)
		if err != nil {
			return total, fmt.Errorf("scan prefix %q: %w", prefix, err)
		}

		slog.Info("deleteDeadPrefixes: scanned prefix",
			"prefix", prefix, "key_count", len(pairs), "dry_run", dryRun)

		if dryRun {
			total += len(pairs)
			continue
		}

		for _, pair := range pairs {
			if ctx.Err() != nil {
				return total, ctx.Err()
			}
			if err := store.DeleteRaw(pair.Key); err != nil {
				return total, fmt.Errorf("delete key %q: %w", pair.Key, err)
			}
			total++
		}
	}

	return total, nil
}

// isDeadPrefixSweepDone checks if the dead-prefix sweep completion flag is set.
// A missing setting (ErrSettingNotFound) is treated as "not done" (returns false, nil)
// because the flag is created only after the first successful real run.
func isDeadPrefixSweepDone(store retentionFlagStore, flagName string) (bool, error) {
	setting, err := store.GetSetting(flagName)
	if err != nil {
		if errors.Is(err, database.ErrSettingNotFound) {
			return false, nil // Flag absent → sweep has not run yet.
		}
		return false, err
	}
	if setting == nil {
		return false, nil
	}
	return setting.Value == "true", nil
}

// setDeadPrefixSweepDone sets the completion flag.
func setDeadPrefixSweepDone(store retentionFlagStore, flagName string) error {
	return store.SetSetting(flagName, "true", "boolean")
}

// Policy: the default (tasks.ResumeFromZero). The job saves no checkpoint its Run
// restores, so a run cut off by a restart starts again from the top; every sweep
// skips what an earlier attempt already removed.
func (j *retentionAndHygieneJob) Policy() maintenance.ExecutionPolicy {
	return maintenance.DefaultPolicy()
}
