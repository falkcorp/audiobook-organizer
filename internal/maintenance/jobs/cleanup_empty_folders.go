// file: internal/maintenance/jobs/cleanup_empty_folders.go
// guid: a1000006-0000-0000-0000-000000000006

package jobs

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"log/slog"

	"github.com/falkcorp/audiobook-organizer/internal/appdirs"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/maintenance"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"
)

func init() { maintenance.Register(&cleanupEmptyFoldersJob{}) }

type cleanupEmptyFoldersJob struct{}

func (j *cleanupEmptyFoldersJob) ID() string       { return "cleanup-empty-folders" }
func (j *cleanupEmptyFoldersJob) Name() string     { return "Cleanup Empty Folders" }
func (j *cleanupEmptyFoldersJob) Category() string { return "cleanup" }
func (j *cleanupEmptyFoldersJob) DefaultParams() any {
	return struct {
		DryRun bool `json:"dry_run"`
	}{DryRun: true}
}
func (j *cleanupEmptyFoldersJob) Description() string {
	return "Remove empty directories from the library root (bottom-up walk, deepest first)"
}
func (j *cleanupEmptyFoldersJob) CanResume() bool { return true }

func (j *cleanupEmptyFoldersJob) Run(ctx context.Context, _ maintenance.JobStore, reporter maintenance.ProgressReporter, dryRun bool) error {
	root := libroot.Dir()
	if root == "" {
		slog.Warn("cleanup-empty-folders RootDir not configured")
		return nil
	}

	// Collect all directories with a top-down walk, then sort deepest first
	// so children are processed before their parents.
	// THIS IS THE HIGHEST-RISK WALKER OF THE SET, because it deletes by
	// EMPTINESS rather than by name. Every other cleanup job in this package
	// is protected from the application's own directories by the coincidence
	// that its filename predicate happens not to match an archive; this one
	// has no filename predicate at all. Any empty directory found inside the
	// backup directory or the OpenLibrary dump directory -- a staging dir
	// between two archive writes, a dump directory not yet populated -- is
	// removed today, and neither has a leading dot to hide behind.
	app := appdirs.Current()
	var dirs []string
	if err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || !d.IsDir() || path == root {
			return nil
		}
		if pathutil.ShouldSkipDir(root, path, app) {
			return filepath.SkipDir
		}
		dirs = append(dirs, path)
		return nil
	}); err != nil {
		return fmt.Errorf("cleanup-empty-folders: walk error: %w", err)
	}

	// Sort by descending path length so deepest directories come first.
	sort.Slice(dirs, func(i, k int) bool { return len(dirs[i]) > len(dirs[k]) })

	reporter.SetTotal(len(dirs))
	slog.Info("cleanup-empty-folders found directories to check (dry_run)", "dirs_count", len(dirs), "dryRun", dryRun)

	removed := 0
	for _, dir := range dirs {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		entries, err := os.ReadDir(dir)
		if err != nil {
			slog.Error("cleanup-empty-folders failed to read", "dir", dir, "err", err)
			reporter.Increment()
			continue
		}

		if len(entries) > 0 {
			reporter.Increment()
			continue
		}

		if dryRun {
			slog.Info("[dry] would remove empty dir", "dir", dir)
		} else {
			if err := os.Remove(dir); err != nil {
				slog.Error("cleanup-empty-folders failed to remove", "dir", dir, "err", err)
			} else {
				slog.Info("removed empty dir", "dir", dir)
				removed++
			}
		}
		reporter.Increment()
	}

	slog.Info("cleanup-empty-folders complete — checked dirs, removed (dry_run)", "dirs_count", len(dirs), "removed", removed, "dryRun", dryRun)
	return nil
}

// Policy: the default (tasks.ResumeFromZero). The job restores no checkpoint, so
// a run cut off by a restart starts again from the top, under the same run id and
// params (its mode included).
func (j *cleanupEmptyFoldersJob) Policy() maintenance.ExecutionPolicy {
	return maintenance.DefaultPolicy()
}
