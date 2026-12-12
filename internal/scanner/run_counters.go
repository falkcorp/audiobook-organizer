// file: internal/scanner/run_counters.go
// guid: 9a4e1c7b-2d58-4f63-b8e0-5c1a7d3f9b26

package scanner

import (
	"context"
	"sync/atomic"
)

// scanRunCounters counts, for ONE ProcessBooksParallel or ScanDirectoryParallel
// call, the outcomes its end-of-run summary reports. They ride on the ctx
// rather than living in package globals read as "value now minus value at
// start": two scans running at once (a scan plus an import, two roots) would
// each report the other's refusals, and a summary a concurrent run can inflate
// is not a count of this run.
type scanRunCounters struct {
	// ownershipLookupErr: scanned books not imported because a store read
	// failed while checking who owns their files.
	ownershipLookupErr atomic.Int64
	// ceilingRefused: books createBookFilesForBookWithAudio gave no rows because they
	// claimed more than maxDirectoryBookFiles files.
	ceilingRefused atomic.Int64
	// stagedAppended / appendFailed: files appended to an already-imported
	// book (a staged download), and append attempts that failed.
	stagedAppended atomic.Int64
	appendFailed   atomic.Int64
	// oversizedGroups / oversizedFiles: same-title groups (and their files) in
	// oversized directories that were refused rather than imported.
	oversizedGroups atomic.Int64
	oversizedFiles  atomic.Int64
	// groupsDeferred / groupsDeferredFiles: groups a walk formed over files
	// that already belong to separate books, handed back to those books one
	// by one (deferGroupsToOwnership), the files they held, and the files
	// left unimported because no one book owns them and no book sits at them.
	groupsDeferred           atomic.Int64
	groupsDeferredFiles      atomic.Int64
	groupsDeferredUnimported atomic.Int64
	// stateHeldForTrash: trashed books whose LibraryState the scan left alone
	// although it derived a different one (scannerMayChangeLibraryState).
	stateHeldForTrash atomic.Int64
	// chapterFailures: chapter-extraction failures (probe and store errors),
	// summarized once at the end of the run instead of one warning per book.
	chapterFailures chapterProbeFailures
}

type scanRunCountersKey struct{}

// withScanRunCounters attaches a fresh set of counters to ctx for one run.
func withScanRunCounters(ctx context.Context) (context.Context, *scanRunCounters) {
	c := &scanRunCounters{}
	return context.WithValue(ctx, scanRunCountersKey{}, c), c
}

// scanRunCountersFrom returns the run's counters, or a throwaway set when the
// caller is not inside a run (a unit test calling a helper directly): the
// increments then go nowhere, which is what "no run to summarize" means.
func scanRunCountersFrom(ctx context.Context) *scanRunCounters {
	if ctx != nil {
		if c, ok := ctx.Value(scanRunCountersKey{}).(*scanRunCounters); ok && c != nil {
			return c
		}
	}
	return &scanRunCounters{}
}
