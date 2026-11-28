// file: internal/server/books_t7_catalog.go
// version: 1.1.0
// guid: 19f84de0-7c47-478d-a7da-459911477a6f
// last-edited: 2026-11-28

package server

// Group B of the t7 host adapter (see books_t7_adapter.go): the methods that
// only the kinds below reach, by kind file. Group B owns these files and the
// kinds in them (their Effects declarations, their head* shells and their
// cells); group A owns the rest, and no HEAD file belongs to both.
//
//	batch_apply_op.go                  metadata.batch-apply-cached
//	batch_apply_refusal_reset_op.go    metadata.batch-apply-refusals-reset
//	bulk_apply_preview.go              metadata.bulk-apply-preview
//	catalog_coverage_op.go             catalog.coverage-report
//	catalog_harvest_op.go              catalog.harvest-authors
//	collection_refresh_op.go           collections.refresh-relative-dynamic
//	duplicates_ops.go                  dedup.author-scan, dedup.book-combine, dedup.book-merge, dedup.book-scan, dedup.series-dedup, dedup.series-merge, dedup.series-normalize, dedup.series-prune, dedup.series-scan
//	entities_ops.go                    entities.author-merge, entities.resolve-production-author
//	identification_advance_op.go       identification.advance
//	metadata_candidate_op.go           metadata.candidate-fetch
//	metadata_ops.go                    library.bulk-metadata-fetch
//
// A method that a kind of each group reaches is in books_t7_adapter.go. Every
// method here returns a refusal that names it (ErrKindNotBuilt) until its group
// builds it, and the door leaves out every kind that reaches one.

import (
	"context"
	"maps"
	"slices"
	"strconv"
	"sync"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/writer"
	"github.com/falkcorp/audiobook-organizer/internal/catalog"
	"github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/identification"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/maintenance/resources"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
	"github.com/falkcorp/audiobook-organizer/internal/metabatch"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/operations"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
	"github.com/falkcorp/mediacore/tasks"
	"golang.org/x/time/rate"
)

func (a *booksT7Store) CachedQueryMatchesIdentity(_ *metafetch.MetadataCandidateCache, _ *database.Book, _ []string, _ string) bool {
	booksT7Entered("CachedQueryMatchesIdentity")
	return false
}

func (a *booksT7Store) CatalogCoverageReady() error {
	return booksT7NotBuilt("CatalogCoverageReady")
}

func (a *booksT7Store) CatalogReady() error {
	return booksT7NotBuilt("CatalogReady")
}

func (a *booksT7Store) CatalogScope(_ context.Context) ([]catalog.ScopeAuthor, catalog.ScopeCensus, error) {
	return nil, catalog.ScopeCensus{}, booksT7NotBuilt("CatalogScope")
}

func (a *booksT7Store) CountAuthorNameBlocks() (int, error) {
	return 0, booksT7NotBuilt("CountAuthorNameBlocks")
}

// FilterReviewedAuthorGroups is HEAD's headDedupScan.FilterReviewedAuthorGroups
// (Server.filterReviewedAuthorGroups): it leaves a group alone when the server
// has no AI scan store, as HEAD does.
func (a *booksT7Store) FilterReviewedAuthorGroups(groups []dedup.AuthorDedupGroup) []dedup.AuthorDedupGroup {
	return a.a.s.filterReviewedAuthorGroups(groups)
}

// GetAllAuthorBookCounts reads the store's count of books for each author, as
// HEAD's headDedupScan does.
func (a *booksT7Store) GetAllAuthorBookCounts() (map[int]int, error) {
	if err := a.a.need("GetAllAuthorBookCounts", "store"); err != nil {
		return nil, err
	}
	return a.a.s.store.GetAllAuthorBookCounts()
}

func (a *booksT7Store) GetBookFiles(_ string) ([]database.BookFile, error) {
	return nil, booksT7NotBuilt("GetBookFiles")
}

func (a *booksT7Store) GetCachedCandidates(_ string) (*metafetch.MetadataCandidateCache, bool, error) {
	return nil, false, booksT7NotBuilt("GetCachedCandidates")
}

func (a *booksT7Store) GetOperationResults(_ string) ([]database.OperationResult, error) {
	return nil, booksT7NotBuilt("GetOperationResults")
}

func (a *booksT7Store) GetRaw(_ string) ([]byte, error) {
	return nil, booksT7NotBuilt("GetRaw")
}

// GetUserPreference is the store's preference read, as HEAD's headDedupScan does
// (the book scan reads its dismissed groups through it).
func (a *booksT7Store) GetUserPreference(key string) (*database.UserPreference, error) {
	if err := a.a.need("GetUserPreference", "store"); err != nil {
		return nil, err
	}
	return a.a.s.store.GetUserPreference(key)
}

func (a *booksT7Store) HasAuthorKey(_ string) (bool, error) {
	return false, booksT7NotBuilt("HasAuthorKey")
}

func (a *booksT7Store) IdentBookIDs(_ []database.IdentState) (map[string]struct{}, error) {
	return nil, booksT7NotBuilt("IdentBookIDs")
}

func (a *booksT7Store) IdentDirtySource() (identification.Source, error) {
	return nil, booksT7NotBuilt("IdentDirtySource")
}

func (a *booksT7Store) ListCachedSummaries(_ context.Context) ([]metafetch.MetadataCacheSummary, error) {
	return nil, booksT7NotBuilt("ListCachedSummaries")
}

func (a *booksT7Store) LiveBookPathsUnderDir(_ string) (map[string]string, error) {
	return nil, booksT7NotBuilt("LiveBookPathsUnderDir")
}

// NewFolderMemo is HEAD's headCandidateFetch.NewFolderMemo: one memo per run
// over the server's store. With no store it returns nil, which the fetch's
// resolver treats as no memo (a stub would have refused; the door never builds
// the kind without a store).
func (a *booksT7Store) NewFolderMemo() *metabatch.FolderMemo {
	if a.a.need("NewFolderMemo", "store") != nil {
		return nil
	}
	return a.a.s.newFolderMemo(a.a.s.store)
}

func (a *booksT7Store) NewHarvester(_ catalogHarvestOpen) *catalog.Harvester {
	booksT7Entered("NewHarvester")
	return nil
}

func (a *booksT7Store) OpActor(_ string) (opActorIdentity, error) {
	return opActorIdentity{}, booksT7NotBuilt("OpActor")
}

func (a *booksT7Store) PreviewMetadataCandidateWithOptions(_ string, _ metafetch.MetadataCandidate, _ bool, _ metafetch.ApplyOptions) (*metafetch.ApplyPreview, error) {
	return nil, booksT7NotBuilt("PreviewMetadataCandidateWithOptions")
}

// PreviewRefreshRelativeDynamic is the collection handler's refresh with dryRun
// true: it evaluates and counts, and stores nothing (HEAD's
// headCollectionRefresh.PreviewRefreshRelativeDynamic).
func (a *booksT7Store) PreviewRefreshRelativeDynamic(ctx context.Context, progress func(done int, total int)) (handlers.RelativeRefreshResult, error) {
	if err := a.a.need("PreviewRefreshRelativeDynamic", "store"); err != nil {
		return handlers.RelativeRefreshResult{}, err
	}
	return a.a.s.collectionHandler().RefreshRelativeDynamic(ctx, true, progress)
}

// PreviewSeriesDedup is HEAD's headDedupOps.PreviewSeriesDedup: dedup.DedupSeries
// with dry_run true, which acquires no stand-down and writes and journals nothing.
func (a *booksT7Store) PreviewSeriesDedup(ctx context.Context, opID string, progress dedup.ProgressReporter) (dedup.SeriesDedupResult, error) {
	if err := a.a.need("PreviewSeriesDedup", "store"); err != nil {
		return dedup.SeriesDedupResult{}, err
	}
	return dedup.DedupSeries(ctx, a.a.s.store, opID, a.a.s, progress, true)
}

func (a *booksT7Store) Ready() bool {
	booksT7Entered("Ready")
	return false
}

func (a *booksT7Store) ResolveFilter(_ context.Context, _ operations.FilterSpec, _ string) ([]string, error) {
	return nil, booksT7NotBuilt("ResolveFilter")
}

// ScanBookDuplicates is dedup.ScanBookDuplicates over the store, as HEAD's
// headDedupScan: it reads the library and reports groups.
func (a *booksT7Store) ScanBookDuplicates(ctx context.Context, dismissed map[string]bool, progress dedup.ProgressReporter) (dedup.BookScanResult, error) {
	if err := a.a.need("ScanBookDuplicates", "store"); err != nil {
		return dedup.BookScanResult{}, err
	}
	return dedup.ScanBookDuplicates(ctx, a.a.s.store, dismissed, progress)
}

func (a *booksT7Store) ScanPrefix(_ string) ([]database.KVPair, error) {
	return nil, booksT7NotBuilt("ScanPrefix")
}

func (a *booksT7Store) ScanPrefixPage(_ string, _ string, _ int) (pairs []database.KVPair, next string, err error) {
	return nil, "", booksT7NotBuilt("ScanPrefixPage")
}

// ScanSeriesDuplicates is dedup.ScanSeriesDuplicates over the store, as HEAD's
// headDedupScan.
func (a *booksT7Store) ScanSeriesDuplicates(ctx context.Context, progress dedup.ProgressReporter) (dedup.SeriesScanResult, error) {
	if err := a.a.need("ScanSeriesDuplicates", "store"); err != nil {
		return dedup.SeriesScanResult{}, err
	}
	return dedup.ScanSeriesDuplicates(ctx, a.a.s.store, progress)
}

// SelectUnfetched resolves an Unfetched run's books, leaving out books another
// candidate fetch is already fetching, as HEAD's headCandidateFetch does.
//
// DEAD UNDER THE FLIP (candidate-results build): the in-flight guard comes from
// metabatch.ActiveCandidateFetchBookIDs (metabatch/fetch_ops_index.go:228-251), which
// reads opv2 rows, and M4 deletes those rows under the tasks flip, so the guard is
// silently EMPTY there and two fetch runs could select the same books. Core's RunView
// carries no Params, so the queued book lists cannot come from tasks.Client either;
// the fix is a books-side row, part of the candidate-results build
// (.claude/notes/pc-tools/f518-candidate-results-design.md). candidate-fetch stays on
// HOLD, so this is not reachable from a built kind today; the skipped cell
// TestBooksT7Catalog_SelectUnfetchedGuardDeadUnderFlip names the gap.
func (a *booksT7Store) SelectUnfetched(ctx context.Context) (unfetchedSelection, error) {
	if err := a.a.need("SelectUnfetched", "store", "metadataFetchService", "opRegistry"); err != nil {
		return unfetchedSelection{}, err
	}
	return headCandidateFetch{s: a.a.s}.SelectUnfetched(ctx)
}

func (a *booksT7Store) ValidateCachedIdentityForBook(_ *metafetch.MetadataCandidateCache, _ *database.Book, _ []string) error {
	return booksT7NotBuilt("ValidateCachedIdentityForBook")
}

// ApplySeriesDedup is HEAD's headDedupOps.ApplySeriesDedup: dedup.DedupSeries with
// dry_run false (the books it repoints, the series it deletes, the journal rows of
// both), under the stand-down scan the run holds, as one gated write of the row of
// booksT7SeriesWrites.
func (a *booksT7Writer) ApplySeriesDedup(ctx context.Context, opID string, scan dedup.ScanStandDownController, progress dedup.ProgressReporter) (dedup.SeriesDedupResult, error) {
	if err := a.a.need("ApplySeriesDedup", "store"); err != nil {
		return dedup.SeriesDedupResult{}, err
	}
	return writer.Value(ctx, a.gate, "ApplySeriesDedup", writer.Ref(string(ops.ResSeries), ""), func() (dedup.SeriesDedupResult, error) {
		return dedup.DedupSeries(ctx, a.a.s.store, opID, scan, progress, false)
	})
}

func (a *booksT7Writer) AssignPublisher(_ string, _ string) error {
	return booksT7NotBuilt("AssignPublisher")
}

func (a *booksT7Writer) AssignResolvedAuthor(_ string, _ int, _ int) error {
	return booksT7NotBuilt("AssignResolvedAuthor")
}

func (a *booksT7Writer) AuthorMergeDone() {
	booksT7Entered("AuthorMergeDone")
}

func (a *booksT7Writer) AuthorsResolved() {
	booksT7Entered("AuthorsResolved")
}

// ClaimBook takes the per-book claim that serialises two candidate fetches of
// one book (HEAD's headCandidateFetch.ClaimBook). It is an in-memory claim, not a
// store write, so it is not gated.
func (a *booksT7Writer) ClaimBook(ctx context.Context, bookID string) (release func(), err error) {
	return a.a.s.candidateFetchClaims.claim(ctx, bookID)
}

func (a *booksT7Writer) CleanupMergeCandidates(_ []string) {
	booksT7Entered("CleanupMergeCandidates")
}

func (a *booksT7Writer) CombineBooks(_ context.Context, _ string, _ []string, _ string, _ *merge.CombineOverride) (*merge.CombineResult, error) {
	return nil, booksT7NotBuilt("CombineBooks")
}

func (a *booksT7Writer) CreateOperationResult(_ *database.OperationResult) error {
	return booksT7NotBuilt("CreateOperationResult")
}

func (a *booksT7Writer) DeleteRawBatch(_ []string) error {
	return booksT7NotBuilt("DeleteRawBatch")
}

func (a *booksT7Writer) EnqueueContinuation(_ context.Context, _ bulkMetadataFetchV2Params, _ opActorIdentity) (string, error) {
	return "", booksT7NotBuilt("EnqueueContinuation")
}

func (a *booksT7Writer) FetchAll(_ context.Context, _ string, _ operations.BulkMetadataFetchParams, _ operations.ProgressReporter) (incomplete bool, err error) {
	return false, booksT7NotBuilt("FetchAll")
}

func (a *booksT7Writer) FetchBookByTitle(_ context.Context, _ string) (*metafetch.FetchMetadataResponse, error) {
	return nil, booksT7NotBuilt("FetchBookByTitle")
}

// FetchCandidate is HEAD's fetchCandidateForBook: the search chain and the
// replacement of the book's candidate cache row, as one gated write of the row of
// booksT7FetchCandidateWrites. It reports a refusal as the book's error result,
// as the core records a failed book.
func (a *booksT7Writer) FetchCandidate(ctx context.Context, limiter *rate.Limiter, opID string, bookID string, force bool, googleCapped bool, memo *metabatch.FolderMemo, interactive bool) CandidateResult {
	if err := a.a.need("FetchCandidate", "store", "metadataFetchService"); err != nil {
		return CandidateResult{Book: CandidateBookInfo{ID: bookID}, Status: "error", Error: err.Error()}
	}
	res, err := writer.Value(ctx, a.gate, "FetchCandidate", writer.Ref(string(ops.ResMetadataCache), bookID), func() (CandidateResult, error) {
		return a.a.s.fetchCandidateForBook(ctx, a.a.s.metadataFetchService, a.a.s.store, limiter, opID, bookID, force, googleCapped, memo, interactive), nil
	})
	if err != nil {
		return CandidateResult{Book: CandidateBookInfo{ID: bookID}, Status: "error", Error: err.Error()}
	}
	return res
}

func (a *booksT7Writer) FetchForBookIDs(_ context.Context, _ string, _ []string, _ operations.BulkMetadataFetchParams, _ operations.ProgressReporter) (incomplete bool, err error) {
	return false, booksT7NotBuilt("FetchForBookIDs")
}

func (a *booksT7Writer) FinishHarvest(_ context.Context) {
	booksT7Entered("FinishHarvest")
}

// InvalidateSeriesCache drops the cached series list, as HEAD's
// headDedupOps.InvalidateSeriesCache does (Server.InvalidateSeriesCache, which
// tolerates a nil cache). It is an in-memory cache, not a store write, so it is
// not gated.
func (a *booksT7Writer) InvalidateSeriesCache() {
	a.a.s.InvalidateSeriesCache()
}

// MarkIdentDirty marks the book in the identification dirty set, best effort, as
// HEAD's headCandidateFetch does (database.MarkIdentDirtyBestEffort). It is one
// gated write of the ident:dirty: row; a refusal or an unset store is a mark that
// did not happen (false), which the safety net counts.
func (a *booksT7Writer) MarkIdentDirty(bookID string, reason string) bool {
	if a.a.need("MarkIdentDirty", "store") != nil {
		return false
	}
	marked, err := writer.Value(context.Background(), a.gate, "MarkIdentDirty", writer.Ref(string(ops.ResIndexes), bookID), func() (bool, error) {
		return database.MarkIdentDirtyBestEffort(a.a.s.store, bookID, reason), nil
	})
	return err == nil && marked
}

func (a *booksT7Writer) MergeAuthors(_ context.Context, _ string, _ authorMergeSpec, _ func() bool, _ func(done int, total int)) (authorMergeOutcome, bool) {
	booksT7Entered("MergeAuthors")
	return authorMergeOutcome{}, false
}

func (a *booksT7Writer) MergeBooks(_ string, _ string, _ []string) (*merge.Result, []SkippedMergeLoser, error) {
	return nil, nil, booksT7NotBuilt("MergeBooks")
}

// MergeSeries is HEAD's headDedupOps.MergeSeries: dedup.MergeSeries (the optional
// rename of the kept series, the books it repoints, the series it deletes, the
// authors it re-links and the journal rows of each), with the stand-down scan in
// opts, as one gated write of the row of booksT7SeriesMergeWrites.
func (a *booksT7Writer) MergeSeries(ctx context.Context, opID string, keepID int, mergeIDs []int, customName string, progress dedup.ProgressReporter, opts dedup.MergeSeriesOptions) (dedup.SeriesMergeResult, error) {
	if err := a.a.need("MergeSeries", "store"); err != nil {
		return dedup.SeriesMergeResult{}, err
	}
	return writer.Value(ctx, a.gate, "MergeSeries", writer.Ref(string(ops.ResSeries), strconv.Itoa(keepID)), func() (dedup.SeriesMergeResult, error) {
		return dedup.MergeSeries(ctx, a.a.s.store, opID, keepID, mergeIDs, customName, progress, opts)
	})
}

// NormalizeSeries is HEAD's executeSeriesNormalizeCore: the rename and merge of
// contaminated series, journaled under opID, as one gated write of the row of
// booksT7SeriesWrites.
func (a *booksT7Writer) NormalizeSeries(ctx context.Context, opID string) ([]string, error) {
	if err := a.a.need("NormalizeSeries", "store"); err != nil {
		return nil, err
	}
	return writer.Value(ctx, a.gate, "NormalizeSeries", writer.Ref(string(ops.ResSeries), ""), func() ([]string, error) {
		return executeSeriesNormalizeCore(ctx, a.a.s.store, opID)
	})
}

func (a *booksT7Writer) OpenAdvance(_ identification.Source, _ string, _ func(identification.Summary)) (identification.Advance, error) {
	return identification.Advance{}, booksT7NotBuilt("OpenAdvance")
}

func (a *booksT7Writer) OpenBatchApply(_ context.Context) (batchApplyRun, error) {
	return nil, booksT7NotBuilt("OpenBatchApply")
}

// OrganizeBook is HEAD's headSeriesNormalize.OrganizeBook: the in-place re-organize
// of one book, recorded under opID so the move can be undone, as one gated write
// of the row of booksT7OrganizeBookWrites.
func (a *booksT7Writer) OrganizeBook(book *database.Book, opID string) error {
	if err := a.a.need("OrganizeBook", "store", "organizeService"); err != nil {
		return err
	}
	id := ""
	if book != nil {
		id = book.ID
	}
	return a.gate.Err(context.Background(), "OrganizeBook", writer.Ref(string(ops.ResBooks), id), func() error {
		log := logger.NewWithActivityLog("series-normalize", a.a.s.store)
		_, err := a.a.s.organizeService.ReOrganizeInPlaceRecorded(book, opID, log)
		return err
	})
}

// PruneSeries is HEAD's executeSeriesPrune: the merge of duplicate series and the
// deletion of orphans, journaled under opID, as one gated write of the row of
// booksT7SeriesWrites. executeSeriesPrune drops the cached series list itself
// when it changed anything.
func (a *booksT7Writer) PruneSeries(ctx context.Context, opID string, progress operations.ProgressReporter) error {
	if err := a.a.need("PruneSeries", "store"); err != nil {
		return err
	}
	return a.gate.Err(ctx, "PruneSeries", writer.Ref(string(ops.ResSeries), ""), func() error {
		return a.a.s.executeSeriesPrune(ctx, a.a.s.store, progress, opID)
	})
}

func (a *booksT7Writer) Ready() error {
	return booksT7NotBuilt("Ready")
}

// RefreshRelativeDynamic is the collection handler's refresh with dryRun false:
// it stores a changed member list for each relative-date dynamic collection
// (HEAD's headCollectionRefresh.RefreshRelativeDynamic), as one gated write of the
// collections row.
func (a *booksT7Writer) RefreshRelativeDynamic(ctx context.Context, progress func(done int, total int)) (handlers.RelativeRefreshResult, error) {
	if err := a.a.need("RefreshRelativeDynamic", "store"); err != nil {
		return handlers.RelativeRefreshResult{}, err
	}
	return writer.Value(ctx, a.gate, "RefreshRelativeDynamic", writer.Ref(string(ops.ResCollections), ""), func() (handlers.RelativeRefreshResult, error) {
		return a.a.s.collectionHandler().RefreshRelativeDynamic(ctx, false, progress)
	})
}

func (a *booksT7Writer) RunHarvest(_ context.Context, _ *catalog.Harvester, _ []catalog.ScopeAuthor, _ func() error) (*catalog.Tally, error) {
	return nil, booksT7NotBuilt("RunHarvest")
}

// The rows of group B's gated writer methods. Each is the union of the shared
// table's rows (resources.Table, and writer.MetafetchApplyRows for the metafetch
// apply's own writes) of the store writes the method's HEAD body can make, traced
// by the static walk of t7_call_map_head_targets.txt, with where it found each.
// TestBooksT7CatalogRows_Resolve fails when a name here has no row.

// booksT7SeriesWrites are the store writes of PruneSeries and NormalizeSeries
// (executeSeriesPrune, executeSeriesNormalizeCore). The ledger rows are opchange:,
// which is not a retired family.
var booksT7SeriesWrites = []string{
	"CreateOperationChange", // books/store/change_type_class.go:208
	"DeleteSeries",          // dedup/series_prune_core.go:359, server/duplicates_helpers.go:651
	"ModifyBook",            // dedup/series_prune_core.go:312, server/duplicates_helpers.go:974
	"RecordOperationChange", // server/duplicates_helpers.go:214 (prune), :819 (normalize)
}

// booksT7SeriesMergeWrites are the store writes of MergeSeries (dedup.MergeSeries)
// beyond the shared series ones: the rename of the kept series and the re-link of
// the merged books' authors. UpdateSeriesName's row is booksT7OwnWriteRows'.
var booksT7SeriesMergeWrites = []string{
	"CreateOperationChange", // books/store/change_type_class.go:208
	"DeleteSeries",          // dedup/series_dedup.go:1150
	"ModifyBook",            // dedup/series_dedup.go:1075
	"RecordOperationChange", // dedup/series_journal_record.go:20
	"SetBookAuthors",        // dedup/series_dedup.go:1224
	"UpdateSeriesName",      // dedup/series_dedup.go:882
}

// booksT7NormalizeOnlyWrites are the store writes of NormalizeSeries that
// PruneSeries does not make: the rename of a contaminated series
// (server/duplicates_helpers.go:809, store.UpdateSeriesName). The shared table has
// no row for it, so booksT7OwnWriteRows names its family: a series row.
var booksT7NormalizeOnlyWrites = []string{"UpdateSeriesName"}

// booksT7OwnWriteRows are the rows of the store writes above that the shared
// tables (resources.Table, writer.MetafetchApplyRows) have no row for.
// TestBooksT7CatalogRows_Resolve fails for a name in a list above that is in
// neither.
var booksT7OwnWriteRows = map[string][]ops.Resource{"UpdateSeriesName": {ops.ResSeries}}

// booksT7OrganizeBookWrites are the store writes of OrganizeBook
// (organizer.Service.ReOrganizeInPlaceRecorded: the move, its journal, the sibling
// follow of the listening state and sync ids, and a split's new rows).
var booksT7OrganizeBookWrites = []string{
	"BatchCreateBookFiles",     // organizer/service.go:2586
	"ClearUserPositions",       // merge/sync_follow.go:639
	"CreateBook",               // organizer/service.go:2529
	"CreateOperationChange",    // books/store/change_type_class.go:208
	"DeleteBook",               // organizer/service.go:2219
	"DeleteRaw",                // merge/sync_follow.go:485
	"ModifyBook",               // organizer/service.go:1228
	"RecordOperationChange",    // organizer/journal_record.go:21
	"RecordPathChange",         // organizer/service.go:2544
	"RepointSyncFileToBook",    // merge/sync_follow.go:319
	"SetBookAuthors",           // organizer/service.go:2573
	"SetUserBookState",         // merge/sync_follow.go:617
	"SetUserPosition",          // merge/user_state_merge.go:299
	"SetUserPositionAt",        // merge/user_state_merge.go:297
	"SetUserPreferenceForUser", // organizer/apply_failure.go:122
	"UpdateBook",               // organizer/service.go:2648
	"UpdateBookFile",           // organizer/inplace_multifile.go:263
}

// booksT7FetchCandidateWrites are the store writes of FetchCandidate
// (fetchCandidateForBook over metafetch.Service): the candidate cache row it
// replaces for the book (metafetch/cache.go:855,1153,1344,1418, cache_copy.go:130,
// rejected_candidates.go:780) and drops (cache.go:1731,1757), and the fetch cache's
// raw rows (books/store/metadata_fetch_cache.go:209), which are metadata_cache.
var booksT7FetchCandidateWrites = []string{"PutMetadataCache", "DeleteMetadataCache"}

// booksT7CatalogRows is group B's rows of the writer's gated methods, by method.
func booksT7CatalogRows() writer.Rows {
	shared := writer.SharedRows()
	apply := writer.MetafetchApplyRows()
	union := func(names []string, extra ...ops.Resource) []ops.Resource {
		rows := [][]ops.Resource{extra}
		for _, n := range names {
			if row, ok := shared[n]; ok {
				rows = append(rows, row)
			} else if row, ok := apply[n]; ok {
				rows = append(rows, row)
			} else if row, ok := booksT7OwnWriteRows[n]; ok {
				rows = append(rows, row)
			}
		}
		return resources.Union(rows...)
	}
	return writer.Rows{
		// The handler stores a changed member list (UpdateCollection,
		// handlers/collections_refresh.go:194); the shared table has no row for it.
		"RefreshRelativeDynamic": {ops.ResCollections},
		"PruneSeries":            union(booksT7SeriesWrites),
		// dedup.DedupSeries's apply (series_dedup.go:606,647,698,711) makes the same
		// writes as the prune.
		"ApplySeriesDedup": union(booksT7SeriesWrites),
		"MergeSeries":      union(booksT7SeriesMergeWrites),
		"NormalizeSeries":  union(slices.Concat(booksT7SeriesWrites, booksT7NormalizeOnlyWrites)),
		"OrganizeBook":     union(booksT7OrganizeBookWrites),
		"FetchCandidate":   union(booksT7FetchCandidateWrites, ops.ResMetadataCache),
		// ident:dirty: is the indexes family (books/store/ident_state.go:374).
		"MarkIdentDirty": {ops.ResIndexes},
	}
}

// booksT7SeriesNormalizeEffects is the Effects of dedup.series-normalize: the rows
// of its three gated writes, NormalizeSeries, OrganizeBook and the shared
// WriteBackBooks (referenced by symbol, never copied, so group A's row is the one
// the kind covers).
func booksT7SeriesNormalizeEffects() tasks.Effects {
	rows := booksT7CatalogRows()
	return t7Writes(resources.Union(rows["NormalizeSeries"], rows["OrganizeBook"], booksT7WriteBackBooksRow())...)
}

func init() {
	// The shared row table is group A's (books_t7_adapter.go); group B composes its
	// rows onto it from here, so neither group edits the other's table.
	shared := booksT7WriterRows
	booksT7WriterRows = sync.OnceValue(func() writer.Rows {
		rows := maps.Clone(shared())
		for m, row := range booksT7CatalogRows() {
			rows[m] = row
		}
		return rows
	})
	for _, m := range booksT7CatalogBuilt {
		booksT7Built[m] = true
	}
}

// booksT7CatalogBuilt is the methods group B has built, cluster by cluster.
var booksT7CatalogBuilt = []string{
	"ApplySeriesDedup", "ClaimBook", "FetchCandidate", "FilterReviewedAuthorGroups",
	"GetAllAuthorBookCounts", "GetUserPreference", "InvalidateSeriesCache", "MarkIdentDirty",
	"MergeSeries", "NewFolderMemo", "NormalizeSeries", "OrganizeBook", "PreviewRefreshRelativeDynamic",
	"PreviewSeriesDedup", "PruneSeries", "RefreshRelativeDynamic", "ScanBookDuplicates",
	"ScanSeriesDuplicates", "SelectUnfetched",
}
