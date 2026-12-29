// file: internal/server/duplicates_helpers.go
// guid: 550a807d-8c00-4e34-9a8c-52a80710a0b9
//
// Shared, non-HTTP helpers that were extracted from duplicates_handlers.go when
// the 17 duplicates HTTP handlers moved to internal/server/handlers/duplicates.
// These helpers STAY in package server because they are referenced by files that
// did not move:
//
//   - filterReviewedAuthorGroups      → duplicates_ops.go (author-scan op) and
//                                        wire_handlers.go (system handler injection)
//   - executeSeriesPrune              → duplicates_ops.go, server_maintenance_deps.go
//   - executeSeriesNormalizeCore      → duplicates_ops.go, server_maintenance_deps.go
//   - computeSeriesNormalizeActions   → executeSeriesNormalizeCore + duplicates_handlers_test.go
//   - mergeSeriesGroupHelper          → executeSeriesNormalizeCore
//   - seriesNormalizeAction           → computeSeriesNormalizeActions
//
// Signatures and the *Server-method-vs-package-func form are preserved EXACTLY
// so existing callers (and tests) compile unchanged. The duplicates sub-package
// reaches the handler-facing helpers via injected func closures wired in
// wire_handlers.go (it cannot call s.<method>).

package server

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"golang.org/x/sync/errgroup"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/operations"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
	ulid "github.com/oklog/ulid/v2"
)

// seriesPruneStore is what executeSeriesPrune calls; the per-group merge and
// per-orphan delete it loops over live in internal/dedup (series_prune_core.go)
// beside the Repairs fixer that applies them one row at a time, so the
// interface does too. seriesMergeStore is what the series normalize helpers
// call, measured by emptying it and reading the compiler's enumeration (an
// inline anonymous interface of database.* embeds, 60 methods, until then).
type seriesPruneStore = dedup.SeriesPruneStore

type seriesMergeStore interface {
	GetAllSeries() ([]database.Series, error)
	// GetAllSeriesBookCounts says which series hold books: only a series that
	// holds some vouches for a stripped name ("Fahrenheit" with 0 books is no
	// evidence that "Fahrenheit 451" is book 451 of it).
	GetAllSeriesBookCounts() (map[int]int, error)
	GetBooksBySeriesIDCore(seriesID int) ([]database.BookCore, error)
	// GetAuthorByID names a series' author, so a base that is only the
	// author's name ("Pratchett 05") is not made into a series.
	GetAuthorByID(id int) (*database.Author, error)
}

// filterReviewedAuthorGroups removes author dedup groups where all author IDs
// have already been reviewed via AI scans (applied results with skip/split/merge).
func (s *Server) filterReviewedAuthorGroups(groups []dedup.AuthorDedupGroup) []dedup.AuthorDedupGroup {
	if s.aiScanStore == nil {
		return groups
	}
	applied, err := s.aiScanStore.GetAllAppliedResults()
	if err != nil || len(applied) == 0 {
		return groups
	}

	// Build set of reviewed author ID sets (key = sorted comma-joined IDs)
	reviewedSets := make(map[string]bool)
	for _, r := range applied {
		if len(r.Suggestion.AuthorIDs) < 2 {
			continue
		}
		ids := make([]int, len(r.Suggestion.AuthorIDs))
		copy(ids, r.Suggestion.AuthorIDs)
		sort.Ints(ids)
		parts := make([]string, len(ids))
		for i, id := range ids {
			parts[i] = strconv.Itoa(id)
		}
		reviewedSets[strings.Join(parts, ",")] = true
	}

	if len(reviewedSets) == 0 {
		return groups
	}

	// Filter: exclude groups whose author IDs match a reviewed set
	filtered := make([]dedup.AuthorDedupGroup, 0, len(groups))
	for _, g := range groups {
		ids := make([]int, 0, 1+len(g.Variants))
		ids = append(ids, g.Canonical.ID)
		for _, v := range g.Variants {
			ids = append(ids, v.ID)
		}
		sort.Ints(ids)
		parts := make([]string, len(ids))
		for i, id := range ids {
			parts[i] = strconv.Itoa(id)
		}
		key := strings.Join(parts, ",")
		if !reviewedSets[key] {
			filtered = append(filtered, g)
		}
	}
	return filtered
}

// executeSeriesPrune performs the actual series prune logic (used by both HTTP handler and scheduler).
//
// It is a whole-library loop over the cores in internal/dedup
// (series_prune_core.go): dedup.GroupDuplicateSeries and
// dedup.VoteSeriesCanonical choose, dedup.MergeSeriesGroup merges one group,
// dedup.DeleteOrphanSeries deletes one orphan. The Repairs fixer
// dedup.series-prune applies the same cores one row at a time. What stays
// here is what only the whole-library run has: progress, counters, the
// once-per-run reads, the summary ledger row and the cache invalidation.
//
// Counters and the cache invalidation are hoisted to the top and deferred on
// purpose. This function has seven exits — two ctx cancellations, two store
// failures, both fail-closed reference-count guards (phase 1's and phase 2's),
// and the normal end. All but two of them can be reached AFTER phase 1 has
// already repointed books — the exceptions are phase 1's own reference-count
// guard and the initial GetAllSeries failure, which both return before any
// repointing happens and are listed here only so the count is complete.
// Invalidating
// only at the normal exit left the other five serving pre-merge membership under
// the cached list's 24-hour TTL, which is the 2026-08-14 production symptom
// quoted below reached from a third direction. A defer is the only form that
// cannot be bypassed by the next early return somebody adds.
func (s *Server) executeSeriesPrune(ctx context.Context, store seriesPruneStore, progress operations.ProgressReporter, operationID string) (err error) {
	_ = progress.Log("info", "Starting series auto-prune...", nil)

	// Declared before the first exit so the deferred invalidation can see them.
	totalMerged := 0
	orphansDeleted := 0
	// Books actually repointed, counted separately from series deleted.
	//
	// These used to be the same thing: a merge either repointed everything and
	// deleted the series, or errored. Now a merge can repoint some books and then
	// REFUSE the delete, which changes book→series assignments while leaving
	// totalMerged at zero.
	booksRepointed := 0
	var mergeErrors []string
	// Ledger rows the store refused. The writes they describe stand; before
	// the extraction these failures were discarded without a trace, so they
	// are reported in a warn line and never change the run's outcome.
	unrecorded := 0

	// Drop the cached series list, but only when this run actually changed
	// something.
	//
	// The cache holds a 24-hour TTL and is warmed at startup, and until 2026-08-14
	// it was invalidated only by the interactive entities API — so a prune that
	// merged and deleted correctly left /api/v1/series serving the pre-prune list,
	// which is indistinguishable from a prune that did nothing. Measured on
	// production: "17 duplicates merged, 326 orphans deleted, 0 errors" followed by
	// a series list still reporting all 14,629 rows.
	//
	// A run that changed nothing must NOT invalidate: dropping a warm cache costs a
	// full recount for no reason. Same rule the author-conjunction repair follows
	// (658d91a2). "Changed nothing" is why booksRepointed is in the predicate and
	// not just rows removed — see its declaration above.
	defer func() {
		if totalMerged+orphansDeleted > 0 || booksRepointed > 0 {
			s.InvalidateSeriesCache()
			_ = progress.Log("info", fmt.Sprintf(
				"Invalidated the cached series list (%d rows removed, %d books repointed)",
				totalMerged+orphansDeleted, booksRepointed), nil)
		}

		// Attaching the recorded errors here, to the NAMED return, is what makes
		// them survive every exit rather than only the last one.
		//
		// Both cancellation exits used to `return ctx.Err()` bare. Phase 1 can
		// refuse a delete -- appending "REFUSING to delete it ... Re-run after
		// resolving the errors above" to mergeErrors -- and then the operator
		// cancels, or the maintenance window's context ends. A bare return
		// destroyed that message and the counts with it, leaving "context
		// canceled" and no record that a series is now half-merged.
		//
		// That is the same defect this change fixes one file over with
		// errors.Join(opErr, ctx.Err()); doing it in the defer means the NEXT
		// early return somebody adds inherits the behaviour instead of
		// reintroducing the bug.
		if len(mergeErrors) == 0 {
			return
		}
		detail := strings.Join(mergeErrors[:min(len(mergeErrors), 10)], "; ")
		if len(mergeErrors) > 10 {
			detail += fmt.Sprintf(" (and %d more)", len(mergeErrors)-10)
		}
		recorded := fmt.Errorf("series prune recorded %d error(s) (%d series merged, %d orphans deleted, %d books repointed): %s",
			len(mergeErrors), totalMerged, orphansDeleted, booksRepointed, detail)
		if err != nil {
			err = errors.Join(err, recorded)
			return
		}
		err = recorded
	}()

	// Every ledger row of the cores is written under this run's operation, as
	// the inline loop always wrote them, and only when the run has one. A
	// failed write was ignored before the extraction and still is.
	record := func(c *database.OperationChange) error {
		if operationID == "" {
			return nil
		}
		c.ID = ulid.Make().String()
		c.OperationID = operationID
		return database.RecordOperationChange(store, c)
	}
	// The cores' rows land after the write each describes (RecordAfterWrite),
	// as the inline loop always wrote them.
	ledger := dedup.RecordAfterWrite(record)

	allSeries, err := store.GetAllSeries()
	if err != nil {
		return fmt.Errorf("failed to get series: %w", err)
	}

	// Schedule: scan phase (N=len(allSeries)) + 1 orphan phase + 1 done.
	totalSteps := len(allSeries) + 2
	_ = progress.UpdateProgress(0, totalSteps, fmt.Sprintf("Scanning %d series... (0/%d 0.00%%)", len(allSeries), totalSteps))

	// Group by LOWER(TRIM(name)) + author_id, held rows left out
	// (dedup.GroupDuplicateSeries).
	groups, held := dedup.GroupDuplicateSeries(allSeries)

	// UNFILTERED reference counts for PHASE 1, read once before the merge loop.
	//
	// Phase 1's existing repointFailed gate answers "did every row I was HANDED
	// get repointed?". That is a different question from "is anything still
	// pointing at this series?", and only the second one is safe to delete on.
	// GetBooksBySeriesIDAllVersions below returns non-primary versions but still
	// SKIPS TRASHED rows, so a series whose books are all in the trash
	// enumerates EMPTY, repoints nothing, passes repointFailed == 0 and used to
	// be deleted — stranding every trashed row on a series ID that no longer
	// resolves. That is the surviving half of the hazard that left 6,893 phantom
	// series IDs held by 13,322 live books (+702 trashed) on production
	// 2026-08-14; see internal/books/store/series_bookref.go.
	//
	// Read ONCE for the whole library rather than per series: it turns one scan
	// per duplicate group into one scan total, and the counts cannot go stale in
	// a direction that makes this guard wrong. Phase 1 only ever moves books AWAY
	// from a merged-from series, and each series ID belongs to exactly one group
	// and is visited once, so refCounts[ser.ID] is an upper bound on what still
	// references it — a stale-high count refuses, never permits.
	//
	// Fails CLOSED, and before anything has been deleted. A store that cannot
	// answer the unfiltered question aborts the prune rather than falling back to
	// the filtered count; that fallback IS the bug, and it is silent.
	phase1RefCounts, refCountErr := database.SeriesRefCounts(store)
	if refCountErr != nil {
		return fmt.Errorf("series prune refusing to merge without unfiltered reference counts: %w", refCountErr)
	}

	// Complete (AllVersions) membership of every series phase 1 may merge away,
	// read ONCE instead of once per series inside the loop below
	// (SERIES-MERGE-PERSERIES-SCAN-COST): with a tainted memdb each per-series
	// read was a full "book:" Pebble scan.
	//
	// Staleness: groups are disjoint and each merged-from series is read once,
	// and books only move from it onto its own group's keeper, which is never
	// read from this map. So no read here can see a stale entry today. Every
	// successful repoint is still recorded with Move (inside
	// dedup.MergeSeriesGroup), so the map stays equal to what a fresh read would
	// return if a later change adds such a read.
	//
	// Fails CLOSED, before anything is written, like phase1RefCounts.
	var phase1IDs []int
	for _, group := range groups {
		for _, s := range group.Members {
			phase1IDs = append(phase1IDs, s.ID)
		}
	}
	phase1Members, memberErr := database.SeriesMembershipAllVersions(store, phase1IDs)
	if memberErr != nil {
		return fmt.Errorf("series prune refusing to merge without series membership: %w", memberErr)
	}

	// Phase 1: Merge duplicates. Counters are declared at the top of the function
	// so the deferred cache invalidation can observe them on every exit path.
	dupGroupCount := 0

	for _, group := range groups {
		dupGroupCount++

		if ctx.Err() != nil {
			return ctx.Err()
		}

		// Pick canonical: most books, then lowest ID. A failed count
		// disqualifies the whole group (see dedup.VoteSeriesCanonical).
		vote, voteErr := dedup.VoteSeriesCanonical(store, group.Members)
		if voteErr != nil {
			mergeErrors = append(mergeErrors, voteErr.Error())
			continue
		}
		keep := group.Members[vote.CanonicalIdx]
		away := make([]database.Series, 0, len(group.Members)-1)
		for i, ser := range group.Members {
			if i != vote.CanonicalIdx {
				away = append(away, ser)
			}
		}
		merged := dedup.MergeSeriesGroup(store, keep, away, phase1RefCounts, phase1Members, ledger)
		totalMerged += merged.Merged
		// Counted on the WRITE succeeding, whether or not the series delete
		// that follows was refused: a repoint with no operation to attribute it
		// to still changed the book's series and still invalidates the cached
		// series list.
		booksRepointed += merged.Repointed
		mergeErrors = append(mergeErrors, merged.Errors...)
		unrecorded += len(merged.Unrecorded)
	}

	_ = progress.Log("info", fmt.Sprintf("Phase 1 complete: merged %d duplicate series from %d groups", totalMerged, dupGroupCount), nil)
	orphanStep := len(allSeries) + 1
	_ = progress.UpdateProgress(orphanStep, totalSteps, fmt.Sprintf("Scanning for orphan series... (%d/%d %.2f%%)", orphanStep, totalSteps, float64(orphanStep)/float64(totalSteps)*100))

	// Phase 2: Delete orphan series — series NOTHING references.
	//
	// This used to ask GetBooksBySeriesIDCore, which skips trashed and
	// non-primary books. Those books still hold the series_id, so deleting on a
	// zero from that counter left them pointing at a row that no longer exists.
	// On production 2026-08-14 that had already produced 6,893 phantom series
	// IDs held by 13,322 live books (+702 trashed), every one of them rendering
	// with no series. See internal/books/store/series_bookref.go.
	//
	// The reference counts are computed ONCE for the whole library rather than
	// per series: it turns 14,626 scans into one, and more importantly it is the
	// only form in which "referenced by nothing" is actually answerable.
	//
	// This is a SECOND, FRESH scan — do NOT "optimize" it into reusing
	// phase1RefCounts. Phase 1 repoints books ONTO the canonical series it keeps,
	// so a canonical series that had zero references when phase1RefCounts was
	// read can hold several by the time this loop runs. Phase 1's guard is
	// RELATIVE (count minus what it moved) and is monotone-safe against its own
	// writes; this one is ABSOLUTE (== 0) and is not. Reusing the pre-Phase-1 map
	// here would delete the merge TARGET out from under every book Phase 1 just
	// moved into it — a worse bug than the one the guard exists to prevent.
	refCounter := database.AsSeriesBookRefStore(store)
	if refCounter == nil {
		// Deliberately fatal. Falling back to the filtered counter is precisely
		// the bug being removed, and it would delete rows while reporting
		// success — the failure family this repo keeps rediscovering.
		return fmt.Errorf("series prune: store cannot count unfiltered series references (got %T); "+
			"refusing to delete orphans from a filtered count, which silently drops "+
			"series whose books are trashed or non-primary", store)
	}
	refCounts, refErr := refCounter.GetAllSeriesBookRefCounts()
	if refErr != nil {
		return fmt.Errorf("series prune: failed to count series references: %w", refErr)
	}
	_ = progress.Log("info", fmt.Sprintf("Reference scan: %d series are referenced by at least one book (any state)", len(refCounts)), nil)

	// Re-fetch series to account for merges
	refreshedSeries, err := store.GetAllSeries()
	if err != nil {
		// Recorded as an error, not just logged. This skips the ENTIRE orphan
		// sweep, and without an entry in mergeErrors the run still reported
		// "0 errors" — a false clean bill of health on the one phase whose job is
		// finding stale rows. The two failures eight lines above (refCounter nil,
		// GetAllSeriesBookRefCounts failing) are hard returns; this one was the
		// odd branch out.
		mergeErrors = append(mergeErrors, fmt.Sprintf(
			"failed to refresh the series list; the orphan sweep was SKIPPED entirely "+
				"and no orphan count in this run's summary is meaningful: %v", err))
		_ = progress.Log("warn", fmt.Sprintf("Failed to refresh series list, skipping orphan sweep: %v", err), nil)
	} else {
		for _, ser := range refreshedSeries {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// A referenced row and a held one (kept for an undo; counted with
			// the merge pass's held rows) are both left alone.
			orphan := dedup.DeleteOrphanSeries(store, ser, refCounts[ser.ID], ledger)
			if orphan.Err != nil {
				mergeErrors = append(mergeErrors, orphan.Err.Error())
			}
			if orphan.Deleted {
				orphansDeleted++
			}
			if orphan.Unrecorded != nil {
				unrecorded++
			}
		}
	}

	totalCleaned := totalMerged + orphansDeleted
	if held > 0 {
		_ = progress.Log("info", fmt.Sprintf("%d held series rows were kept (an undo links books back to them)", held), nil)
	}
	resultMsg := fmt.Sprintf("Series prune complete: %d duplicates merged, %d orphans deleted (%d total cleaned, %d errors)",
		totalMerged, orphansDeleted, totalCleaned, len(mergeErrors))
	_ = progress.Log("info", resultMsg, nil)

	// Record summary change
	if rerr := record(&database.OperationChange{
		ChangeType: "series_prune_summary",
		FieldName:  "summary",
		OldValue:   fmt.Sprintf("%d total series scanned", len(allSeries)),
		NewValue:   resultMsg,
	}); rerr != nil {
		unrecorded++
	}
	if unrecorded > 0 {
		_ = progress.Log("warn", fmt.Sprintf("%d change row(s) of this run could not be recorded; the changes themselves were made", unrecorded), nil)
	}
	// Capped at ten in the message so a run with thousands of failures does not
	// produce an unreadable error string; the count above it is the complete
	// figure, and every entry is in the operation log.
	errDetail := ""
	if len(mergeErrors) > 0 {
		errDetail = strings.Join(mergeErrors[:min(len(mergeErrors), 10)], "; ")
		if len(mergeErrors) > 10 {
			errDetail += fmt.Sprintf(" (and %d more)", len(mergeErrors)-10)
		}
		_ = progress.Log("warn", fmt.Sprintf("Errors: %s", errDetail), nil)
	}
	_ = progress.UpdateProgress(totalSteps, totalSteps, fmt.Sprintf("%s (%d/%d 100.00%%)", resultMsg, totalSteps, totalSteps))

	if s.dedupCache != nil {
		s.dedupCache.InvalidateAll()
	}
	// The cached series list is dropped by the deferred invalidation at the top of
	// this function, so that every exit path gets it and not just this one.

	// The errors are turned into this function's return value by the deferred
	// block at the top -- NOT here.
	//
	// Until 2026-08-24 this was an unconditional `return nil`, so mergeErrors --
	// every hydrate failure, every refused delete, every skipped orphan sweep --
	// reached the operator only as a warn line truncated to ten entries. The caller
	// (duplicates_ops.go) read the nil, set status "success" and emitted "Series
	// prune completed"; the nightly maintenance job did the same.
	//
	// That made the fail-closed refusal added in #2828 self-defeating. Its whole
	// purpose is to stop a merge deleting a series whose books could not all be
	// moved, and its message ends "Re-run after resolving the errors above" -- an
	// instruction delivered to a run that reported itself green, so nobody re-ran
	// it. The books stay split across both series rows indefinitely.
	//
	// This is the same predicate mistake the cache invalidation had: repoint-then-
	// refuse is an outcome class that did not exist when these conditions were
	// written, and it has to be taught to every condition that consumes the same
	// facts, not just the first one noticed.
	return nil
}

// seriesNormalizeAction describes a single action the normalize pass would take.
type seriesNormalizeAction struct {
	SeriesID      int    `json:"series_id"`
	OldName       string `json:"old_name"`
	NewName       string `json:"new_name"`
	NewPosition   string `json:"new_position,omitempty"`
	Action        string `json:"action"` // "rename", "merge_into", "flag"
	MergeTargetID *int   `json:"merge_target_id,omitempty"`
	BookCount     int    `json:"book_count"`
	// Rule names the pattern that matched, so an operator reading the preview
	// can tell a keyword-vouched strip from a bare-number one.
	Rule string `json:"rule,omitempty"`
	// FlagReason distinguishes the TWO populations that now share Action:"flag".
	// It used to mean only "the series name is the book's title"; it now also
	// means "there is a number here but stripping it would produce garbage".
	// Those need different handling, so the preview must not merge them.
	FlagReason string `json:"flag_reason,omitempty"`
	// CandidateName/CandidatePosition show what an un-vouched flag DECLINED to
	// do, so the operator can approve it by hand instead of guessing.
	CandidateName     string `json:"candidate_name,omitempty"`
	CandidatePosition string `json:"candidate_position,omitempty"`
}

// computeSeriesNormalizeActions iterates all series, strips contamination from
// each name, and returns the list of rename / merge_into / flag actions that
// would be taken by a full normalize run. No writes are performed.
//
// Returns an error rather than swallowing one. This used to be `return nil` on a
// GetAllSeries failure, with no error return to put it in and no log: an empty
// action list is indistinguishable from "the library is already clean", so a
// store failure made the operation report "Series normalization complete,
// affected_books=0" with status success. The same swallow zeroed the dry-run
// PREVIEW, so the operator's pre-approval check also showed a clean, empty list —
// nothing had been examined in either case.
func computeSeriesNormalizeActions(store seriesMergeStore) ([]seriesNormalizeAction, error) {
	allSeries, err := store.GetAllSeries()
	if err != nil {
		return nil, fmt.Errorf("failed to list series: %w", err)
	}

	type groupKey struct {
		name     string
		authorID int
	}
	keyOf := func(name string, authorID *int) groupKey {
		aid := 0
		if authorID != nil {
			aid = *authorID
		}
		return groupKey{name: strings.ToLower(strings.TrimSpace(name)), authorID: aid}
	}

	// Pass 1: clean every name once, and index the series that are already
	// clean. A cleaned name that matches an existing clean series of the same
	// author MERGES into it. It used to be renamed instead, because canonical
	// only held names this pass itself rewrote: the 2026-12-21 prod dry run
	// would have made 238 duplicate series ("Wheel of Time 07" beside the
	// existing "Wheel of Time").
	//
	// Hints (the member books' titles and the author's name, 2026-12-21) can
	// only stop a strip, so a name the bare rules leave clean stays clean with
	// hints; only the touched names need their books read.
	bookCounts, err := store.GetAllSeriesBookCounts()
	if err != nil {
		return nil, fmt.Errorf("failed to count series books: %w", err)
	}
	canonical := make(map[groupKey]int)
	// clean holds the clean names that HOLD books. Only those corroborate a
	// strip: the 2026-12-21 preview cut "Fahrenheit 451" to "Fahrenheit" #451
	// and "Dungeon Diving 101" to #101 on the word of a 0-book "Fahrenheit" and
	// "Dungeon Diving" row. An empty row is still a merge target.
	clean := make(map[groupKey]bool)
	var touched []int // indexes into allSeries
	for i, s := range allSeries {
		c := metadata.StripSeriesContamination(s.Name, "")
		if !c.Flag && c.Name == s.Name && c.Position == "" {
			k := keyOf(s.Name, s.AuthorID)
			if _, ok := canonical[k]; !ok {
				canonical[k] = s.ID
			}
			if bookCounts[s.ID] > 0 {
				clean[k] = true
			}
			continue
		}
		touched = append(touched, i)
	}

	// Pass 2: the touched series' books, on a bounded pool (one store read per
	// series over a library-scale set, CLAUDE.md "Concurrency"). Each worker
	// writes only its own index, so the partition is disjoint by construction.
	// A failed read fails the plan: a series planned without its titles could
	// cut one ("Fahrenheit 451"), and the old `books, _ :=` also reported a
	// wrong BookCount.
	books := make([][]database.BookCore, len(touched))
	var g errgroup.Group
	g.SetLimit(runtime.NumCPU())
	for j, i := range touched {
		g.Go(func() error {
			b, bErr := store.GetBooksBySeriesIDCore(allSeries[i].ID)
			if bErr != nil {
				return fmt.Errorf("books of series %d: %w", allSeries[i].ID, bErr)
			}
			books[j] = b
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, fmt.Errorf("failed to read series members: %w", err)
	}

	authorNames := make(map[int]string)
	authorName := func(id *int) string {
		if id == nil {
			return ""
		}
		if n, ok := authorNames[*id]; ok {
			return n
		}
		n := ""
		if a, aErr := store.GetAuthorByID(*id); aErr == nil && a != nil {
			n = a.Name
		}
		authorNames[*id] = n
		return n
	}

	// Pass 3: the rules again with the hints, and the positions the
	// contaminated series of each cleaned base hold (the sibling
	// corroboration). Only siblings that hold books count, for the same reason
	// clean does, and only a DIFFERENT position counts: five "Fahrenheit 451"
	// rows of one book are one book filed five times, not a series that has a
	// book 451 (round-4 prod preview, 2026-12-21).
	cleanups := make([]metadata.SeriesCleanup, len(touched))
	siblingPositions := make(map[groupKey]map[string]int)
	for j, i := range touched {
		s := allSeries[i]
		h := metadata.SeriesHints{Author: authorName(s.AuthorID)}
		for _, b := range books[j] {
			h.Titles = append(h.Titles, b.Title)
		}
		c := metadata.StripSeriesContaminationWith(s.Name, h)
		cleanups[j] = c
		if !c.Flag && c.Position != "" && len(books[j]) > 0 {
			k := keyOf(c.Name, s.AuthorID)
			if siblingPositions[k] == nil {
				siblingPositions[k] = make(map[string]int)
			}
			siblingPositions[k][c.Position]++
		}
	}
	// corroborated: a clean series of the name and author holds books, or a
	// contaminated series of the author sharing the base holds books at
	// another position.
	corroborated := func(key groupKey, pos string) bool {
		if clean[key] {
			return true
		}
		for p := range siblingPositions[key] {
			if p != pos {
				return true
			}
		}
		return false
	}
	// cleanNames are the clean names of any author, for flagDuplicateRenames.
	cleanNames := make(map[string]bool, len(canonical))
	for k := range canonical {
		cleanNames[k.name] = true
	}

	var actions []seriesNormalizeAction
	for j, i := range touched {
		s := allSeries[i]
		c := cleanups[j]
		n := len(books[j])
		cleaned, pos := c.Name, c.Position

		if c.Flag {
			actions = append(actions, seriesNormalizeAction{
				SeriesID:          s.ID,
				OldName:           s.Name,
				NewName:           s.Name,
				Action:            "flag",
				BookCount:         n,
				Rule:              c.Rule,
				FlagReason:        string(c.FlagReason),
				CandidateName:     c.CandidateName,
				CandidatePosition: c.CandidatePosition,
			})
			continue
		}

		if cleaned == s.Name && pos == "" {
			continue
		}

		key := keyOf(cleaned, s.AuthorID)

		// This is a BULK pass that renames, merges and moves files across the
		// library, so a lone unpadded bare number needs the library to vouch for
		// it, the same corroboration maintenance.SeriesDenumber requires (see the
		// two-policy note in internal/metadata/series_position.go): an existing
		// clean series of that name and author, or another series of the author
		// sharing the base. "From a Buick 8", "Apollo 8", "Simulacron-3",
		// "Fahrenheit 451" and "SAO 3" have neither and are flagged for the
		// owner instead. A single-book write still strips them, by his ruling.
		//
		// A trailing number WORD is the same evidence as a bare number and gets
		// the same rule: "Ready Player One" cut to "Ready Player" #1 is the
		// ordinal twin of "From a Buick 8".
		flag := func(reason string) {
			candPos := pos
			if candPos == "" {
				candPos = c.DiscardedPosition
			}
			actions = append(actions, seriesNormalizeAction{
				SeriesID:          s.ID,
				OldName:           s.Name,
				NewName:           s.Name,
				Action:            "flag",
				BookCount:         n,
				Rule:              c.Rule,
				FlagReason:        reason,
				CandidateName:     cleaned,
				CandidatePosition: candPos,
			})
		}
		isCorroborated := corroborated(key, pos)
		// A position over 99 is a chapter, a part count or a year far more
		// often than a volume ("My_Vampire_System_201", "Dungeon Diving 101"),
		// whatever rule found it. Only a series that holds books vouches for it.
		if p, pErr := strconv.Atoi(pos); pErr == nil && p > seriesNormalizeMaxPosition && !isCorroborated {
			flag(flagPositionOutOfRange)
			continue
		}
		if (c.Rule == metadata.RuleTrailingBare || c.Rule == metadata.RuleTrailingOrdinal) &&
			!c.Padded && !isCorroborated {
			flag(flagUncorroboratedBareNumber)
			continue
		}
		// A base shaped like a file name ("Listening-to-Arcane-Kingdom-...",
		// "...-Scribd", "My_Vampire_System") is not a series name to create.
		if !clean[key] && looksLikeFileName(cleaned) {
			flag(flagFileNameBase)
			continue
		}
		// A member row that is not one book (a folder of several books filed
		// as one row) must not be renamed, merged, organized or retagged as
		// volume N: on 2026-12-21 "Safehold 04", a row titled "David Weber"
		// holding 1,626 files of several Weber novels, was moved into
		// Safehold/ and had Safehold #4 written into its files.
		if seriesMemberIsNotOneBook(books[j], authorName(s.AuthorID)) {
			flag(flagMemberNotOneBook)
			continue
		}
		// "Blood Music 2" holding the book "Blood Music" is part 2 of that
		// one novel, not book 2 of a series named after it.
		if seriesBaseIsMemberTitle(cleaned, books[j]) {
			flag(flagBaseIsBookTitle)
			continue
		}
		// A bracketed number is ~90% debris of one shattered book (the
		// 2026-09-02 measurement behind DiscardedPosition): "Catalyst Gate (7)"
		// x80, "Ghosts of the Tsunami ... (1)".."(21)". The write path drops
		// the number; the bulk pass, which merges and moves files, leaves the
		// call to the owner.
		if c.Rule == metadata.RuleBracketed {
			flag(flagBracketedReview)
			continue
		}

		if existingID, ok := canonical[key]; ok {
			actions = append(actions, seriesNormalizeAction{
				SeriesID:      s.ID,
				OldName:       s.Name,
				NewName:       cleaned,
				NewPosition:   pos,
				Action:        "merge_into",
				MergeTargetID: &existingID,
				BookCount:     n,
				Rule:          c.Rule,
			})
		} else {
			canonical[key] = s.ID
			actions = append(actions, seriesNormalizeAction{
				SeriesID:    s.ID,
				OldName:     s.Name,
				NewName:     cleaned,
				NewPosition: pos,
				Action:      "rename",
				BookCount:   n,
				Rule:        c.Rule,
			})
		}
	}
	return flagDuplicateRenames(actions, cleanNames), nil
}

// flagDuplicateRenames turns into flags every rename whose new name another
// rename of the plan also takes, and every merge into one of those. The
// 2026-12-21 preview renamed 27 rows to one "Listening-to-...-Scribd" name and
// 11 to "The Burning Maze", each under its own (file-derived) author id: the
// planner's per-author key never saw them collide, so the run would have made
// 27 series of one name. Which author is right is the owner's call.
//
// A rename onto a name that a clean series of ANOTHER author already has is
// flagged the same way ("Honor Harrington 07" beside another author id's
// "Honor Harrington"): it would make a second series of that name.
func flagDuplicateRenames(actions []seriesNormalizeAction, cleanNames map[string]bool) []seriesNormalizeAction {
	targets := make(map[string]int)
	for _, a := range actions {
		if a.Action == "rename" {
			targets[strings.ToLower(strings.TrimSpace(a.NewName))]++
		}
	}
	dropped := make(map[int]bool)
	toFlag := func(a *seriesNormalizeAction) {
		a.CandidateName, a.CandidatePosition = a.NewName, a.NewPosition
		a.NewName, a.NewPosition = a.OldName, ""
		a.MergeTargetID = nil
		a.Action = "flag"
		a.FlagReason = flagDuplicateRenameTarget
	}
	for i := range actions {
		a := &actions[i]
		t := strings.ToLower(strings.TrimSpace(a.NewName))
		if a.Action == "rename" && (targets[t] > 1 || cleanNames[t]) {
			dropped[a.SeriesID] = true
			toFlag(a)
		}
	}
	for i := range actions {
		a := &actions[i]
		if a.Action == "merge_into" && a.MergeTargetID != nil && dropped[*a.MergeTargetID] {
			toFlag(a)
		}
	}
	return actions
}

// Flag reasons of computeSeriesNormalizeActions, beside metadata's own.
const (
	// flagUncorroboratedBareNumber: the only evidence of a position is one
	// unpadded bare trailing number.
	flagUncorroboratedBareNumber = "uncorroborated-bare-number"
	// flagPositionOutOfRange: the position is over seriesNormalizeMaxPosition
	// and no series holding books vouches for it.
	flagPositionOutOfRange = "position-out-of-range"
	// flagFileNameBase: the cleaned name is shaped like a file name.
	flagFileNameBase = "file-name-base"
	// flagBaseIsBookTitle: the cleaned name is the title of a book in the
	// series, so the number numbers parts of that book.
	flagBaseIsBookTitle = "base-is-book-title"
	// flagMemberNotOneBook: a book in the series is several books in one row
	// (seriesMemberIsNotOneBook).
	flagMemberNotOneBook = "member-not-one-book"
	// flagBracketedReview: a bracketed number, left to the owner in bulk.
	flagBracketedReview = "bracketed-review"
	// flagDuplicateRenameTarget: several series (of different authors) would
	// be renamed to the same new name in one run.
	flagDuplicateRenameTarget = "duplicate-rename-target"
)

// seriesNormalizeMaxPosition is the highest position the bulk pass strips
// without a series holding books to vouch for it.
const seriesNormalizeMaxPosition = 99

// fileNameMarkers are words that only a downloaded file name carries.
var fileNameMarkers = regexp.MustCompile(`(?i)scribd|\blistening-to-|\.(?:mp3|m4b|m4a)\b`)

// looksLikeFileName reports a name with no spaces whose words are joined by
// dashes or underscores ("Listening-to-Arcane-Kingdom", "My_Vampire_System"),
// or one that carries a download site's marker ("...-Scribd").
func looksLikeFileName(name string) bool {
	n := strings.TrimSpace(name)
	if fileNameMarkers.MatchString(n) {
		return true
	}
	if strings.ContainsAny(n, " \t") {
		return false
	}
	return strings.Count(n, "-")+strings.Count(n, "_") >= 2
}

// seriesBaseIsMemberTitle reports whether base is the title of one of books,
// ignoring case and punctuation.
func seriesBaseIsMemberTitle(base string, books []database.BookCore) bool {
	fb := foldTitle(base)
	if fb == "" {
		return false
	}
	for _, b := range books {
		if foldTitle(b.Title) == fb {
			return true
		}
	}
	return false
}

// seriesMemberMaxSec is the longest runtime one book is taken to have. The
// longest single audiobooks run a little over 60 hours; a row past this is a
// collection or a folder of several books.
const seriesMemberMaxSec = 72 * 3600

// seriesMemberIsNotOneBook reports a member row that is not one book: one
// longer than seriesMemberMaxSec, or one whose title is its author's name (a
// folder named after the author, filed as a book).
func seriesMemberIsNotOneBook(books []database.BookCore, author string) bool {
	fa := foldTitle(author)
	for _, b := range books {
		if b.Duration != nil && *b.Duration > seriesMemberMaxSec {
			return true
		}
		if fa != "" && foldTitle(b.Title) == fa {
			return true
		}
	}
	return false
}

// foldTitle lowercases s and keeps letters and digits, one space between words.
func foldTitle(s string) string {
	return strings.Join(strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}), " ")
}

// mergeSeriesGroupHelper moves all books from each series in mergeIDs to keepID,
// then deletes the now-empty series. Named with "Helper" suffix to avoid
// collision with the duplicates handler MergeSeriesGroup.
//
// refCounts is the UNFILTERED seriesID -> book-count map (database.SeriesRefCounts),
// read ONCE by the caller before the merge pass -- see the comment on it at the
// executeSeriesNormalizeCore call site for why a once-read map stays a valid
// upper bound across this pass. It is required, not optional: this is the third
// series-merge path (after dedup.MergeSeries and executeSeriesPrune's phase 1,
// both fixed under #2908) and, without it, has NO way to see that a series whose
// members are all TRASHED still needs to survive. Both series getters
// (GetBooksBySeriesIDCore and GetBooksBySeriesIDAllVersions) skip soft-deleted
// books, so such a series enumerates EMPTY below, repoints nothing, and used to
// be deleted unconditionally -- stranding every trashed row on a series ID that
// no longer resolves. See SERIES-NORMALIZE-TRASHED-GAP in TODO.md.
//
// Returns (merged, refused, err), matching csMergeSeriesGroup's shape:
// merged is the number of series rows actually deleted, refused the number kept
// back by the reference guard. The caller needs both -- a refusal is not an
// error (books that WERE repointed stay repointed, which is strictly an
// improvement) but it is also not a completed merge, and reporting it as one is
// how the refusal becomes invisible.
//
// Every OTHER failure mode here still returns a hard error immediately, exactly
// as before this guard was added: a failed listing, a failed hydration, an
// unhydratable (nil) book, or a failed write. This function is fail-CLOSED on
// everything it can see; the new guard only extends that to what it could not.
//
// members is the caller's hoisted AllVersions membership map
// (database.SeriesMembershipAllVersions), read once per pass instead of once
// per merged-away series (SERIES-MERGE-PERSERIES-SCAN-COST). Every successful
// repoint is recorded with members.Move, so if action N's keeper were later the
// fromID of action M its entry would include what N moved in -- the stale-LOW
// read that would otherwise repoint too little and then delete.
func mergeSeriesGroupHelper(store maintenanceStore, keepID int, mergeIDs []int, refCounts map[int]int, members database.SeriesBooksMap) (merged, refused int, err error) {
	for _, fromID := range mergeIDs {
		// AllVersions, not the Core listing getter: this loop repoints every row
		// it is handed. A non-primary version the listing getter hides is never
		// repointed and would be left holding a series that no longer exists.
		books := members[fromID]

		// moved counts rows actually reassigned by THIS iteration. It is the
		// subtrahend of the reference guard below and must never be len(books):
		// that is what was ATTEMPTED, not what succeeded.
		moved := 0
		for _, book := range books {
			// ModifyBook writes SeriesID alone, on the row as it is under the
			// write lock, so a column another writer committed in the meantime
			// is not reverted. It is also the existence check: (nil, nil) is a
			// row the listing named that the store cannot hydrate.
			written, uerr := store.ModifyBook(book.ID, func(b *database.Book) error {
				if b.SeriesID != nil && *b.SeriesID == keepID {
					return database.ErrSkipBookWrite
				}
				b.SeriesID = &keepID
				return nil
			})
			if uerr != nil {
				return merged, refused, fmt.Errorf("ModifyBook(%s): %w", book.ID, uerr)
			}
			if written == nil {
				// Not a skippable row. DeleteSeries(fromID) below must not fire
				// while this book still points at fromID. The error branch above
				// already returns; this was the one way through, and it was
				// silent (pinned by
				// TestMergeSeriesGroupHelper_DoesNotDeleteWhenABookDoesNotResolve).
				return merged, refused, fmt.Errorf("book %s is listed under series %d but does not resolve; "+
					"refusing to delete series %d, which would strand it", book.ID, fromID, fromID)
			}
			members.Move(book.ID, fromID, &keepID)
			moved++
		}

		// The unfiltered reference guard, kept SEPARATE from the error returns
		// above on purpose: those cover rows this loop was handed and could not
		// write; this covers rows it was never handed at all. Reaching a
		// positive stranded count here means the unfiltered counter sees more
		// references than GetBooksBySeriesIDAllVersions returned -- a TRASHED
		// row (both series getters skip soft-deleted books, and a trashed row
		// cannot be repointed) or a row the memdb counts and Pebble can no
		// longer hydrate.
		//
		// Only the row removal is refused. The books that WERE repointed above
		// stay repointed: that is strictly an improvement and rolling it back
		// would re-strand them. A surviving series row is visible and
		// re-cleanable; a deleted one is not.
		if stranded := refCounts[fromID] - moved; stranded > 0 {
			refused++
			continue
		}

		if derr := store.DeleteSeries(fromID); errors.Is(derr, database.ErrSeriesReferenced) {
			// A book joined the series after the count: kept, as a stranded one is.
			refused++
			continue
		} else if derr != nil {
			return merged, refused, fmt.Errorf("DeleteSeries(%d): %w", fromID, derr)
		}
		merged++
	}

	return merged, refused, nil
}

// executeSeriesNormalizeCore renames and merges contaminated series, enqueues
// write-back for affected books, and returns the affected book IDs for the
// caller to run organize on.
// maintenanceStore is used because mergeSeriesGroupHelper requires it.
// operationID keys the series_rename change rows the rename pass journals, so
// POST /operations/:id/revert can rename each series back; "" records none.
//
// priorPositions and planned make the pass resumable (dedup.series-normalize's
// checkpoint). planned, when set, is called once with the worklist and the
// positions this pass is about to strip, AFTER they are collected and BEFORE the
// first rename commits: once a rename lands, a later run computes no action for
// that series, so the worklist and the stripped numbers exist nowhere else.
// priorPositions are the positions an interrupted earlier attempt recorded for
// series it may already have renamed; they join this pass's own (this pass's
// win, the keys are book ids) so the third pass still writes them.
func executeSeriesNormalizeCore(
	ctx context.Context,
	store maintenanceStore,
	operationID string,
	priorPositions map[string]int,
	planned func(bookIDs []string, positions map[string]int),
) (affectedBookIDs []string, err error) {
	// Fatal, and deliberately so. An empty action list means "nothing needs
	// normalizing"; a failed listing means "nothing was examined". Continuing past
	// this would organize zero books and report success on a library nobody looked
	// at.
	actions, err := computeSeriesNormalizeActions(store)
	if err != nil {
		return nil, fmt.Errorf("series normalize: %w", err)
	}

	var errs []string

	// Collect affected book IDs BEFORE renaming/merging.
	//
	// Core, NOT AllVersions — deliberately, and this is the one getter in this
	// file that must stay filtered.
	//
	// affectedBookIDs is not a record of what was repointed. It is the worklist
	// the caller hands to ReOrganizeInPlace (duplicates_ops.go) and to the tag
	// write-back, i.e. it decides which FILES get moved and rewritten. The
	// organizer deliberately never organizes a non-primary version while a
	// primary exists in its version group (organizer/service.go:640), and
	// duplicates_ops.go calls ReOrganizeInPlace directly, bypassing that filter.
	// Widening this list therefore does not "keep the row and its file in sync"
	// — it overrides an explicit organize policy from the outside.
	//
	// It would also collide. The default folder/file patterns
	// (config/naming_patterns.go) carry no codec/quality/edition variable, so a
	// primary and its alternate rip compute the SAME target path; whichever the
	// stable series ordering happens to emit first would claim it and the other
	// would be refused. mergeSeriesGroupHelper repointing a non-primary version
	// is correct and necessary — moving its file is a separate question with a
	// different, already-settled answer.
	//
	// Residual, recorded rather than fixed here: a repointed non-primary version
	// keeps stale series tags, because nothing adds it to any write-back list.
	// Splitting this into an organize list (Core) and a write-back list
	// (AllVersions) is the real fix and would start writing tags to files this
	// op has never touched — a production-data decision, not a bug fix. Filed as
	// SERIES-NORMALIZE-WRITEBACK-SPLIT in todo.d.
	seen := make(map[string]bool)
	// positionByBook records the number this pass is about to DELETE from each
	// series name, keyed by the book it belongs to.
	//
	// 🔑 This map is the whole reason the pass is not data loss. Renaming
	// "Discworld 05" to "Discworld" without recording the 5 anywhere destroys
	// the only statement of where that book sits in its series -- and the old
	// code did exactly that: it computed NewPosition, serialized it into the
	// dry-run preview, and then threw it away on apply. A book belongs to one
	// series, so the keys are disjoint and first-wins is not a real tie.
	positionByBook := make(map[string]int)
	for _, a := range actions {
		if a.Action == "flag" {
			continue
		}
		books, bErr := store.GetBooksBySeriesIDCore(a.SeriesID)
		if bErr != nil {
			// Not skippable: these books are about to be renamed or merged, and
			// dropping them here means their files are never reorganized and
			// their tags never refreshed, with nothing to retry from.
			errs = append(errs, fmt.Sprintf(
				"GetBooksBySeriesIDCore(%d): %v — its books will be renamed/merged but NOT "+
					"reorganized or retagged; files will be left under the old series path",
				a.SeriesID, bErr))
			continue
		}
		for _, b := range books {
			if !seen[b.ID] {
				seen[b.ID] = true
				affectedBookIDs = append(affectedBookIDs, b.ID)
			}
		}
	}

	// Collect the positions from ALL VERSIONS, in a loop of its own.
	//
	// 🔑 This deliberately does NOT reuse the Core listing above. The two loops
	// answer different questions and the interface says so: "Display may filter;
	// anything that WRITES must not." affectedBookIDs is the organize/write-back
	// worklist and stays filtered for the reasons its comment gives. This is a
	// data-preservation concern: a rename or merge de-numbers the series row that
	// EVERY version points at, primary or not, so a non-primary version left out
	// here has the number deleted from its name and recorded nowhere -- which is
	// the exact loss this pass exists to prevent.
	//
	// Membership is read ONCE for every positioned series
	// (SERIES-MEMBERSHIP-RESIDUAL-LOOPS): a per-action AllVersions call is a
	// full "book:" Pebble scan once the memdb is tainted. No Move is needed:
	// this loop runs before the rename and merge passes, so nothing has moved
	// yet. The map is not reused after them either; the merge pass loads its
	// own (mergeMembers) under its own fail-closed contract.
	//
	// Fails CLOSED, and before any write. The old per-action read logged the
	// failure and renamed the series anyway, deleting a position it had not
	// recorded, which is the loss this pass exists to prevent. With no
	// membership, nothing is renamed.
	type positioned struct {
		seriesID int
		pos      int
	}
	var positionedActions []positioned
	for _, a := range actions {
		if a.Action == "flag" || a.NewPosition == "" {
			continue
		}
		pos, cErr := strconv.Atoi(a.NewPosition)
		if cErr != nil || pos <= 0 {
			continue
		}
		positionedActions = append(positionedActions, positioned{seriesID: a.SeriesID, pos: pos})
	}
	positionIDs := make([]int, len(positionedActions))
	for i, pa := range positionedActions {
		positionIDs[i] = pa.seriesID
	}
	positionMembers, pmErr := database.SeriesMembershipAllVersions(store, positionIDs)
	if pmErr != nil {
		// nil, not affectedBookIDs: nothing was renamed or merged, so there is
		// nothing for the caller to re-organize or write back.
		return nil, fmt.Errorf("series normalize: refusing to rename or merge without "+
			"series membership, so no series position is lost unrecorded: %w", pmErr)
	}
	for _, pa := range positionedActions {
		pos := pa.pos
		for _, b := range positionMembers[pa.seriesID] {
			if _, dup := positionByBook[b.ID]; !dup {
				positionByBook[b.ID] = pos
			}
		}
	}

	for id, pos := range priorPositions {
		if _, dup := positionByBook[id]; !dup {
			positionByBook[id] = pos
		}
	}
	if planned != nil {
		planned(affectedBookIDs, positionByBook)
	}

	// First pass: rename.
	for _, a := range actions {
		if a.Action != "rename" {
			continue
		}
		if ctx.Err() != nil {
			return affectedBookIDs, ctx.Err()
		}
		if rErr := store.UpdateSeriesName(a.SeriesID, a.NewName); rErr != nil {
			errs = append(errs, fmt.Sprintf("UpdateSeriesName(%d, %q): %v", a.SeriesID, a.NewName, rErr))
			continue
		}
		// The same series-scoped row dedup.MergeSeries writes, so the revert
		// can rename the series back (undo.CheckRestoreReferent, then
		// RenameSeriesIf). A failed write is reported: the rename stands, but
		// it can no longer be undone.
		if operationID != "" {
			seriesID := a.SeriesID
			if cErr := database.RecordOperationChange(store, &database.OperationChange{
				OperationID: operationID,
				ChangeType:  undo.ChangeTypeSeriesRename,
				FieldName:   "series_name",
				SeriesID:    &seriesID,
				OldValue:    a.OldName,
				NewValue:    a.NewName,
			}); cErr != nil {
				errs = append(errs, fmt.Sprintf("record series_rename for series %d (%q -> %q): %v -- the rename stands but cannot be undone",
					a.SeriesID, a.OldName, a.NewName, cErr))
			}
		}
	}

	// Second pass: merge.
	//
	// UNFILTERED reference counts, read ONCE before the merge pass -- required
	// by mergeSeriesGroupHelper's guard against SERIES-NORMALIZE-TRASHED-GAP
	// (TODO.md). A once-read map stays a valid upper bound across this whole
	// pass: computeSeriesNormalizeActions assigns each series ID exactly one
	// action (each series row is visited once in its `for _, s := range
	// allSeries` loop), and canonical[key] is fixed the first time a
	// normalized name is seen, so a series that is ever a MergeTargetID (a
	// merge keeper) was NEVER ALSO the SeriesID of a merge_into action (a
	// series being merged away) in this same run -- there is no chain where a
	// merge target here is itself folded into something else later in this
	// pass. Each fromID below is therefore processed exactly once, and books
	// only ever move AWAY from it, so refCounts[fromID] can only be a stale-HIGH
	// upper bound relative to what this pass has moved -- which refuses,
	// never permits, exactly like phase 1's identical guard above.
	//
	// Fails CLOSED: if the store cannot answer the unfiltered question, the
	// merge pass is skipped entirely (renames and position writes already
	// performed above are NOT rolled back) rather than falling back to a
	// filtered count, which would delete rows while reporting success.
	seriesRefCounts, refCountErr := database.SeriesRefCounts(store)
	// Membership of every series this pass merges away, hoisted once
	// (SERIES-MERGE-PERSERIES-SCAN-COST). Keepers are included so the map
	// stays coherent if one is ever also a fromID; see mergeSeriesGroupHelper.
	// Fails CLOSED exactly like the ref counts: no map, no merge pass.
	var mergeMembers database.SeriesBooksMap
	var memberErr error
	if refCountErr == nil {
		var ids []int
		for _, a := range actions {
			if a.Action == "merge_into" && a.MergeTargetID != nil {
				ids = append(ids, a.SeriesID, *a.MergeTargetID)
			}
		}
		mergeMembers, memberErr = database.SeriesMembershipAllVersions(store, ids)
	}
	if refCountErr != nil {
		errs = append(errs, fmt.Sprintf(
			"series normalize refusing to merge without unfiltered reference counts: %v", refCountErr))
	} else if memberErr != nil {
		errs = append(errs, fmt.Sprintf(
			"series normalize refusing to merge without series membership: %v", memberErr))
	} else {
		for _, a := range actions {
			if a.Action != "merge_into" || a.MergeTargetID == nil {
				continue
			}
			if ctx.Err() != nil {
				return affectedBookIDs, ctx.Err()
			}
			_, refused, mErr := mergeSeriesGroupHelper(store, *a.MergeTargetID, []int{a.SeriesID}, seriesRefCounts, mergeMembers)
			if mErr != nil {
				errs = append(errs, fmt.Sprintf("mergeSeriesGroupHelper(keep=%d, merge=%d): %v", *a.MergeTargetID, a.SeriesID, mErr))
			}
			if refused > 0 {
				// A REFUSAL, not an error -- the books that could be repointed
				// already were. Reported anyway: a group in which the merge was
				// refused is not a completed merge, and reporting it as one is
				// how the refusal becomes invisible.
				errs = append(errs, fmt.Sprintf(
					"series %d could not be merged into %d: the unfiltered reference count still shows "+
						"book(s) pointing at it that neither series getter can see (trashed rows); the "+
						"series row was left in place to avoid stranding them", a.SeriesID, *a.MergeTargetID))
			}
		}
	}

	// Third pass: move the stripped number into the book's series_sequence.
	//
	// Ordering is load-bearing. This runs AFTER the rename and merge passes and
	// re-reads every row, because mergeSeriesGroupHelper WRITES book rows
	// (it repoints SeriesID). A sequence written before it, from a row read
	// before it, would be clobbered by that full-column replacement.
	if pErr := writeStrippedSeriesPositions(ctx, store, positionByBook); pErr != nil {
		errs = append(errs, pErr.Error())
	}

	if len(errs) > 0 {
		return affectedBookIDs, fmt.Errorf("series normalize errors: %s", strings.Join(errs, "; "))
	}
	return affectedBookIDs, nil
}

// writeStrippedSeriesPositions records, on each book, the position that the
// normalize pass removed from its series NAME -- but only where the book has no
// sequence of its own yet.
//
// An existing non-zero sequence is never overwritten. It came from the file's
// own tags or from a metadata provider's dedicated field, both of which know
// more than a number recovered from the tail of a string.
//
// Concurrency: one DB read + at most one write per affected book, over a
// collection that is library-scale on a full run (7,814 contaminated series rows
// in production), so it is a bounded worker pool per CLAUDE.md rather than a
// plain range loop. The partition is disjoint BY CONSTRUCTION -- map keys are
// book IDs, so no two workers can ever touch the same row -- which is what makes
// it safe to parallelise a full-column-replacement write.
// The write goes through database.ApplyRespectingLocks (#3054): series_name and
// series_position are both user-lockable, and this pass rewrites exactly those
// two. A user who locked series_position by hand is the "when we find one I'll
// manually override" case the owner described, so the normalizer must not
// overwrite it. ApplyRespectingLocks reports which columns it refused, and each
// refusal is logged rather than swallowed.
func writeStrippedSeriesPositions(
	ctx context.Context,
	store maintenanceStore,
	positionByBook map[string]int,
) error {
	if len(positionByBook) == 0 {
		return nil
	}

	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(runtime.NumCPU())

	var mu sync.Mutex
	var errs []string
	note := func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		// Capped so one systematically broken store cannot build a
		// multi-megabyte error string out of every book in the library.
		if len(errs) < 20 {
			errs = append(errs, fmt.Sprintf(format, args...))
		}
	}

	for bookID, pos := range positionByBook {
		g.Go(func() error {
			if gctx.Err() != nil {
				return gctx.Err()
			}
			// ModifyBook: the already-set check, the lock check and the write
			// all see the row as it is under the write lock, and only
			// SeriesSequence is written, so a column another writer committed
			// in the meantime is not reverted. The row is the full Pebble row,
			// not the Core projection, so nothing the projection drops is lost.
			p := pos
			var refused []string
			alreadySet := false
			book, err := store.ModifyBook(bookID, func(b *database.Book) error {
				if b.SeriesSequence != nil && *b.SeriesSequence > 0 {
					alreadySet = true
					return database.ErrSkipBookWrite // Already has one; never overwrite it.
				}
				var lockErr error
				refused, lockErr = database.ApplyRespectingLocks(store, b, func(b *database.Book) {
					b.SeriesSequence = &p
				})
				if lockErr != nil {
					return fmt.Errorf("LoadFieldLocks: %w", lockErr)
				}
				if len(refused) > 0 {
					return database.ErrSkipBookWrite
				}
				return nil
			})
			if err != nil {
				note("ModifyBook(%s): %v -- the position %d stripped from its series name was NOT recorded", bookID, err, pos)
				return nil
			}
			if book == nil {
				note("ModifyBook(%s): no such book -- the position %d stripped from its series name was NOT recorded", bookID, pos)
				return nil
			}
			if alreadySet {
				return nil
			}
			if len(refused) > 0 {
				// Not an error: the user locked it deliberately. Logged so the
				// number is not simply gone without explanation.
				logger.InfoCtx(gctx, "series normalize: declined to record a stripped position on a locked field",
					"book_id", bookID, "series_sequence", pos, "locked_fields", strings.Join(refused, ","))
				return nil
			}
			// A silent rewrite of user-visible data is the pattern this repo keeps
			// getting burned by, so the move is logged per book.
			logger.InfoCtx(gctx, "series normalize: recorded the position stripped from the series name",
				"book_id", bookID, "series_sequence", pos)
			return nil
		})
	}

	if err := g.Wait(); err != nil {
		return fmt.Errorf("series position write-back canceled: %w", err)
	}
	if len(errs) > 0 {
		return fmt.Errorf("series position write-back: %s", strings.Join(errs, "; "))
	}
	return nil
}
