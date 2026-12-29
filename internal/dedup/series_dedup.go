// file: internal/dedup/series_dedup.go
// guid: d4e5f6a7-b8c9-0123-defa-234567890123

// Package dedup: series_dedup.go contains the extracted execution logic for the
// "dedup.series-scan", "dedup.series-dedup", and "dedup.series-merge" async
// operations.  The *Server wrappers in internal/server/duplicates_ops.go are
// now thin callers that write results into the server-owned dedupCache.
package dedup

import (
	"context"
	"fmt"
	"slices"
	"strings"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
	"github.com/falkcorp/audiobook-organizer/internal/util"
	ulid "github.com/oklog/ulid/v2"
)

// ── series scan ───────────────────────────────────────────────────────────────

// SeriesBookSummary is a lightweight book reference used inside SeriesDupGroup.
type SeriesBookSummary struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	CoverURL string `json:"cover_url,omitempty"`
}

// SeriesWithBooks enriches a database.Series with its first few books and the
// author name derived from the authorID.
type SeriesWithBooks struct {
	database.Series
	Books      []SeriesBookSummary `json:"books"`
	AuthorName string              `json:"author_name,omitempty"`
}

// SeriesDupGroup is a group of series that are likely duplicates of each other.
type SeriesDupGroup struct {
	Name          string            `json:"name"`
	Count         int               `json:"count"`
	Series        []SeriesWithBooks `json:"series"`
	SuggestedName string            `json:"suggested_name,omitempty"`
	MatchType     string            `json:"match_type"` // "exact" | "subseries"
}

// SeriesScanResult is the return value of ScanSeriesDuplicates.
type SeriesScanResult struct {
	Groups      []SeriesDupGroup
	TotalSeries int
}

// isGarbageSeries returns true for series names that consist only of digits or
// are blank — these are noise that should be excluded from duplicate grouping.
func isGarbageSeries(name string) bool {
	trimmed := strings.TrimSpace(name)
	if len(trimmed) == 0 {
		return true
	}
	for _, r := range trimmed {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// ExtractSeriesNameForDedup tries to extract a canonical series name from
// patterns like "Book Title: Series Name" or "Series Name, Book N".
// It returns the candidate name and true on success, or ("", false) when no
// pattern matches.
func ExtractSeriesNameForDedup(name string) (string, bool) {
	// Pattern: "Book Title: Series Name"
	if idx := strings.LastIndex(name, ": "); idx > 0 {
		after := strings.TrimSpace(name[idx+2:])
		before := strings.TrimSpace(name[:idx])
		if len(after) > 3 && len(after) < len(before) {
			return after, true
		}
		if len(before) > 3 && len(before) < len(after) {
			return before, true
		}
	}
	// Pattern: "Series Name, Book N" / "Series Name, Vol N" etc.
	commaPatterns := []string{", book ", ", vol ", ", volume ", ", #"}
	lower := strings.ToLower(name)
	for _, pat := range commaPatterns {
		if idx := strings.Index(lower, pat); idx > 0 {
			return strings.TrimSpace(name[:idx]), true
		}
	}
	return "", false
}

// enrichSeries loads books (up to 5) and author name for each series.
//
// Deliberately stays on GetBooksBySeriesIDCore — the LISTING getter — while the
// merge paths below were switched to GetBooksBySeriesIDAllVersions. Do not
// "finish the conversion" here.
//
// The reason the merge paths need AllVersions is that they REPOINT rows and
// then DeleteSeries, so a book they cannot see is a book left holding a deleted
// series. This function does neither: it fills SeriesBookSummary{ID, Title,
// CoverURL} for a truncated preview card that is JSON-serialized to the dedup
// scan response and never read by a write path. Nothing here can strand a row.
//
// Switching it would instead re-introduce a bug that was already fixed once: a
// non-primary version is an alternate rip of a book already in the preview, and
// showing both is exactly the defect
// TestGetBooksBySeriesIDCore_MemDBAndPebbleAgree was written to prevent after a
// series listing served during the ~132 s warmup window showed every alternate
// rip alongside the book it duplicates. With the list capped at 5, duplicates
// would also crowd out real books.
func enrichSeries(store Store, seriesList []database.Series, authorNameMap map[int]string) []SeriesWithBooks {
	result := make([]SeriesWithBooks, 0, len(seriesList))
	for _, s := range seriesList {
		authorName := ""
		if s.AuthorID != nil {
			authorName = authorNameMap[*s.AuthorID]
		}
		sw := SeriesWithBooks{Series: s, AuthorName: authorName}
		if books, err := store.GetBooksBySeriesIDCore(s.ID); err == nil {
			limit := min(len(books), 5)
			for _, b := range books[:limit] {
				cover := ""
				if b.CoverURL != nil {
					cover = *b.CoverURL
				}
				sw.Books = append(sw.Books, SeriesBookSummary{
					ID:       b.ID,
					Title:    b.Title,
					CoverURL: cover,
				})
			}
		}
		result = append(result, sw)
	}
	return result
}

// ScanSeriesDuplicates groups all non-garbage series by exact normalised name
// and by sub-series pattern, enriches each group with book/author info, and
// returns the consolidated result.
func ScanSeriesDuplicates(
	_ context.Context,
	store Store,
	progress ProgressReporter,
) (SeriesScanResult, error) {
	// Fixed-step scan: 6 stages (start, load, author-lookup, exact, subseries, done).
	const totalSteps = 6
	report := func(step int, msg string) {
		if progress != nil {
			pct := float64(step) * 100.0 / float64(totalSteps)
			_ = progress.UpdateProgress(step, totalSteps,
				fmt.Sprintf("%s (%d/%d, %.2f%%)", msg, step, totalSteps, pct))
		}
	}

	report(0, "Fetching series...")

	allSeries, err := store.GetAllSeries()
	if err != nil {
		return SeriesScanResult{}, err
	}
	report(1, fmt.Sprintf("Loaded %d series, grouping...", len(allSeries)))

	// Build exact-match groups (normalised name → series list).
	exactGroups := make(map[string][]database.Series)
	for _, s := range allSeries {
		if isGarbageSeries(s.Name) {
			continue
		}
		key := util.NormalizeString(s.Name)
		exactGroups[key] = append(exactGroups[key], s)
	}

	report(2, "Building author lookup...")

	allAuthors, _ := store.GetAllAuthors()
	authorNameMap := make(map[int]string, len(allAuthors))
	for _, a := range allAuthors {
		authorNameMap[a.ID] = a.Name
	}

	var result []SeriesDupGroup
	seen := make(map[int]bool)

	report(3, "Finding exact duplicates...")

	groupKeys := make([]string, 0, len(exactGroups))
	for k := range exactGroups {
		groupKeys = append(groupKeys, k)
	}

	processed := 0
	totalGroups := len(groupKeys)
	for _, k := range groupKeys {
		group := exactGroups[k]
		if len(group) < 2 {
			continue
		}
		for _, s := range group {
			seen[s.ID] = true
		}
		suggested, _ := ExtractSeriesNameForDedup(group[0].Name)
		result = append(result, SeriesDupGroup{
			Name:          group[0].Name,
			Count:         len(group),
			Series:        enrichSeries(store, group, authorNameMap),
			SuggestedName: suggested,
			MatchType:     "exact",
		})
		processed++
		if processed%10 == 0 && totalGroups > 0 {
			if progress != nil {
				pct := float64(processed) * 100.0 / float64(totalGroups)
				_ = progress.UpdateProgress(processed, totalGroups,
					fmt.Sprintf("Processing groups... (%d/%d, %.2f%%)", processed, totalGroups, pct))
			}
		}
	}

	report(4, "Finding sub-series patterns...")

	seriesByNormalizedName := make(map[string][]database.Series)
	for _, s := range allSeries {
		seriesByNormalizedName[util.NormalizeString(s.Name)] =
			append(seriesByNormalizedName[util.NormalizeString(s.Name)], s)
	}

	for _, s := range allSeries {
		if seen[s.ID] || isGarbageSeries(s.Name) {
			continue
		}
		suggested, ok := ExtractSeriesNameForDedup(s.Name)
		if !ok {
			continue
		}
		suggestedKey := util.NormalizeString(suggested)
		if matches, exists := seriesByNormalizedName[suggestedKey]; exists {
			group := []database.Series{s}
			seen[s.ID] = true
			for _, m := range matches {
				if !seen[m.ID] {
					group = append(group, m)
					seen[m.ID] = true
				}
			}
			if len(group) >= 2 {
				result = append(result, SeriesDupGroup{
					Name:          s.Name,
					Count:         len(group),
					Series:        enrichSeries(store, group, authorNameMap),
					SuggestedName: suggested,
					MatchType:     "subseries",
				})
			}
		}
	}

	report(6, fmt.Sprintf("Found %d duplicate groups", len(result)))

	return SeriesScanResult{
		Groups:      result,
		TotalSeries: len(allSeries),
	}, nil
}

// ── series dedup (bulk merge by normalised name) ──────────────────────────────

// SeriesDedupResult summarises the outcome of DedupSeries.
type SeriesDedupResult struct {
	// TotalMerged is the number of duplicate series rows merged away. On a
	// dry run it is the number that WOULD be merged.
	TotalMerged int

	// TotalBooksReassigned is the number of books moved onto a canonical
	// series. On a dry run it is the number that WOULD be moved. It exists so
	// a preview can be compared against the apply that follows it on a second
	// axis: a preview that predicts the right series count while predicting
	// the wrong book count is still a preview that lied.
	TotalBooksReassigned int

	// DryRun echoes the mode the run executed in, so a caller that reads only
	// the result (an activity row, a log line) can tell a preview from an
	// apply without also carrying the request params around.
	DryRun bool

	// LeftIDs lists, in the order they were visited, the duplicate series an
	// APPLY kept: the delete was refused (a book still references the series
	// and could not be repointed) or failed. Empty on a clean run and always
	// empty on a dry run, which deletes nothing. A caller that reports "done"
	// while this is non-empty is claiming a merge that did not finish.
	LeftIDs []int

	// BooksGone counts books a duplicate series listed that no longer exist
	// when re-read (on an apply, under the book's lock): skipped, not failed,
	// and no longer a reference that keeps the series.
	BooksGone int

	Errors []string
}

// ScanStandDownController is the narrow slice of the operations registry that
// an unattended apply path in this package needs in order to keep a library.scan
// off the rows it is rewriting. *server.Server satisfies it structurally
// (internal/server/server_maintenance_deps.go), which is why this is declared
// here rather than imported: internal/dedup must not depend on the server or on
// a plugin package.
//
// The contract is the one AcquireScanStandDown documents: acquire before the
// first write, renew on the progress heartbeat, and treat a lost lease as a HARD
// ABORT of the remaining writes — a lapsed lease resumes the scanner, so writing
// past it means two writers on the same rows with no gate.
type ScanStandDownController interface {
	// AcquireScanStandDown parks any running library.scan and blocks a queued
	// one from dispatching until the returned release closure is called.
	AcquireScanStandDown(ctx context.Context, holderOpID, reason string) (release func(), err error)
	// RenewScanStandDown extends the holder's lease. False means the holder is
	// no longer registered and the scanner has been (or is about to be) resumed.
	RenewScanStandDown(holderOpID string) bool
}

// DedupSeries groups all series by normalised name and merges every duplicate
// group, keeping the series with the lowest ID (preferring one with an author).
// It does NOT invalidate the server cache — the caller must do that.
//
// dryRun reports what WOULD be merged without writing anything. The
// "dedup.series-dedup" op DEFAULTS IT TO TRUE (TODO.md L3966: the op had no
// dry run at all, and it deletes series rows — a destructive step that
// deserves to be read before it runs). Pass false to apply.
//
// The dry run and the apply share this one loop on purpose: every read, every
// grouping decision and every canonical-pick runs identically in both modes,
// and only the two mutating calls (UpdateBook, DeleteSeries) are guarded. A
// second, preview-only loop could drift from the apply it claims to predict,
// and a preview that is trusted and wrong is worse than no preview.
//
// One divergence is unavoidable and deliberate: the apply counts a merge only
// after DeleteSeries SUCCEEDS, whereas the dry run counts what it would
// attempt. A preview can predict the plan, not the store's failures.
//
// opID and scan are the APPLY path's two obligations, and both are ignored on a
// dry run because a dry run writes nothing:
//
//   - opID keys the OperationChange rows every successful UpdateBook and
//     DeleteSeries writes, which is what makes an apply reversible through
//     internal/undo. It is also the stand-down gate's holder key, so one id ties
//     the journal rows to the gate that was held while they were made.
//   - scan stands the library scanner down for the duration of the apply. A
//     concurrent library.scan rewrites the same book rows this loop repoints.
//
// Both are REQUIRED on an apply and the function refuses without them. MergeSeries
// below has taken an opID for the same journalling reason since PR #2821; this
// function did not, which is the gap TODO.md L4967 records.
func DedupSeries(
	ctx context.Context,
	store Store,
	opID string,
	scan ScanStandDownController,
	progress ProgressReporter,
	dryRun bool,
) (SeriesDedupResult, error) {
	if progress != nil {
		_ = progress.Log("info",
			fmt.Sprintf("Starting series deduplication... (dry_run=%v)", dryRun), nil)
		_ = progress.UpdateProgress(0, 1, "Starting series deduplication... (0/1, 0.00%)")
	}

	// standDownHolder is the stand-down gate's holder key while an apply holds
	// the gate, and "" whenever no gate is held (every dry run).
	standDownHolder := ""
	if !dryRun {
		// APPLY ONLY, and BEFORE the first read that a write depends on — the
		// unfiltered reference counts below are then read under the gate, so a
		// scan cannot move a book between that count and the delete decision it
		// feeds.
		//
		// A library.scan running or queued concurrently rewrites the same book
		// rows this loop repoints, so a scan can clobber the reassignments.
		// AcquireScanStandDown parks a running library.scan and blocks a queued
		// one from dispatching for as long as the lease is held; it is the same
		// gate the retrofitted apply ops in internal/plugins/maintenance take.
		//
		// Fails CLOSED, which is a deliberate divergence from that plugin's
		// acquireScanStandDownForApply helper: that one returns "not held, no
		// error" and runs with NO interlock when it has no controller or no op
		// id. Here both are refusals. An apply with no opID cannot write an
		// undo-ledger row anything can find again (OperationChange.OperationID
		// would be empty), and an apply with no controller cannot know whether a
		// scan is in flight — writing in either state is exactly what this guard
		// exists to prevent.
		//
		// A dry run deliberately does NOT acquire. It writes nothing, and
		// acquiring would cancel and re-queue the production scanner merely to
		// produce a preview — and dry_run DEFAULTS TO TRUE for this op, so an
		// unconditional acquire would park the scanner on the common path.
		if opID == "" {
			return SeriesDedupResult{}, fmt.Errorf(
				"series dedup refusing to apply without an operation id: its undo-ledger rows would be unattributable")
		}
		if scan == nil {
			return SeriesDedupResult{}, fmt.Errorf(
				"series dedup refusing to apply without a scan controller: a concurrent library.scan would clobber the reassignments")
		}
		release, aerr := scan.AcquireScanStandDown(ctx, opID, "series-dedup apply")
		if aerr != nil {
			return SeriesDedupResult{}, fmt.Errorf(
				"series dedup refusing to apply while a library.scan is running or queued: %w", aerr)
		}
		if release != nil {
			defer release()
		}
		standDownHolder = opID
	}

	allSeries, err := store.GetAllSeries()
	if err != nil {
		return SeriesDedupResult{}, fmt.Errorf("failed to get series: %w", err)
	}

	// UNFILTERED reference counts, read once up front and used below to refuse
	// any delete that would strand a book.
	//
	// The merge loop now reassigns books it gets from
	// GetBooksBySeriesIDAllVersions, which sees non-primary versions — but it
	// still SKIPS TRASHED rows, and deleting the series afterwards therefore
	// still orphans any trashed row holding it. Half the hazard is closed, not
	// all of it, so this guard stays. That is not hypothetical:
	// series_bookref.go records 6,893 phantom series IDs held by 13,322 live
	// books, measured on production, from precisely this shape in
	// executeSeriesPrune.
	//
	// Fails CLOSED. A store that cannot answer the unfiltered question aborts
	// the whole op rather than falling back to the filtered count -- that
	// fallback IS the bug, and it is silent.
	refCounts, err := database.SeriesRefCounts(store)
	if err != nil {
		return SeriesDedupResult{}, fmt.Errorf("series dedup refusing to run without unfiltered reference counts: %w", err)
	}

	if progress != nil {
		denom := len(allSeries)
		if denom == 0 {
			denom = 1
		}
		_ = progress.UpdateProgress(0, denom,
			fmt.Sprintf("Scanning %d series for duplicates... (0/%d, 0.00%%)", len(allSeries), len(allSeries)))
	}

	// Group by normalised name.
	groups := make(map[string][]database.Series)
	for _, s := range allSeries {
		key := util.NormalizeString(s.Name)
		groups[key] = append(groups[key], s)
	}

	var dupGroups [][]database.Series
	for _, group := range groups {
		if len(group) >= 2 {
			dupGroups = append(dupGroups, group)
		}
	}

	if progress != nil {
		msg := fmt.Sprintf("Found %d duplicate groups to merge", len(dupGroups))
		_ = progress.Log("info", msg, nil)
		denom := len(dupGroups)
		if denom == 0 {
			denom = 1
		}
		_ = progress.UpdateProgress(0, denom,
			fmt.Sprintf("%s (0/%d, 0.00%%)", msg, len(dupGroups)))
	}

	// Complete (AllVersions) membership of every series in a duplicate group,
	// read ONCE instead of once per merged-away series inside the loop below
	// (SERIES-MERGE-PERSERIES-SCAN-COST): with a tainted memdb each per-series
	// read was a full "book:" Pebble scan.
	//
	// Staleness: groups are disjoint by normalised name, each merged-away
	// series is read once, and books only move onto its own group's keeper,
	// which is never read from this map -- so no read here can be stale today.
	// Successful writes are still recorded with Move so the map keeps matching
	// the store. A dry run writes nothing and so moves nothing.
	//
	// Fails CLOSED like refCounts, before anything is written.
	var dupIDs []int
	for _, group := range dupGroups {
		for _, s := range group {
			dupIDs = append(dupIDs, s.ID)
		}
	}
	members, err := database.SeriesMembershipAllVersions(store, dupIDs)
	if err != nil {
		return SeriesDedupResult{}, fmt.Errorf("series dedup refusing to run without series membership: %w", err)
	}

	result := SeriesDedupResult{DryRun: dryRun}
	for gi, group := range dupGroups {
		if progress != nil && progress.IsCanceled() {
			_ = progress.Log("warn", "Operation cancelled by user", nil)
			return result, fmt.Errorf("cancelled")
		}

		// Pick the "best" canonical: prefer one with an authorID, then lowest ID.
		keepIdx := 0
		for i, s := range group {
			if s.AuthorID != nil && group[keepIdx].AuthorID == nil {
				keepIdx = i
			} else if (s.AuthorID != nil) == (group[keepIdx].AuthorID != nil) && s.ID < group[keepIdx].ID {
				keepIdx = i
			}
		}
		keepID := group[keepIdx].ID

		for i, s := range group {
			if i == keepIdx {
				continue
			}
			// Hydrate the full row via GetBookByID and mutate/write THAT. The
			// tempting shortcut — bookCore.ToBook() then UpdateBook — would drop
			// the denormalized Author/Series (db:"-"): they are NOT covered by
			// UpdateBook's STOR-1 preserve-on-empty guard (which only restores
			// Description/VersionNotes/BookSig*). Hydrating keeps the write
			// correct and self-contained.
			// See docs/specs/2026-07-05-store-getter-fidelity-unification.md.
			//
			// AllVersions, not the Core listing getter: this loop repoints every
			// row it is handed and then deletes s.ID. A non-primary version the
			// listing getter hides is one this loop never repoints, and it is
			// left holding a series that no longer exists.
			// From the hoisted map (see members above).
			books := members[s.ID]
			// moved counts reassignments that actually SUCCEEDED. It is not
			// len(books): that is what we ATTEMPTED, and the three continue
			// paths below leave a row still pointing at s.ID while it would
			// still count toward len(books). Using the attempted count would
			// make the guard below pass on exactly the failure it exists to
			// catch -- refCounts[s.ID]-len(books) == 0 while a book the store
			// refused to update is still holding the series we are about to
			// delete.
			moved := 0
			// gone counts books that no longer exist when re-read: they hold
			// no reference to s.ID, so they leave the stranded count too.
			gone := 0
			for _, bookCore := range books {
				func() {
					// Apply only: hold this book (booklock, through ctx's
					// locker) from the re-read below through the repoint and
					// its ledger row, so no other job or scan rewrites the
					// row between them. The repoint writes this book's
					// series_id alone, so its version group is not held. A
					// dry run writes nothing and holds nothing.
					if !dryRun {
						_, release, lerr := holdBooks(ctx, nil, bookCore.ID)
						if lerr != nil {
							result.Errors = append(result.Errors,
								fmt.Sprintf("book %s: not moved off series %d, could not lock it: %v", bookCore.ID, s.ID, lerr))
							return
						}
						defer release()
					}
					full, herr := store.GetBookByID(bookCore.ID)
					if herr != nil {
						result.Errors = append(result.Errors,
							fmt.Sprintf("failed to hydrate book %s: %v", bookCore.ID, herr))
						return
					}
					if full == nil {
						// The row is gone: deleted since the series scan listed
						// it. GetBookByID does not filter trashed rows, so nil
						// is an absent row, and an absent row references no
						// series. On an apply this read is under the book's
						// lock, so nothing brings it back before the delete
						// decision below. It is a counted skip (BooksGone),
						// not an error, and it leaves no reference to s.ID.
						result.BooksGone++
						gone++
						return
					}
					// A user lock on series_name protects the NAME the user chose.
					// The group was formed by NORMALISED name, so the canonical may
					// be spelled differently from the series this book points at;
					// a locked book is not moved onto a differently-spelled series,
					// and the refuse-to-delete guard below then keeps its series.
					// When the two are spelled identically the repoint preserves the
					// user's value and the lock is not consulted.
					if group[keepIdx].Name != s.Name {
						locks, lerr := database.LoadFieldLocks(store, full.ID)
						if lerr != nil {
							result.Errors = append(result.Errors,
								fmt.Sprintf("book %s: not moved off series %d, %v", full.ID, s.ID, lerr))
							return
						}
						if locks.Locked(database.FieldKeySeriesName) {
							result.Errors = append(result.Errors,
								fmt.Sprintf("book %s: series name is user-locked as %q; not moved to %q (series %d kept)",
									full.ID, s.Name, group[keepIdx].Name, s.ID))
							return
						}
					}
					// The before-image, captured from the row that is about to be
					// OVERWRITTEN and before the assignment below. Read after it,
					// this is keepID and the ledger row is worthless in the exact
					// way that is hardest to notice: undo would "restore" the
					// merged-into id and report success while nothing moved back.
					//
					// full.SeriesID rather than bookCore.SeriesID (which is what
					// MergeSeries reads) for the dry run; the real write re-reads
					// it from the row ModifyBook hands back, which is the row the
					// write actually replaces. The index copy is a second source
					// that can only disagree.
					oldSeriesID := ""
					if full.SeriesID != nil {
						oldSeriesID = fmt.Sprintf("%d", *full.SeriesID)
					}
					if dryRun {
						result.TotalBooksReassigned++
						moved++
						return
					}
					// ModifyBook writes SeriesID alone, on the row as it is under
					// the write lock, so a column another writer committed between
					// the hydrate above and this write is not reverted. A row that
					// already points at keepID is left alone and gets no ledger
					// row: nothing was overwritten, so there is nothing to undo.
					changed := false
					written, err := store.ModifyBook(full.ID, func(b *database.Book) error {
						if b.SeriesID != nil && *b.SeriesID == keepID {
							return database.ErrSkipBookWrite
						}
						oldSeriesID = ""
						if b.SeriesID != nil {
							oldSeriesID = fmt.Sprintf("%d", *b.SeriesID)
						}
						was := *b
						b.SeriesID = &keepID
						database.MarkTagChanges(&was, b, false) // the files name the series
						changed = true
						return nil
					})
					if err != nil {
						result.Errors = append(result.Errors,
							fmt.Sprintf("failed to reassign book %s: %v", bookCore.ID, err))
						return
					}
					if written == nil {
						// Gone under the lock between the re-read and the write
						// (a writer that does not take the book lock, such as
						// a hard delete): the same counted skip as above.
						result.BooksGone++
						gone++
						return
					}
					members.Move(full.ID, s.ID, &keepID)
					if !changed {
						moved++
						return
					}
					// Undo ledger. internal/undo reverses a "metadata_update" row by
					// writing OldValue back into FieldName, so this row is what makes
					// a dry_run=false run undoable at all — without it git revert
					// restores the code and nothing restores the data.
					//
					// Written AFTER the write succeeded, never before: a row for a
					// write that did not land makes undo restore a value that was
					// never overwritten.
					//
					// The failure is REPORTED, not swallowed with the `_ =` that
					// MergeSeries uses. A book that was reassigned but not journalled
					// is an un-undoable write, which is precisely the state this
					// guard exists to remove; it must not be silent.
					if cerr := database.RecordOperationChange(store, &database.OperationChange{
						ID:          ulid.Make().String(),
						OperationID: opID,
						BookID:      full.ID,
						ChangeType:  "metadata_update",
						FieldName:   "series_id",
						OldValue:    oldSeriesID,
						NewValue:    fmt.Sprintf("%d", keepID),
					}); cerr != nil {
						result.Errors = append(result.Errors,
							fmt.Sprintf("book %s was reassigned from series %s to %d but its undo-ledger row could not be written (%v); this reassignment is not undoable",
								full.ID, oldSeriesID, keepID, cerr))
					}
					result.TotalBooksReassigned++
					moved++
				}()
			}
			// Refuse to delete a series that something we could not reassign
			// still points at. The unfiltered count minus what we actually
			// MOVED is the number of rows left holding s.ID.
			//
			// Since the loop above switched to GetBooksBySeriesIDAllVersions,
			// non-primary versions are no longer among them -- that getter
			// returns them, so they get reassigned and counted in `moved`.
			// What remains is TRASHED rows (excluded from AllVersions too,
			// deliberately: a trashed row cannot be repointed) and any row
			// above whose reassignment failed.
			//
			// The subtrahend is `moved`, never len(books) -- see the comment on
			// moved. In a dry run every skipped-for-preview row counts as
			// moved, which is what keeps the preview's decision identical to
			// the apply's.
			//
			// Checked BEFORE the dryRun branch on purpose: the preview must
			// make the same decision the apply makes, or it reports a merge
			// that will not happen. TASK-043 built this one-decision-path
			// property and TASK-029 is queued to edit the same loop.
			if stranded := refCounts[s.ID] - moved - gone; stranded > 0 {
				result.Errors = append(result.Errors,
					fmt.Sprintf("refusing to delete series %d (%q): %d book(s) still reference it "+
						"(trashed rows, which cannot be repointed, or rows whose reassignment failed); "+
						"the reassignable books were moved, the series row is kept",
						s.ID, s.Name, stranded))
				if !dryRun {
					result.LeftIDs = append(result.LeftIDs, s.ID)
				}
				continue
			}
			if dryRun {
				result.TotalMerged++
				continue
			}
			if err := store.DeleteSeries(s.ID); err != nil {
				result.Errors = append(result.Errors,
					fmt.Sprintf("failed to delete series %d: %v", s.ID, err))
				result.LeftIDs = append(result.LeftIDs, s.ID)
			} else {
				result.TotalMerged++
				// The audit half of the ledger. internal/undo does not know how
				// to recreate a series row from a "series_delete" change, so
				// this is a record rather than a reversal — but it is the ONLY
				// record that the row existed, what it was called and where its
				// books went, and MergeSeries writes exactly the same shape.
				// s.Name is already in hand from the group iteration, so no
				// extra GetSeriesByID read is needed to fill it.
				if cerr := database.RecordOperationChange(store, &database.OperationChange{
					ID:          ulid.Make().String(),
					OperationID: opID,
					BookID:      "",
					ChangeType:  "series_delete",
					FieldName:   "series",
					OldValue:    fmt.Sprintf("%d:%s", s.ID, s.Name),
					NewValue:    fmt.Sprintf("merged_into:%d", keepID),
				}); cerr != nil {
					result.Errors = append(result.Errors,
						fmt.Sprintf("series %d (%q) was deleted but its undo-ledger row could not be written (%v); nothing now records that it existed",
							s.ID, s.Name, cerr))
				}
			}
		}

		if progress != nil {
			pct := float64(gi+1) * 100.0 / float64(len(dupGroups))
			_ = progress.UpdateProgress(gi+1, len(dupGroups),
				fmt.Sprintf("Merged %d/%d groups (%d series merged, %.2f%%)",
					gi+1, len(dupGroups), result.TotalMerged, pct))
		}

		// Heartbeat the stand-down lease on the same per-group boundary the
		// progress stream uses, and treat a lost lease as a HARD ABORT.
		//
		// The gate's lease is five minutes and a whole-library dedup can run
		// far longer than that. Acquiring without renewing lets the lease lapse
		// silently: the scanner is resumed, this loop keeps writing, and the
		// interlock is gone exactly when the run is longest — the failure the
		// registry's contract warns about. Renewing without aborting is the same
		// bug one step later. Same shape as the cancellation exit above:
		// whatever was applied stays applied and is reported, and nothing
		// further is written.
		if standDownHolder != "" && !scan.RenewScanStandDown(standDownHolder) {
			msg := fmt.Sprintf(
				"scan stand-down lease lost after %d/%d groups; aborting the remaining merges before the library scanner resumes",
				gi+1, len(dupGroups))
			result.Errors = append(result.Errors, msg)
			if progress != nil {
				_ = progress.Log("error", msg, nil)
			}
			return result, fmt.Errorf("series dedup aborted: %s", msg)
		}
	}

	if progress != nil {
		verb := "merged"
		if dryRun {
			verb = "WOULD merge"
		}
		msg := fmt.Sprintf(
			"Series deduplication complete (dry_run=%v): %s %d duplicates, %d books reassigned, %d errors",
			dryRun, verb, result.TotalMerged, result.TotalBooksReassigned, len(result.Errors))
		_ = progress.Log("info", msg, nil)
		if len(result.Errors) > 0 {
			errDetail := strings.Join(result.Errors[:minInt(len(result.Errors), 10)], "; ")
			// "error" on an APPLY: the db reporter copies an entry into
			// op_errors_v2 only at error level or above, so a warn digest left a
			// failed apply with an EMPTY error table (MergeSeries below learned
			// this first). A preview stays at warn: its errors are predictions,
			// and a dry run should not fill the table a real failure reads.
			level := "error"
			if dryRun {
				level = "warn"
			}
			_ = progress.Log(level, fmt.Sprintf("Merge errors: %s", errDetail), nil)
		}
		denom := len(dupGroups)
		if denom == 0 {
			denom = 1
		}
		_ = progress.UpdateProgress(denom, denom,
			fmt.Sprintf("%s (%d/%d, 100.00%%)", msg, len(dupGroups), len(dupGroups)))
	}

	return result, nil
}

// ── series merge (explicit keep + merge IDs) ─────────────────────────────────

// SeriesMergeResult summarises the outcome of MergeSeries.
type SeriesMergeResult struct {
	MergedCount int
	// LeftIDs lists, in request order, the merge ids whose series row is still
	// there: the delete was refused or failed. A merge that ends with
	// MergedCount short of the request has them; one that merged every series
	// but failed afterwards (linking authors) has none.
	LeftIDs []int
	Errors  []string
}

// MergeSeriesOptions are the two protections a merge can opt into. The zero value
// is a plain merge: no stand-down, locks ignored.
type MergeSeriesOptions struct {
	// HonorLocks leaves a book whose series_name is user-locked on the series it
	// is on when the merge would move it to a differently-named series (the
	// DedupSeries rule). The merged-from series is then not deleted, because
	// that book still references it: it lands in LeftIDs, and Errors names the
	// book and the lock. Merging into a series with the same name moves nothing
	// the lock protects, so it is not consulted.
	HonorLocks bool
	// Scan, when set, stands the library scanner down for the merge and renews the
	// lease per merged series, aborting if it is lost (the DedupSeries contract:
	// a concurrent library.scan rewrites the same book rows this loop repoints).
	// It also makes an empty opID a refusal, since the gate is keyed by it.
	Scan ScanStandDownController
	// PriorAuthorIDs are the authors an interrupted earlier attempt of the same
	// merge collected. They join the ones read now: a series that attempt
	// already deleted can no longer say which author it carried, so without
	// them a resumed merge would never link those authors.
	PriorAuthorIDs []int
	// AuthorsCollected, when set, is handed the authors to link (sorted) before
	// the merge's first write, so the caller can make them durable: the merge
	// deletes the series rows they are read from. An error refuses the merge
	// before anything is written.
	AuthorsCollected func(authorIDs []int) error
}

// MergeSeries reassigns all books from each series in mergeIDs to keepID,
// optionally renames the kept series to customName, and relinks authors.
// It does NOT invalidate the server cache — the caller must do that.
//
// FIELD LOCKS -- NOT consulted with the zero MergeSeriesOptions, a merge being
// the USER's own action: explicit keep/merge IDs, and a user lock exists to stop fetches, scans
// and unattended maintenance from overwriting what the user chose, not to stop
// the user from choosing again. The unattended twin, DedupSeries, does honour the
// lock, and so does MergeSeries with opts.HonorLocks: the Authors & series
// lane merges many groups from one click (Merge All), where a book the owner
// pinned to a series must not be moved by a click that never looked at it.
//
// Each merged-from series row is deleted only when the UNFILTERED reference
// count agrees that nothing still points at it; a refusal is recorded in
// SeriesMergeResult.Errors and leaves MergedCount unincremented. It therefore
// returns a partial result with a non-empty Errors slice where it used to
// return a clean one and a stranded book.
//
// opID is written into OperationChange records for audit.
func MergeSeries(
	ctx context.Context,
	store Store,
	opID string,
	keepID int,
	mergeIDs []int,
	customName string,
	progress ProgressReporter,
	opts MergeSeriesOptions,
) (SeriesMergeResult, error) {
	customName = strings.TrimSpace(customName)

	keepSeries, err := store.GetSeriesByID(keepID)
	if err != nil || keepSeries == nil {
		return SeriesMergeResult{}, fmt.Errorf("keep series %d not found", keepID)
	}

	keepName := keepSeries.Name
	if customName != "" {
		keepName = customName
	}

	// The gate, before the first write (the rename below is one). Fails CLOSED
	// like DedupSeries: without an op id its undo-ledger rows would be
	// unattributable and the gate has no holder key.
	if opts.Scan != nil {
		if opID == "" {
			return SeriesMergeResult{}, fmt.Errorf(
				"series merge refusing to apply without an operation id: its undo-ledger rows would be unattributable")
		}
		release, aerr := opts.Scan.AcquireScanStandDown(ctx, opID, "series-merge apply")
		if aerr != nil {
			return SeriesMergeResult{}, fmt.Errorf(
				"series merge refusing to apply while a library.scan is running or queued: %w", aerr)
		}
		if release != nil {
			defer release()
		}
	}

	// De-duplicate mergeIDs before anything reads them.
	//
	// The IDs arrive straight off a JSON params blob and nothing upstream
	// de-dupes them. A repeated ID was previously harmless-if-odd: the second
	// visit enumerated nothing and deleted an already-deleted row. With the
	// reference guard below it becomes a FALSE ALARM instead -- the second visit
	// sees moved == 0 against a refCounts entry that still holds the pre-delete
	// count, and reports "N books still reference it" for a series it had just
	// correctly deleted. That would fail an entirely successful merge.
	//
	// Order is preserved so progress reporting stays in the caller's order.
	seenMergeID := make(map[int]bool, len(mergeIDs))
	uniqueMergeIDs := make([]int, 0, len(mergeIDs))
	for _, id := range mergeIDs {
		if id == keepID || seenMergeID[id] {
			continue
		}
		seenMergeID[id] = true
		uniqueMergeIDs = append(uniqueMergeIDs, id)
	}
	mergeIDs = uniqueMergeIDs

	// Collect all unique author IDs from the full set of series (keep + merge).
	allAuthorIDs := make(map[int]bool)
	allSeriesIDs := append([]int{keepID}, mergeIDs...)
	for _, sid := range allSeriesIDs {
		s, err := store.GetSeriesByID(sid)
		if err == nil && s != nil && s.AuthorID != nil {
			allAuthorIDs[*s.AuthorID] = true
		}
	}
	for _, aid := range opts.PriorAuthorIDs {
		allAuthorIDs[aid] = true
	}
	if opts.AuthorsCollected != nil {
		ids := make([]int, 0, len(allAuthorIDs))
		for aid := range allAuthorIDs {
			ids = append(ids, aid)
		}
		slices.Sort(ids)
		if err := opts.AuthorsCollected(ids); err != nil {
			return SeriesMergeResult{}, fmt.Errorf("series merge refusing to run: could not record the authors to link "+
				"before deleting the series that carry them: %w", err)
		}
	}

	// Rename the kept series if requested. A kept series that already carries
	// the name (a re-run of a merge whose rename committed) is left alone: a
	// rename to the same name would journal an undo row that undoes nothing.
	if customName != "" && keepSeries.Name != customName {
		oldName := keepSeries.Name
		if err := store.UpdateSeriesName(keepID, customName); err != nil {
			return SeriesMergeResult{}, fmt.Errorf("failed to rename series to %q: %w", customName, err)
		}
		// Series-scoped: SeriesID names the renamed series, which is what lets
		// the revert endpoint rename it back. The book-scoped
		// metadata_update/series_name rows this used to write carried no
		// series id, and those stay record-only (internal/undo/restorable.go).
		keepSeriesID := keepID
		recordSeriesChange(store, &database.OperationChange{
			ID:          ulid.Make().String(),
			OperationID: opID,
			ChangeType:  undo.ChangeTypeSeriesRename,
			FieldName:   "series_name",
			SeriesID:    &keepSeriesID,
			OldValue:    oldName,
			NewValue:    customName,
		})
		if progress != nil {
			_ = progress.Log("info",
				fmt.Sprintf("Renamed series from %q to %q", oldName, customName), nil)
		}
	}

	total := len(mergeIDs)
	if progress != nil {
		_ = progress.Log("info",
			fmt.Sprintf("Merging %d series into %q", total, keepName), nil)
		denom := total
		if denom == 0 {
			denom = 1
		}
		_ = progress.UpdateProgress(0, denom,
			fmt.Sprintf("Starting series merge... (0/%d, 0.00%%)", total))
	}

	// UNFILTERED reference counts, read ONCE before the merge loop and used
	// below to refuse any delete that would strand a book.
	//
	// This loop reassigns what GetBooksBySeriesIDAllVersions hands it, which
	// covers non-primary versions but still SKIPS TRASHED rows — and it then
	// deleted mergeID unconditionally, including after a reassignment it had
	// just recorded as failed. A series whose books are all trashed enumerated
	// EMPTY, reassigned nothing, and was deleted anyway. That is the shape that
	// left 6,893 phantom series IDs held by 13,322 live books on production
	// 2026-08-14; see internal/books/store/series_bookref.go.
	//
	// One scan for the whole run, not one per mergeID. The counts cannot go
	// stale in a direction that makes the guard wrong: books only ever move AWAY
	// from a mergeID (onto keepID, which this function never deletes), so
	// refCounts[mergeID] is an upper bound on what still references it and a
	// stale-high count refuses rather than permits.
	//
	// Fails CLOSED, before anything has been deleted. A store that cannot answer
	// the unfiltered question aborts the merge rather than falling back to the
	// filtered count — that fallback IS the bug, and it is silent. The rename
	// above has already been applied at this point and is deliberately not
	// rolled back: it strands nothing.
	refCounts, err := database.SeriesRefCounts(store)
	if err != nil {
		return SeriesMergeResult{}, fmt.Errorf("series merge refusing to run without unfiltered reference counts: %w", err)
	}

	// Membership of every merged-away series, hoisted once instead of once per
	// mergeID inside the loop (SERIES-MERGE-PERSERIES-SCAN-COST). keepID is
	// deliberately NOT served from this map: the author-linking read after the
	// loop must see the books this loop just moved in, so it stays a live
	// per-series read (one call, not a loop). mergeIDs are de-duplicated and
	// never equal keepID, so no in-loop read can be stale; Move keeps the map
	// honest anyway. Fails CLOSED like refCounts.
	members, err := database.SeriesMembershipAllVersions(store, mergeIDs)
	if err != nil {
		return SeriesMergeResult{}, fmt.Errorf("series merge refusing to run without series membership: %w", err)
	}

	var result SeriesMergeResult
	for i, mergeID := range mergeIDs {
		if progress != nil && progress.IsCanceled() {
			return result, fmt.Errorf("cancelled")
		}
		// Redundant since the de-duplication above also drops keepID, and kept
		// deliberately: this is the guard that stops the loop deleting the
		// series it is merging INTO, and it should not depend on a filter
		// twenty lines away staying correct.
		if mergeID == keepID {
			continue
		}
		// Hydrate the full row via GetBookByID and mutate/write THAT. The
		// tempting shortcut — bookCore.ToBook() then UpdateBook — would drop
		// the denormalized Author/Series (db:"-"): they are NOT covered by
		// UpdateBook's STOR-1 preserve-on-empty guard (which only restores
		// Description/VersionNotes/BookSig*). Hydrating keeps the write
		// correct and self-contained.
		// See docs/specs/2026-07-05-store-getter-fidelity-unification.md.
		//
		// AllVersions, not the Core listing getter: this loop repoints every
		// row it is handed and then calls DeleteSeries(mergeID) below. A
		// non-primary version the listing getter hides is one this loop never
		// repoints, and it is left holding a series that no longer exists.
		books := members[mergeID]

		mergeSeries, getErr := store.GetSeriesByID(mergeID)
		// gone: the store answered that the row does not exist, typically
		// because an interrupted earlier attempt of this merge deleted it. Its
		// books (phantom references included) are still repointed below; only
		// the delete and its undo row are skipped, since deleting a missing row
		// would journal a second series_delete row with no name to restore.
		gone := getErr == nil && mergeSeries == nil
		mergeSeriesName := ""
		if mergeSeries != nil {
			mergeSeriesName = mergeSeries.Name
		}
		// A lock protects the NAME the owner chose; moving a book onto a series
		// spelled the same keeps it, so only a differently-named keep series is a
		// move the lock forbids. mergeSeriesName is empty when the read failed,
		// which compares as different: the safe direction.
		checkLocks := opts.HonorLocks && mergeSeriesName != keepName

		// moved counts reassignments that actually SUCCEEDED, and is the
		// subtrahend of the reference guard below. It is deliberately NOT
		// len(books): that is what was ATTEMPTED, and every continue path in
		// this loop leaves a row still pointing at mergeID while still counting
		// toward len(books). Using the attempted count would make the guard
		// pass on exactly the failures it exists to catch.
		moved := 0
		for _, bookCore := range books {
			full, herr := store.GetBookByID(bookCore.ID)
			if herr != nil {
				result.Errors = append(result.Errors,
					fmt.Sprintf("failed to hydrate book %s: %v", bookCore.ID, herr))
				continue
			}
			if full == nil {
				// Was entirely silent — no error, no counter — and then fell
				// through to the delete. A row the series getter listed but
				// GetBookByID cannot hydrate is indistinguishable here from a
				// row that still holds mergeID, so it must be visible AND must
				// not count toward moved. Mirrors DedupSeries.
				result.Errors = append(result.Errors,
					fmt.Sprintf("book %s vanished between the series scan and hydration; "+
						"series %d kept, it may still reference it", bookCore.ID, mergeID))
				continue
			}
			if checkLocks {
				locks, lerr := database.LoadFieldLocks(store, full.ID)
				if lerr != nil {
					result.Errors = append(result.Errors,
						fmt.Sprintf("book %s: not moved off series %d, %v", full.ID, mergeID, lerr))
					continue
				}
				if locks.Locked(database.FieldKeySeriesName) {
					result.Errors = append(result.Errors,
						fmt.Sprintf("book %s: series name is user-locked as %q; not moved to %q (series %d kept)",
							full.ID, mergeSeriesName, keepName, mergeID))
					continue
				}
			}
			// The before-image comes from the row ModifyBook hands back -- the
			// row the write actually replaces -- not from bookCore (the index
			// copy, which can disagree). It is load-bearing: the revert
			// endpoint writes this OldValue back into Book.SeriesID. Mirrors
			// DedupSeries. ModifyBook writes SeriesID alone, on the row as it
			// is under the write lock, so a column another writer committed
			// between the hydrate above and this write is not reverted. A row
			// that already points at keepID is left alone and gets no ledger
			// row: nothing was overwritten, so there is nothing to undo.
			oldSeriesID := ""
			changed := false
			written, err := store.ModifyBook(full.ID, func(b *database.Book) error {
				if b.SeriesID != nil && *b.SeriesID == keepID {
					return database.ErrSkipBookWrite
				}
				if b.SeriesID != nil {
					oldSeriesID = fmt.Sprintf("%d", *b.SeriesID)
				}
				was := *b
				b.SeriesID = &keepID
				database.MarkTagChanges(&was, b, false) // the files name the series
				changed = true
				return nil
			})
			if err != nil {
				result.Errors = append(result.Errors,
					fmt.Sprintf("failed to reassign book %s: %v", bookCore.ID, err))
				continue
			}
			if written == nil {
				result.Errors = append(result.Errors,
					fmt.Sprintf("book %s vanished before its series could be reassigned; "+
						"series %d kept, it may still reference it", bookCore.ID, mergeID))
				continue
			}
			members.Move(bookCore.ID, mergeID, &keepID)
			moved++
			if changed {
				recordSeriesChange(store, &database.OperationChange{
					ID:          ulid.Make().String(),
					OperationID: opID,
					BookID:      bookCore.ID,
					ChangeType:  "metadata_update",
					FieldName:   "series_id",
					OldValue:    oldSeriesID,
					NewValue:    fmt.Sprintf("%d", keepID),
				})
			}
		}

		// Record the series deletion.
		// Refuse to delete a series that something we could not reassign still
		// points at. The unfiltered count minus what we actually MOVED is the
		// number of rows left holding mergeID.
		//
		// Since the enumeration above is GetBooksBySeriesIDAllVersions,
		// non-primary versions are not among them — that getter returns them,
		// so they get reassigned and counted in moved. What remains is TRASHED
		// rows (both series getters skip soft-deleted books, deliberately: a
		// trashed row cannot be repointed), rows whose UpdateBook failed, and
		// rows the reference count sees but GetBookByID cannot hydrate.
		//
		// The refusal is REPORTED, never silent, and MergedCount is not
		// incremented — a refused delete is not a completed merge. Books
		// already reassigned above stay reassigned; only the row removal is
		// refused, leaving a resolvable series ID for the rows we could not see.
		//
		// "Reported" was VERIFIED against the caller, not assumed. Landing in
		// result.Errors is necessary and was not sufficient: the sole caller
		// (server.RegisterSeriesMergeOp) discarded the result entirely and
		// reported len(mergeIDs) as the merged count on a hardcoded "success",
		// and the summary digest below went out at warn, which the db reporter
		// does not copy into op_errors_v2. Both were fixed with this guard. If
		// you add a second caller, make it read result.Errors.
		if stranded := refCounts[mergeID] - moved; stranded > 0 {
			// mergeSeriesName can be empty when the GetSeriesByID above failed,
			// and a bare `series 4021 ("")` strips the one identifier that makes
			// the message actionable.
			named := mergeSeriesName
			if named == "" {
				named = "name unavailable"
			}
			result.Errors = append(result.Errors,
				fmt.Sprintf("refusing to delete series %d (%q): %d book(s) still reference it "+
					"after reassigning %d to %d (trashed rows, which cannot be repointed, or rows "+
					"whose reassignment failed); the reassignable books were moved, the series row is kept",
					mergeID, named, stranded, moved, keepID))
			result.LeftIDs = append(result.LeftIDs, mergeID)
		} else if gone {
			result.MergedCount++
			if progress != nil {
				_ = progress.Log("info", fmt.Sprintf(
					"series %d no longer exists (already deleted, e.g. by an interrupted earlier run of this merge); "+
						"its remaining books were moved to %d and there is nothing to delete", mergeID, keepID), nil)
			}
		} else if err := store.DeleteSeries(mergeID); err != nil {
			result.Errors = append(result.Errors,
				fmt.Sprintf("failed to delete series %d: %v", mergeID, err))
			result.LeftIDs = append(result.LeftIDs, mergeID)
		} else {
			result.MergedCount++
			recordSeriesChange(store, &database.OperationChange{
				ID:          ulid.Make().String(),
				OperationID: opID,
				BookID:      "",
				ChangeType:  "series_delete",
				FieldName:   "series",
				OldValue:    fmt.Sprintf("%d:%s", mergeID, mergeSeriesName),
				NewValue:    fmt.Sprintf("merged_into:%d", keepID),
			})
		}

		if progress != nil {
			// "Processed", not "Merged": this counter advances once per loop
			// iteration whichever branch above was taken, so on a run where
			// every delete was REFUSED it used to stream "Merged 3/3 series
			// (100.00%)" while MergedCount stayed at zero. The live progress
			// stream is what an operator watches; it must not assert an
			// outcome the summary then contradicts.
			pct := float64(i+1) * 100.0 / float64(total)
			_ = progress.UpdateProgress(i+1, total,
				fmt.Sprintf("Processed %d/%d series (%d merged, %.2f%%)",
					i+1, total, result.MergedCount, pct))
		}

		// Heartbeat the lease on the per-series boundary and treat a lost lease as
		// a HARD ABORT (see DedupSeries): a lapsed lease resumes the scanner, so
		// writing past it means two writers on the same rows with no gate.
		if opts.Scan != nil && !opts.Scan.RenewScanStandDown(opID) {
			msg := fmt.Sprintf(
				"scan stand-down lease lost after %d/%d series; aborting the remaining merges before the library scanner resumes",
				i+1, total)
			result.Errors = append(result.Errors, msg)
			if progress != nil {
				_ = progress.Log("error", msg, nil)
			}
			return result, fmt.Errorf("series merge aborted: %s", msg)
		}
	}

	// Link all books in the kept series to every unique author collected above.
	if len(allAuthorIDs) > 1 {
		if progress != nil {
			_ = progress.Log("info",
				fmt.Sprintf("Linking books to %d authors", len(allAuthorIDs)), nil)
		}
		// AllVersions, not the Core listing getter. This one is a WRITE the
		// listing getter would silently under-apply rather than strand: the
		// authors collected from every merged-away series are linked onto the
		// books of the kept series, and a non-primary version skipped here
		// never gets them. Nothing revisits it — the merged series is gone by
		// this point — so the missing credits are permanent.
		allBooks, err := store.GetBooksBySeriesIDAllVersions(keepID)
		if err == nil {
			for _, book := range allBooks {
				existing, _ := store.GetBookAuthors(book.ID)
				existingMap := make(map[int]bool)
				for _, ba := range existing {
					existingMap[ba.AuthorID] = true
				}
				authors := existing
				var addedAuthors []int
				for aid := range allAuthorIDs {
					if !existingMap[aid] {
						authors = append(authors, database.BookAuthor{BookID: book.ID, AuthorID: aid})
						addedAuthors = append(addedAuthors, aid)
					}
				}
				if len(authors) > len(existing) {
					if err := store.SetBookAuthors(book.ID, authors); err != nil {
						result.Errors = append(result.Errors,
							fmt.Sprintf("failed to set authors for book %s: %v", book.ID, err))
					} else {
						recordSeriesChange(store, &database.OperationChange{
							ID:          ulid.Make().String(),
							OperationID: opID,
							BookID:      book.ID,
							ChangeType:  "author_link",
							FieldName:   "book_authors",
							OldValue:    fmt.Sprintf("%d authors", len(existing)),
							NewValue:    fmt.Sprintf("%d authors (added %v)", len(authors), addedAuthors),
						})
					}
				}
			}
		}
	}

	if progress != nil {
		msg := fmt.Sprintf("Series merge complete: merged %d of %d, %d errors",
			result.MergedCount, total, len(result.Errors))
		_ = progress.Log("info", msg, nil)
		if len(result.Errors) > 0 {
			// "error", not "warn". The db reporter copies an entry into
			// op_errors_v2 only at error level or above, so a warn digest left
			// the op's error table EMPTY -- and a refused delete then read as a
			// clean run with zero errors. The caller also returns a non-nil
			// error now (duplicates_ops.go), which is the other half of making
			// this visible.
			errDetail := strings.Join(result.Errors[:minInt(len(result.Errors), 10)], "; ")
			if len(result.Errors) > 10 {
				errDetail += fmt.Sprintf(" (and %d more)", len(result.Errors)-10)
			}
			_ = progress.Log("error", fmt.Sprintf("Errors: %s", errDetail), nil)
		}
		denom := total
		if denom == 0 {
			denom = 1
		}
		_ = progress.UpdateProgress(denom, denom,
			fmt.Sprintf("%s (%d/%d, 100.00%%)", msg, total, total))
	}

	return result, nil
}

// ── helpers ───────────────────────────────────────────────────────────────────

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
