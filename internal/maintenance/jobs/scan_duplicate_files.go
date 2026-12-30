// file: internal/maintenance/jobs/scan_duplicate_files.go
// guid: a1000016-0000-0000-0000-000000000016

package jobs

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	"log/slog"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/maintenance"
)

func init() { maintenance.Register(&scanDuplicateFilesJob{}) }

type scanDuplicateFilesJob struct{}

func (j *scanDuplicateFilesJob) ID() string       { return "scan-duplicate-files" }
func (j *scanDuplicateFilesJob) Name() string     { return "Scan Duplicate Files" }
func (j *scanDuplicateFilesJob) Category() string { return "dedup" }
func (j *scanDuplicateFilesJob) DefaultParams() any {
	return struct {
		DryRun bool `json:"dry_run"`
	}{DryRun: false}
}
func (j *scanDuplicateFilesJob) Description() string {
	return "Scan for book files sharing the same hash"
}
func (j *scanDuplicateFilesJob) CanResume() bool { return false }
func (j *scanDuplicateFilesJob) Run(ctx context.Context, store maintenance.JobStore, reporter maintenance.ProgressReporter, _ bool) error {
	files, err := store.GetAllBookFilesCore()
	if err != nil {
		return err
	}
	reporter.SetTotal(len(files))
	byHash := map[string][]database.BookFileCore{}
	for i := range files {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		reporter.Increment()
		// A retired row's file was replaced or removed.
		if files[i].FileHash == "" || files[i].Retired {
			continue
		}
		byHash[files[i].FileHash] = append(byHash[files[i].FileHash], files[i])
	}
	res := duplicateFilesResult{Groups: []duplicateFileGroup{}}
	for hash, rows := range byHash {
		if len(rows) < 2 {
			continue
		}
		if g, ok := newDuplicateFileGroup(hash, rows); ok {
			res.Groups = append(res.Groups, g)
			res.TotalWastedBytes += g.wasted
		}
	}
	res.TotalGroups = len(res.Groups)
	slices.SortFunc(res.Groups, func(a, b duplicateFileGroup) int {
		return cmp.Or(cmp.Compare(b.wasted, a.wasted), cmp.Compare(a.Hash, b.Hash))
	})
	res.Groups = firstN(res.Groups, dupScanMaxGroups)

	// Titles for the listed files only: at most dupScanMaxGroups*dupScanMaxListed
	// point reads, so no worker pool.
	books := map[string]*database.Book{}
	for gi := range res.Groups {
		g := &res.Groups[gi]
		g.Files = firstN(g.Files, dupScanMaxListed)
		for fi := range g.Files {
			f := &g.Files[fi]
			b, seen := books[f.BookID]
			if !seen {
				if b, err = store.GetBookByID(f.BookID); err != nil {
					return fmt.Errorf("read book %s: %w", f.BookID, err)
				}
				books[f.BookID] = b
			}
			if b != nil {
				f.BookTitle, f.BookPath = b.Title, b.FilePath
			}
		}
	}
	slog.Info("scan-duplicate-files complete duplicate groups", "dups", res.TotalGroups, "wasted_bytes", res.TotalWastedBytes)
	return maintenance.SetResult(ctx, res)
}

// Policy declares the bridge's existing behaviour verbatim: see DefaultPolicy.
func (j *scanDuplicateFilesJob) Policy() maintenance.ExecutionPolicy {
	return maintenance.DefaultPolicy()
}
