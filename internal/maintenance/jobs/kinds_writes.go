// file: internal/maintenance/jobs/kinds_writes.go
// guid: 6d1a4e9c-2b7f-4c35-9e80-a3f5c7d1b284

package jobs

import (
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	"github.com/falkcorp/audiobook-organizer/internal/maintenance/resources"
)

// jobTrace is what one job's Run writes, as store write methods plus one flag, so
// that no resource of jobWrites is typed anywhere but the shared table:
//
//   - Methods are the store write methods the job reaches (its body and every
//     function it calls, closures and in-module helpers included), each a key of
//     the shared method-to-resource table (resources.Table). The job's set takes
//     the whole row of each, never a subset of it (THE RULE in that package): a
//     ModifyBook caller declares books, authors, metadata_cache and indexes
//     whatever fields its closure sets, and a file-row method (UpdateBookFile,
//     BatchCreateBookFiles, UpdateBookFileHashes, ...) is book_files plus that
//     same book row. A method whose name is a different key family on a different
//     interface (SetRaw, DeleteRaw) is listed by its qualified key
//     ("SetRaw/merge_journal"); writes_trace_test.go maps the receiver the code
//     calls it on to the key.
//   - Files is a job that changes files on disk (os and fileops calls): `files` is
//     not a store method, so it has no row.
//
// The names are checked against the code: TestJobWrites_TraceMatchesCode derives
// the store methods each job reaches from its SSA and compares them with Methods.
type jobTrace struct {
	Methods []string
	Files   bool
}

// jobTraces is every job's trace, keyed by job ID. A job missing here is a job
// without declared Effects, which registration refuses.
//
// The interface a job calls a method on does not matter (maintenance.JobStore,
// dedup.Store, versionprimary.EnsureStore, a private one-method interface): the
// row is the method's. Every store write method a job reaches has a row, so a
// method with none is a bug in the trace and an error from jobWritesFor.
var jobTraces = map[string]jobTrace{"backfill-book-files": {Methods: []string{"BatchCreateBookFiles"}},
	"backfill-file-hashes": {
		Methods: []string{
			"ModifyBookFile", "ModifyBookFileDeferAggregates", "RecomputeBookAggregates",
		},
		Files: true,
	},
	"backfill-merge-undo-pointers":  {Methods: []string{"RecordOperationChange"}},
	"backfill-metadata-source-hash": {Methods: []string{"ModifyBook"}},
	"backfill-sync-ids":             {Methods: []string{"ClearSyncRedirect", "MintOrGetSyncFileID", "MintOrGetSyncID"}},
	"bulk-deluge-import": {
		Methods: []string{"ModifyBookFile", "UpdateBookFile"},
		Files:   true,
	},
	"cleanup-empty-folders": {Files: true},
	"cleanup-organize-mess": {Files: true},
	"cleanup-series":        {Methods: []string{"DeleteSeriesIfUnreferenced", "ModifyBook"}},
	"dedup-books": {
		// A merged dup's listening state and sync identity follow to the
		// keeper (merge.FollowAbsorbedJournaled, merge.FollowFileMove) and
		// each step is journaled (RecordOperationChange): the
		// dedup_books_follow.go writes. DeleteRaw/user_state and
		// SetRaw/user_state are the follow's pending user-state repair;
		// ClearSyncRedirect takes back the follow's redirect of a dup that is
		// kept (ddKeepIdentity).
		Methods: []string{
			"AddBookUserTag", "ClearSyncRedirect", "ClearUserPositions", "CopyBookmarkIfAbsent", "DeleteRaw/user_state",
			"MintOrGetSyncID", "ModifyBook", "MoveBookFilesToBook", "ReassignExternalIDs",
			"RecordOperationChange", "RecordSyncMerge", "RepointSyncFileToBook", "SetRaw/user_state",
			"SetUserBookState", "SetUserPosition", "SetUserPositionAt",
		},
	},
	"enrich-book-files":        {Methods: []string{"UpdateBookFile"}},
	"fix-author-narrator-swap": {Methods: []string{"ModifyBook"}},
	"fix-file-modes":           {Files: true},
	"fix-read-by-narrator":     {Methods: []string{"ModifyBook"}},
	"fix-version-groups":       {Methods: []string{"CreateBookFile", "ModifyBook", "UpdateBookFile"}},
	"merge-chapter-groups": {
		// DeleteRaw/user_state and SetRaw/user_state are the pending user-state
		// repair (merge_user_state_pending:), SetRaw/merge_journal the combine
		// journal (merge:combine-journal:); which family each receiver writes is
		// traceAliases in writes_trace_test.go.
		Methods: []string{
			"ClearUserPositions", "CopyBookmarkIfAbsent", "DeleteRaw/user_state",
			"MintOrGetSyncID", "ModifyBook", "MoveBookFilesToBook", "ReassignExternalIDs", "RecordOperationChange",
			"RecordSyncMerge", "RepointSyncFileToBook", "SetBookAuthors", "SetRaw/merge_journal",
			"SetRaw/user_state", "SetUserBookState", "SetUserPosition", "SetUserPositionAt", "UpdateBookFile",
		},
	},
	"normalize-primary-flags":         {Methods: []string{"ModifyBook"}},
	"prune-book-snapshots":            {Methods: []string{"PruneBookSnapshots"}},
	"purge-unknown-author-duplicates": {Methods: []string{"ModifyBook"}},
	"recompute-book-aggregates":       {Methods: []string{"MarkBookAggregatesBackfillDone", "RecomputeBookAggregates"}},
	"refetch-missing-authors":         {Methods: []string{"CreateAuthor", "ModifyBookCredits"}},
	"relink-missing-to-itunes":        {Methods: []string{"ModifyBook", "UpdateBookFile"}},
	"relink-report":                   {},
	"repoint-version-primary":         {Methods: []string{"ModifyBook"}},
	// DeleteRaw/dead_book_index: the sweep deletes the dead book:series: and
	// book:author: prefixes, children of the book: key family (books).
	"retention-and-hygiene": {Methods: []string{
		"DeleteOperationWithLogs", "DeleteRaw/dead_book_index", "SetSetting",
	}},
	"revert-metadata-fetch": {Methods: []string{"ModifyBook"}},
	"scan-chapter-groups":   {},
	"scan-composer-tags": {
		// UpdateBookFile is what tagger.LibraryImporter.ImportPath reaches: its one
		// implementation (deluge.LibraryImporterAdapter) repoints the protected
		// file's book_file row to the library copy through Store.UpdateBookFile.
		Methods: []string{"AppendFileEvent", "UpdateBookFile", "UpdateBookFileHashes"},
		Files:   true,
	},
	"scan-duplicate-files":     {},
	"scan-duration-mismatch":   {},
	"scan-metadata-hash-dups":  {},
	"sweep-pebble-metrics-ttl": {Methods: []string{"SweepExpiredMetrics"}},
}

// jobWritesDerivations counts how many times the derivation has run, so a test can
// prove importing the package does none.
var jobWritesDerivations atomic.Int32

// deriveWrites is traces crossed with table: per job, the sorted union of the
// table row of every Methods entry, plus files for a job that changes files on
// disk. A Methods entry with no row in the table is a bug in the trace; it is an
// error, not a panic, so a missing row refuses the kinds at registration instead
// of crashing every boot of a binary that links this package.
func deriveWrites(traces map[string]jobTrace, table map[string][]bookres.Resource) (map[string][]bookres.Resource, error) {
	out := make(map[string][]bookres.Resource, len(traces))
	for id, tr := range traces {
		rows := make([][]bookres.Resource, 0, len(tr.Methods)+1)
		for _, m := range tr.Methods {
			row, ok := table[m]
			if !ok {
				return nil, fmt.Errorf("jobs: job %s lists store method %s, which has no row in the shared resource table (internal/maintenance/resources)", id, m)
			}
			rows = append(rows, row)
		}
		if tr.Files {
			rows = append(rows, []bookres.Resource{bookres.Files})
		}
		out[id] = resources.Union(rows...)
	}
	return out, nil
}

// deriveJobWrites is deriveWrites over the real traces and the shared table.
func deriveJobWrites() (map[string][]bookres.Resource, error) {
	jobWritesDerivations.Add(1)
	return deriveWrites(jobTraces, resources.Table())
}

// writesDeriver is a derivation of every job's declared write set.
type writesDeriver func() (map[string][]bookres.Resource, error)

// jobWritesFor is every job's declared write set, derived on first use and not at
// package init: nothing reads it until the kinds are built (Kinds, which F5-18
// registers), so a binary that merely links this package does no work and cannot
// fail here. It is never reassigned: a test that needs a failing derivation sets
// KindDeps.writes instead of swapping this (see export_writes_test.go).
var jobWritesFor writesDeriver = sync.OnceValues(deriveJobWrites)
