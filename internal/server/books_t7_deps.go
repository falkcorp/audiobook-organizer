// file: internal/server/books_t7_deps.go
// guid: f50ae704-71b3-4d63-8677-81f0471a2912

package server

import (
	"context"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"log/slog"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/tasks"
	"golang.org/x/time/rate"

	"github.com/falkcorp/audiobook-organizer/internal/activity"
	"github.com/falkcorp/audiobook-organizer/internal/aiscan"
	"github.com/falkcorp/audiobook-organizer/internal/applygate"
	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	"github.com/falkcorp/audiobook-organizer/internal/books/runrecords"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/writer"
	"github.com/falkcorp/audiobook-organizer/internal/catalog"
	"github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/identification"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
	"github.com/falkcorp/audiobook-organizer/internal/metabatch"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/openlibrary"
	"github.com/falkcorp/audiobook-organizer/internal/operations"
	"github.com/falkcorp/audiobook-organizer/internal/organizer"
	"github.com/falkcorp/audiobook-organizer/internal/reconcile"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
	metadatahandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/transcode"
)

// The books module's own t7Deps for the internal/server kinds (F5-18 A6,
// TODO-F5-18-A6-SERVER-T7), dark: nothing outside tests calls T7TaskLists until
// the flip's registration commit.
//
// Read side (booksT7Reads): one value serving every definition's Store, each
// method calling exactly what that definition's HEAD shell handed its core.
//
// Write side (booksT7Writer): built per run, each write ONE gate call. The 77
// methods are service-level calls (a whole scan, a merge, an import), not single
// store writes, so the shared method-to-resource table has no row for them and
// a per-method row would be a guess. Each run's gate is stamped with the run's
// own kind's declared write set instead (t7KindRows): a call is fenced
// (permit, Preview, write-ahead intent) as a write of everything its kind says
// it writes, it can never be refused for a resource its kind did not declare,
// and a kind's Effects stays the one place that says what it writes. What the
// fence cannot see is a call writing a resource its kind left out; that is a
// declaration bug in the kind, as it was before the gate.
//
// t7Passthrough methods are not gated: they write no store (cache drops, the
// activity flush, an in-memory claim, a readiness check) or queue a run through
// core (EnqueueContinuation).
//
// The write side reuses the head* adapters: they are the server's services as
// each core calls them, not HEAD's v2 shells. The flip's shell deletion keeps
// them (renamed), so this builder does not change when the shells go.

// T7TaskInputs is everything T7TaskLists builds the server's kinds from.
type T7TaskInputs struct {
	// Server is the built server whose services the kinds call.
	Server *Server
	// StandDownKey is the concurrency key the library scan kinds run under.
	StandDownKey tasks.Key
	// Schedules is books' schedule hook.
	Schedules func(tasks.Kind) *tasks.Schedule
}

// T7TaskLists returns every internal/server kind (t7KindList) with its
// schedule, over the server's services. A missing input is an error by name.
func T7TaskLists(in T7TaskInputs) ([]tasks.Definition, error) {
	var missing []string
	for _, c := range []struct {
		name string
		set  bool
	}{
		{"Server", in.Server != nil}, {"StandDownKey", in.StandDownKey != ""}, {"Schedules", in.Schedules != nil},
	} {
		if !c.set {
			missing = append(missing, c.name)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("server: T7TaskLists: missing input(s): %v", missing)
	}
	defs, _ := booksT7Lists(in)
	return defs, nil
}

// booksT7Lists builds the list and the deps it was built over.
func booksT7Lists(in T7TaskInputs) ([]tasks.Definition, t7Deps) {
	s := in.Server
	parts := &booksT7Parts{s: s}
	// The rows are the definitions' own Effects, so they are read from the
	// list once it is built; NewWriter runs only at a run's start, after this
	// function has returned.
	var rows map[tasks.Kind]writer.Rows
	deps := t7Deps{
		Store:        booksT7Reads{parts},
		StandDownKey: in.StandDownKey,
		NewWriter: func(rc *tasks.RC) t7Writer {
			return &booksT7Writer{booksT7Parts: parts, rc: rc, gate: writer.ForRun(rc.Writer(), rows[rc.Kind()])}
		},
	}
	defs := t7KindList(s, deps, in.Schedules)
	rows = t7KindRows(defs)
	return defs, deps
}

// t7WriterMethods is every method of t7Writer, by name.
func t7WriterMethods() []string {
	t := reflect.TypeFor[t7Writer]()
	out := make([]string, 0, t.NumMethod())
	for i := range t.NumMethod() {
		out = append(out, t.Method(i).Name)
	}
	return out
}

// t7Passthrough are the t7Writer methods that are not gate calls (see the file
// comment). Every other method is.
var t7Passthrough = []string{
	"Ready", "InvalidateDedupCache", "InvalidateSeriesCache", "InvalidateSeriesCaches",
	"InvalidateAuthorCaches", "AuthorMergeDone", "AuthorsResolved", "FlushActivityOp",
	"ClaimBook", "EnqueueContinuation",
	"TagWriteState", "TagWriteHolds", "Held", "StandAside", "WriteSet", "StillPending", "Playing",
}

// t7KindRows is each writing kind's gate rows: every gated t7Writer method
// stamped with the kind's declared write set. A ReadOnly kind has no rows (its
// run has no writer, and every gated call refuses).
func t7KindRows(defs []tasks.Definition) map[tasks.Kind]writer.Rows {
	methods := slices.DeleteFunc(t7WriterMethods(), func(m string) bool { return slices.Contains(t7Passthrough, m) })
	out := make(map[tasks.Kind]writer.Rows, len(defs))
	for _, d := range defs {
		var row []bookres.Resource
		for _, r := range tasks.CommonOf(d).Effects.WriteSet() {
			if r.Module == writer.Module {
				row = append(row, bookres.Resource(r.Kind))
			}
		}
		if len(row) == 0 {
			continue
		}
		rows := make(writer.Rows, len(methods))
		for _, m := range methods {
			rows[m] = row
		}
		out[d.Kind()] = rows
	}
	return out
}

// booksT7Parts is the server's services, shared by the read value and every
// run's writer. The parts HEAD built per run that are costly to build (a
// logger, the catalog coverage stores) are built once, on first use.
type booksT7Parts struct {
	s *Server

	coverageOnce sync.Once
	cov          headCatalogCoverage
	normOnce     sync.Once
	norm         headSeriesNormalize
}

// t7PartsStore is what the t7 parts read and write through: the union of the role
// interfaces their consumers declare and the reads the parts make directly.
// The server's store satisfies it; nothing here needs the whole store.
type t7PartsStore interface {
	t7PartsRoleStores
	t7PartsDirectReads
}

// t7PartsRoleStores is the role interfaces the t7 parts' consumers declare.
type t7PartsRoleStores interface {
	claimBookReader
	seriesRenameStore
	authorReclassifyStoreWrites
	headHarvestStore
	database.RawKVStore
	database.OperationChangeCreator
}

// t7PartsDirectReads is the reads the t7 parts make directly.
type t7PartsDirectReads interface {
	GetBookByID(id string) (*database.Book, error)
	GetSeriesByID(id int) (*database.Series, error)
	GetAuthorAliases(authorID int) ([]database.AuthorAlias, error)
	GetAuthorByName(name string) (*database.Author, error)
	GetBookNarrators(bookID string) ([]database.BookNarrator, error)
	GetBooksByAuthorIDForRelinkCore(authorID int) ([]database.BookCore, error)
	GetNarratorByName(name string) (*database.Narrator, error)
}

func (p *booksT7Parts) store() t7PartsStore { return p.s.storeForWiring() }

func (p *booksT7Parts) activity() headT7Activity { return headT7Activity{w: p.s.activityWriter} }

func (p *booksT7Parts) purge() headPurgeSoftDeleted {
	return headPurgeSoftDeleted{headT7Activity: p.activity(), svc: p.s.audiobookService}
}

func (p *booksT7Parts) folderAutoScan() headFolderAutoScan {
	return headFolderAutoScan{headT7Activity: p.activity(), s: p.s}
}

func (p *booksT7Parts) collections() headCollectionRefresh {
	return headCollectionRefresh{h: p.s.collectionHandler()}
}

func (p *booksT7Parts) aiMerge() headAIMergeApply {
	return headAIMergeApply{ServerOpsStore: p.s.Ops(), s: p.s}
}

func (p *booksT7Parts) preview() previewParts {
	return previewParts{p.s.metadataFetchService, p.store(), p.s.Ops()}
}

func (p *booksT7Parts) seriesRename() headSeriesRename {
	return headSeriesRename{seriesRenameStore: p.store(), s: p.s}
}

func (p *booksT7Parts) bulkWriteBack() headBulkWriteBackWriter {
	return headBulkWriteBackWriter{headT7Activity: p.activity(), s: p.s}
}

func (p *booksT7Parts) authorReclassify() headAuthorReclassifyWriter {
	return headAuthorReclassifyWriter{authorReclassifyStoreWrites: p.store(), s: p.s}
}

func (p *booksT7Parts) coverage() headCatalogCoverage {
	p.coverageOnce.Do(func() { p.cov = p.s.headCatalogCoverage() })
	return p.cov
}

func (p *booksT7Parts) seriesNormalize() headSeriesNormalize {
	p.normOnce.Do(func() { p.norm = p.s.headSeriesNormalize() })
	return p.norm
}

// harvest is HEAD's harvest wiring over the server's store and the Audible
// instance (leased per call, its gate's hold), reporting to rep (nil for the reads,
// which never report).
func (p *booksT7Parts) harvest(rep taskkit.Reporter) headCatalogHarvest {
	store := p.store()
	return headCatalogHarvest{
		store:    store,
		cat:      database.NewCatalogStoreFromStore(store),
		lister:   metadata.AudibleLister(),
		held:     metadata.AudibleHeld,
		reporter: rep,
	}
}

// booksT7Reads is the read side of every definition (t7Store).
type booksT7Reads struct{ *booksT7Parts }

// booksT7Writer is one run's write side (t7Writer) over its gate.
type booksT7Writer struct {
	*booksT7Parts
	rc   *tasks.RC
	gate *writer.Gate

	repOnce sync.Once
	rep     taskkit.Reporter
}

// subject is the ref every call is stamped on: the books library as a whole,
// since a call here is a service-level operation, not one entity's write.
func (w *booksT7Writer) subject() entity.Ref { return writer.Ref(string(bookres.Books), "") }

// reporter is the run as a taskkit.Reporter, for the harvester (HEAD hands it
// its reporter; a native run hands it this).
func (w *booksT7Writer) reporter() taskkit.Reporter {
	w.repOnce.Do(func() { w.rep = newT7RunReporter(w.rc) })
	return w.rep
}

// void is a gate call for a method that returns nothing: a refusal (a Preview
// run, a fenced run) leaves call uncalled and is logged to the run, since the
// caller has no error to receive.
func (w *booksT7Writer) void(method string, call func()) { w.voidCtx(w.rc.Context(), method, call) }

func (w *booksT7Writer) voidCtx(ctx context.Context, method string, call func()) {
	if err := w.gate.Err(ctx, method, w.subject(), func() error { call(); return nil }); err != nil {
		w.rc.Log().LogAttrs(ctx, slog.LevelWarn, "write refused", slog.String("method", method), slog.String("error", err.Error()))
	}
}

func (r booksT7Reads) RunPurgePreview(ctx context.Context, opts audiobooks.PurgeOptions) (*audiobooks.PurgeResult, error) {
	if r.s.audiobookService == nil {
		return nil, fmt.Errorf("%s: audiobook service not initialized", purgeSoftDeletedOpID)
	}
	return r.purge().RunPurgePreview(ctx, opts)
}

func (r booksT7Reads) ValidateImportPath(path string) (string, error) {
	return headLibraryImport{s: r.s}.ValidateImportPath(path)
}

func (r booksT7Reads) GetBookByID(id string) (*database.Book, error) {
	return r.store().GetBookByID(id)
}

func (r booksT7Reads) PreviewRefreshRelativeDynamic(ctx context.Context, progress func(done int, total int)) (handlers.RelativeRefreshResult, error) {
	return r.collections().PreviewRefreshRelativeDynamic(ctx, progress)
}

func (r booksT7Reads) CollectDiagnosticsBooks() ([]database.BookCore, error) {
	return headDiagnosticsAIStore{s: r.s}.CollectDiagnosticsBooks()
}

func (r booksT7Reads) GetAllAuthors() ([]database.Author, error) {
	return r.s.Ops().GetAllAuthors()
}

func (r booksT7Reads) GetBooksByAuthorIDWithRoleCore(authorID int) ([]database.BookCore, error) {
	return r.s.Ops().GetBooksByAuthorIDWithRoleCore(authorID)
}

func (r booksT7Reads) CanMergeDeleteAuthors() bool {
	return r.aiMerge().CanMergeDeleteAuthors()
}

func (r booksT7Reads) GetAuthorByID(id int) (*database.Author, error) {
	return r.aiMerge().GetAuthorByID(id)
}

func (r booksT7Reads) GetScan(id int) (*database.Scan, error) {
	return headAIScanApply{s: r.s}.GetScan(id)
}

func (r booksT7Reads) GetScanResults(scanID int) ([]database.ScanResult, error) {
	return headAIScanApply{s: r.s}.GetScanResults(scanID)
}

func (r booksT7Reads) LoadRawRoleFlags(scanID int) (aiscan.RawRoleFlags, error) {
	return headAIScanApply{s: r.s}.LoadRawRoleFlags(scanID)
}

func (r booksT7Reads) ScanApplyAvailable() bool {
	return headAIScanApply{s: r.s}.ScanApplyAvailable()
}

func (r booksT7Reads) CatalogCoverageReady() error {
	return r.coverage().CatalogCoverageReady()
}

func (r booksT7Reads) CountAuthorNameBlocks() (int, error) {
	return r.coverage().CountAuthorNameBlocks()
}

func (r booksT7Reads) GetBookAuthors(bookID string) ([]database.BookAuthor, error) {
	return r.coverage().GetBookAuthors(bookID)
}

func (r booksT7Reads) HasAuthorKey(fold string) (bool, error) {
	return r.coverage().HasAuthorKey(fold)
}

func (r booksT7Reads) IdentBookIDs(states []database.IdentState) (map[string]struct{}, error) {
	return r.coverage().IdentBookIDs(states)
}

func (r booksT7Reads) GetRaw(key string) ([]byte, error) {
	return r.store().GetRaw(key)
}

func (r booksT7Reads) ScanPrefixPage(prefix string, after string, limit int) ([]database.KVPair, string, error) {
	return r.store().ScanPrefixPage(prefix, after, limit)
}

func (r booksT7Reads) GetSeriesByID(id int) (*database.Series, error) {
	return r.store().GetSeriesByID(id)
}

func (r booksT7Reads) GetBookIDsByISBNASIN(isbn10, isbn13, asin string) ([]string, error) {
	return r.store().GetBookIDsByISBNASIN(isbn10, isbn13, asin)
}

func (r booksT7Reads) GetBooksByMetadataSourceHash(hash string) ([]database.Book, error) {
	return r.store().GetBooksByMetadataSourceHash(hash)
}

func (r booksT7Reads) ReviewDecisions(runID string) (map[string]database.ReviewDecision, error) {
	return r.s.Ops().ReviewDecisions(runID)
}

func (r booksT7Reads) NewFolderMemo() *metabatch.FolderMemo {
	return headCandidateFetch{s: r.s}.NewFolderMemo()
}

func (r booksT7Reads) SelectUnfetched(ctx context.Context) (unfetchedSelection, error) {
	return headCandidateFetch{s: r.s}.SelectUnfetched(ctx)
}

func (r booksT7Reads) CachedQueryMatchesIdentity(entry *metafetch.MetadataCandidateCache, book *database.Book, liveAuthors []string, query string) bool {
	return r.preview().CachedQueryMatchesIdentity(entry, book, liveAuthors, query)
}

func (r booksT7Reads) GetBookFiles(bookID string) ([]database.BookFile, error) {
	return r.preview().GetBookFiles(bookID)
}

func (r booksT7Reads) GetBookTagsDetailed(bookID string) ([]database.BookTag, error) {
	return r.preview().GetBookTagsDetailed(bookID)
}

func (r booksT7Reads) GetCachedCandidates(bookID string) (*metafetch.MetadataCandidateCache, bool, error) {
	return r.preview().GetCachedCandidates(bookID)
}

func (r booksT7Reads) GetSetting(key string) (*database.Setting, error) {
	return r.preview().GetSetting(key)
}

func (r booksT7Reads) ListCachedSummaries(ctx context.Context) ([]metafetch.MetadataCacheSummary, error) {
	return r.preview().ListCachedSummaries(ctx)
}

func (r booksT7Reads) LiveBookPathsUnderDir(dir string) (map[string]string, error) {
	return r.preview().LiveBookPathsUnderDir(dir)
}

func (r booksT7Reads) PreviewMetadataCandidateWithOptions(id string, candidate metafetch.MetadataCandidate, writeBack bool, opts metafetch.ApplyOptions) (*metafetch.ApplyPreview, error) {
	return r.preview().PreviewMetadataCandidateWithOptions(id, candidate, writeBack, opts)
}

func (r booksT7Reads) ScanPrefix(prefix string) ([]database.KVPair, error) {
	return r.preview().ScanPrefix(prefix)
}

func (r booksT7Reads) ValidateCachedIdentityForBook(entry *metafetch.MetadataCandidateCache, book *database.Book, liveAuthors []string) error {
	return r.preview().ValidateCachedIdentityForBook(entry, book, liveAuthors)
}

func (r booksT7Reads) IdentDirtySource() (identification.Source, error) {
	return headIdentAdvance{s: r.s}.IdentDirtySource()
}

func (r booksT7Reads) Ready() bool {
	return headBulkFetch{s: r.s}.Ready()
}

func (r booksT7Reads) ResolveFilter(ctx context.Context, f operations.FilterSpec, viewerID string) ([]string, error) {
	return headBulkFetch{s: r.s}.ResolveFilter(ctx, f, viewerID)
}

func (r booksT7Reads) CatalogReady() error {
	return r.harvest(nil).CatalogReady()
}

func (r booksT7Reads) CatalogScope(ctx context.Context) ([]catalog.ScopeAuthor, catalog.ScopeCensus, error) {
	return r.harvest(nil).CatalogScope(ctx)
}

func (r booksT7Reads) NewHarvester(open catalogHarvestOpen) *catalog.Harvester {
	return r.harvest(nil).NewHarvester(open)
}

func (r booksT7Reads) GetAuthorAliases(authorID int) ([]database.AuthorAlias, error) {
	return r.store().GetAuthorAliases(authorID)
}

func (r booksT7Reads) GetAuthorByName(name string) (*database.Author, error) {
	return r.store().GetAuthorByName(name)
}

func (r booksT7Reads) GetBookNarrators(bookID string) ([]database.BookNarrator, error) {
	return r.store().GetBookNarrators(bookID)
}

func (r booksT7Reads) GetBooksByAuthorIDForRelinkCore(authorID int) ([]database.BookCore, error) {
	return r.store().GetBooksByAuthorIDForRelinkCore(authorID)
}

func (r booksT7Reads) GetNarratorByName(name string) (*database.Narrator, error) {
	return r.store().GetNarratorByName(name)
}

func (r booksT7Reads) FilterReviewedAuthorGroups(groups []dedup.AuthorDedupGroup) []dedup.AuthorDedupGroup {
	return headDedupScan{s: r.s}.FilterReviewedAuthorGroups(groups)
}

func (r booksT7Reads) GetAllAuthorBookCounts() (map[int]int, error) {
	return headDedupScan{s: r.s}.GetAllAuthorBookCounts()
}

func (r booksT7Reads) GetAllBooksCore(limit, offset int) ([]database.BookCore, error) {
	return headDedupScan{s: r.s}.GetAllBooksCore(limit, offset)
}

func (r booksT7Reads) GetAllSeries() ([]database.Series, error) {
	return headDedupScan{s: r.s}.GetAllSeries()
}

func (r booksT7Reads) GetUserPreference(key string) (*database.UserPreference, error) {
	return headDedupScan{s: r.s}.GetUserPreference(key)
}

func (r booksT7Reads) ScanBookDuplicates(ctx context.Context, dismissed map[string]bool, progress dedup.ProgressReporter) (dedup.BookScanResult, error) {
	return headDedupScan{s: r.s}.ScanBookDuplicates(ctx, dismissed, progress)
}

func (r booksT7Reads) ScanSeriesDuplicates(ctx context.Context, progress dedup.ProgressReporter) (dedup.SeriesScanResult, error) {
	return headDedupScan{s: r.s}.ScanSeriesDuplicates(ctx, progress)
}

func (r booksT7Reads) PreviewSeriesDedup(ctx context.Context, opID string, progress dedup.ProgressReporter) (dedup.SeriesDedupResult, error) {
	return r.s.headDedupOps().PreviewSeriesDedup(ctx, opID, progress)
}

func (r booksT7Reads) RunReconcileScan(ctx context.Context, saveResult reconcile.SaveResultFunc, progress operations.ProgressReporter, hooks reconcile.ScanHooks) error {
	return r.s.headReconcile().RunReconcileScan(ctx, saveResult, progress, hooks)
}

func (w *booksT7Writer) RefreshRelativeDynamic(ctx context.Context, progress func(done int, total int)) (handlers.RelativeRefreshResult, error) {
	return writer.Value(ctx, w.gate, "RefreshRelativeDynamic", w.subject(), func() (handlers.RelativeRefreshResult, error) {
		return w.collections().RefreshRelativeDynamic(ctx, progress)
	})
}

func (w *booksT7Writer) EmitActivityInfo(opID string, entryType string, source string, summary string, tags ...string) {
	w.void("EmitActivityInfo", func() { w.activity().EmitActivityInfo(opID, entryType, source, summary, tags...) })
}

func (w *booksT7Writer) FlushActivityOp(opID string) {
	w.activity().FlushActivityOp(opID)
}

func (w *booksT7Writer) LogActivityBatch(opID string, batchType string, source string, item activity.BatchItem) {
	w.void("LogActivityBatch", func() { w.activity().LogActivityBatch(opID, batchType, source, item) })
}

func (w *booksT7Writer) RunPurge(ctx context.Context, opts audiobooks.PurgeOptions) (*audiobooks.PurgeResult, error) {
	if w.s.audiobookService == nil {
		return nil, fmt.Errorf("%s: audiobook service not initialized", purgeSoftDeletedOpID)
	}
	return writer.Value(ctx, w.gate, "RunPurge", w.subject(), func() (*audiobooks.PurgeResult, error) {
		return w.purge().RunPurge(ctx, opts)
	})
}

func (w *booksT7Writer) RecordImportScan(ctx context.Context, n, bookCount int, at time.Time) error {
	return w.gate.Err(ctx, "RecordImportScan", w.subject(), func() error { return w.folderAutoScan().RecordImportScan(ctx, n, bookCount, at) })
}

func (w *booksT7Writer) PerformFastScan(ctx context.Context, req *scanner.ScanRequest, log logger.Logger) (scanner.FastScanResult, error) {
	return writer.Value(ctx, w.gate, "PerformFastScan", writer.Ref(string(bookres.ScanPending), ""), func() (scanner.FastScanResult, error) {
		return w.s.discoverAndQueue(ctx, req, log, func(p processParams) error {
			_, err := w.rc.Enqueue(scanProcessKind, p)
			return err
		})
	})
}

func (w *booksT7Writer) ProcessPending(ctx context.Context, run func() error) error {
	return w.gate.Err(ctx, "ProcessPending", w.subject(), run)
}

func (w *booksT7Writer) PerformScan(ctx context.Context, req *scanner.ScanRequest, log logger.Logger) error {
	return w.gate.Err(ctx, "PerformScan", w.subject(), func() error { return headLibraryScan{s: w.s}.PerformScan(ctx, req, log) })
}

func (w *booksT7Writer) PerformOrganize(ctx context.Context, req *OrganizeRequest, log logger.Logger) (*organizer.Stats, error) {
	return writer.Value(ctx, w.gate, "PerformOrganize", w.subject(), func() (*organizer.Stats, error) {
		return headLibraryOrganize{s: w.s}.PerformOrganize(ctx, req, log)
	})
}

func (w *booksT7Writer) RecordVersion(ctx context.Context, original *database.Book, newID, outputPath string, bitrate int, rootDir string, logf func(level string, msg string)) (*database.Book, bool, error) {
	var inPlace bool
	b, err := writer.Value(ctx, w.gate, "RecordVersion", w.subject(), func() (*database.Book, error) {
		nb, ip, e := headLibraryTranscode{s: w.s}.RecordVersion(ctx, original, newID, outputPath, bitrate, rootDir, logf)
		inPlace = ip
		return nb, e
	})
	return b, inPlace, err
}

func (w *booksT7Writer) FinishInterrupted(ctx context.Context, original *database.Book, bitrate int, rootDir string, logf func(level, msg string)) (*database.Book, error) {
	return writer.Value(ctx, w.gate, "FinishInterrupted", w.subject(), func() (*database.Book, error) {
		return headLibraryTranscode{s: w.s}.FinishInterrupted(ctx, original, bitrate, rootDir, logf)
	})
}

func (w *booksT7Writer) Transcode(ctx context.Context, opts transcode.TranscodeOpts, progress operations.ProgressReporter) (string, error) {
	return writer.Value(ctx, w.gate, "Transcode", w.subject(), func() (string, error) { return headLibraryTranscode{s: w.s}.Transcode(ctx, opts, progress) })
}

func (w *booksT7Writer) ParseBooks(ctx context.Context, books []scanner.AIParseCandidate, scanLog logger.Logger) (scanner.AIPhaseSummary, error) {
	return writer.Value(ctx, w.gate, "ParseBooks", w.subject(), func() (scanner.AIPhaseSummary, error) {
		return headLibraryAIParseWriter{}.ParseBooks(ctx, books, scanLog)
	})
}

func (w *booksT7Writer) CreateAuthorAlias(authorID int, alias string, aliasType string) (*database.AuthorAlias, error) {
	return writer.Value(context.Background(), w.gate, "CreateAuthorAlias", w.subject(), func() (*database.AuthorAlias, error) {
		return w.aiMerge().CreateAuthorAlias(authorID, alias, aliasType)
	})
}

func (w *booksT7Writer) InvalidateDedupCache() {
	w.aiMerge().InvalidateDedupCache()
}

func (w *booksT7Writer) MergeDeleteAuthor(opID string, mergeID int, keepID int, suffix string) []string {
	var errs []string
	if err := w.gate.Err(context.Background(), "MergeDeleteAuthor", w.subject(), func() error {
		errs = w.aiMerge().MergeDeleteAuthor(opID, mergeID, keepID, suffix)
		return nil
	}); err != nil {
		return append(errs, err.Error())
	}
	return errs
}

func (w *booksT7Writer) ReassignBooksFromAuthor(ctx context.Context, opID string, mergeID int, keepID int) ([]string, []string, int) {
	var errs, problems []string
	var failed int
	if err := w.gate.Err(ctx, "ReassignBooksFromAuthor", w.subject(), func() error {
		errs, problems, failed = w.aiMerge().ReassignBooksFromAuthor(ctx, opID, mergeID, keepID)
		return nil
	}); err != nil {
		// A refusal moved no book: the merge author keeps every one, which
		// the core reads as a failure to empty it (it does not delete).
		return append(errs, err.Error()), problems, max(failed, 1)
	}
	return errs, problems, failed
}

func (w *booksT7Writer) UpdateAuthorName(id int, name string) error {
	return w.gate.Err(context.Background(), "UpdateAuthorName", w.subject(), func() error { return w.aiMerge().UpdateAuthorName(id, name) })
}

func (w *booksT7Writer) ApplyScanResult(ctx context.Context, opID string, r database.ScanResult, flags aiscan.RawRoleFlags, dryRun bool, lease scanLeaseRenewer, canceled func() bool) (scanApplyResult, bool) {
	if dryRun {
		// A dry run plans and writes nothing, so it is not a gated call.
		return headAIScanApply{s: w.s}.ApplyScanResult(ctx, opID, r, flags, dryRun, lease, canceled)
	}
	var res scanApplyResult
	var stop bool
	if err := w.gate.Err(ctx, "ApplyScanResult", w.subject(), func() error {
		res, stop = headAIScanApply{s: w.s}.ApplyScanResult(ctx, opID, r, flags, dryRun, lease, canceled)
		return nil
	}); err != nil {
		return scanApplyResult{ResultID: r.ID, Errors: []string{err.Error()}}, false
	}
	return res, stop
}

func (w *booksT7Writer) ClaimScanForApply(scanID int, claimID string) error {
	return w.gate.Err(context.Background(), "ClaimScanForApply", w.subject(), func() error { return headAIScanApply{s: w.s}.ClaimScanForApply(scanID, claimID) })
}

func (w *booksT7Writer) EnsureKeepIDs(scanID int) error {
	if w.s.pipelineManager == nil {
		return fmt.Errorf("ai.author-scan-apply: pipeline manager not initialized")
	}
	return w.gate.Err(context.Background(), "EnsureKeepIDs", w.subject(), func() error {
		return headAIScanApply{s: w.s}.EnsureKeepIDs(scanID)
	})
}

func (w *booksT7Writer) InvalidateAuthorCaches() {
	// aiScanApply's invalidation (both caches whole), which covers
	// author-reclassify's narrower one (one dedup key and the authors cache).
	headAIScanApply{s: w.s}.InvalidateAuthorCaches()
}

func (w *booksT7Writer) JournalAppliedResult(opID string, scanID int, resultID int) (func() error, error) {
	return writer.Value(context.Background(), w.gate, "JournalAppliedResult", w.subject(), func() (func() error, error) {
		return headAIScanApply{s: w.s}.JournalAppliedResult(opID, scanID, resultID)
	})
}

func (w *booksT7Writer) MarkResultApplied(scanID int, resultID int) error {
	return w.gate.Err(context.Background(), "MarkResultApplied", w.subject(), func() error { return headAIScanApply{s: w.s}.MarkResultApplied(scanID, resultID) })
}

func (w *booksT7Writer) ReleaseScanApply(scanID int, claimID string) error {
	return w.gate.Err(context.Background(), "ReleaseScanApply", w.subject(), func() error { return headAIScanApply{s: w.s}.ReleaseScanApply(scanID, claimID) })
}

func (w *booksT7Writer) EnqueueContinuation(_ context.Context, next bulkMetadataFetchV2Params) (string, error) {
	// The next link is a run of this same kind, queued through the run so the
	// executor records it as this run's child and it acts for the same actor.
	ref, err := w.rc.Enqueue(w.rc.Kind(), next)
	if err != nil {
		return "", err
	}
	return string(ref.ID), nil
}

func (w *booksT7Writer) FetchAll(ctx context.Context, opID string, params operations.BulkMetadataFetchParams, progress operations.ProgressReporter) (bool, error) {
	return writer.Value(ctx, w.gate, "FetchAll", w.subject(), func() (bool, error) { return headBulkFetch{s: w.s}.FetchAll(ctx, opID, params, progress) })
}

func (w *booksT7Writer) FetchForBookIDs(ctx context.Context, opID string, bookIDs []string, params operations.BulkMetadataFetchParams, progress operations.ProgressReporter) (bool, error) {
	return writer.Value(ctx, w.gate, "FetchForBookIDs", w.subject(), func() (bool, error) {
		return headBulkFetch{s: w.s}.FetchForBookIDs(ctx, opID, bookIDs, params, progress)
	})
}

func (w *booksT7Writer) FinishHarvest(ctx context.Context) {
	w.voidCtx(ctx, "FinishHarvest", func() { w.harvest(w.reporter()).FinishHarvest(ctx) })
}

func (w *booksT7Writer) RunHarvest(ctx context.Context, h *catalog.Harvester, due []catalog.ScopeAuthor, checkpoint func() error) (*catalog.Tally, error) {
	return writer.Value(ctx, w.gate, "RunHarvest", w.subject(), func() (*catalog.Tally, error) {
		return w.harvest(w.reporter()).RunHarvest(ctx, h, due, checkpoint)
	})
}

func (w *booksT7Writer) DeleteRawBatch(keys []string) error {
	return w.gate.Err(context.Background(), "DeleteRawBatch", w.subject(), func() error { return headBatchApplyRefusalsResetWriter{kv: w.store()}.DeleteRawBatch(keys) })
}

func (w *booksT7Writer) CreateOperationChange(change *database.OperationChange) error {
	// The cores journal through database.RecordOperationChange(env.Writer, row),
	// which classifies the row; this forwards to the store through the same
	// check, so the classification gate is not this file's to bypass.
	return w.gate.Err(context.Background(), "CreateOperationChange", w.subject(), func() error {
		return database.RecordOperationChange(w.store(), change)
	})
}

func (w *booksT7Writer) InvalidateSeriesCaches() {
	w.seriesRename().InvalidateSeriesCaches()
}

func (w *booksT7Writer) MarkOperationChangesReverted(operationID string, changeIDs []string) error {
	return w.gate.Err(context.Background(), "MarkOperationChangesReverted", w.subject(), func() error { return w.seriesRename().MarkOperationChangesReverted(operationID, changeIDs) })
}

func (w *booksT7Writer) RenameSeriesIfCurrent(id int, expectCurrent string, newName string) error {
	return w.gate.Err(context.Background(), "RenameSeriesIfCurrent", w.subject(), func() error { return w.seriesRename().RenameSeriesIfCurrent(id, expectCurrent, newName) })
}

func (w *booksT7Writer) ClaimBook(ctx context.Context, bookID string) (func(), error) {
	return headCandidateFetch{s: w.s}.ClaimBook(ctx, bookID)
}

func (w *booksT7Writer) CreateOperationResult(result *database.OperationResult) error {
	return runrecords.Put(w.rc, result)
}

func (w *booksT7Writer) FetchCandidate(ctx context.Context, limiter *rate.Limiter, opID string, bookID string, force bool, googleCapped bool, memo *metabatch.FolderMemo, interactive bool) CandidateResult {
	var res CandidateResult
	if err := w.gate.Err(ctx, "FetchCandidate", w.subject(), func() error {
		res = headCandidateFetch{s: w.s}.FetchCandidate(ctx, limiter, opID, bookID, force, googleCapped, memo, interactive)
		return nil
	}); err != nil {
		res.Book.ID = bookID
		res.Status, res.Error = "error", err.Error()
	}
	return res
}

func (w *booksT7Writer) MarkIdentDirty(bookID string, reason string) bool {
	var marked bool
	if err := w.gate.Err(context.Background(), "MarkIdentDirty", w.subject(), func() error {
		marked = headCandidateFetch{s: w.s}.MarkIdentDirty(bookID, reason)
		return nil
	}); err != nil {
		return false // the gate refused the write, so nothing was marked
	}
	return marked
}

func (w *booksT7Writer) OrganizeAfterWriteBack(bookID string, operationID string) (bool, error) {
	return writer.Value(context.Background(), w.gate, "OrganizeAfterWriteBack", w.subject(), func() (bool, error) { return headBatchSave{s: w.s}.OrganizeAfterWriteBack(bookID, operationID) })
}

func (w *booksT7Writer) WriteBackBook(ctx context.Context, bookID string) (int, error) {
	return writer.Value(ctx, w.gate, "WriteBackBook", w.subject(), func() (int, error) { return headBatchSave{s: w.s}.WriteBackBook(ctx, bookID) })
}

func (w *booksT7Writer) RunQueuedApply(ctx context.Context, q metadatahandler.QueuedApply, beat func(msg string)) error {
	return w.gate.Err(ctx, "RunQueuedApply", w.subject(), func() error { return headWhenScanned{s: w.s}.RunQueuedApply(ctx, q, beat) })
}

func (w *booksT7Writer) RunQueuedOpResultCandidate(ctx context.Context, q metadatahandler.QueuedApply, beat func(msg string)) error {
	return w.gate.Err(ctx, "RunQueuedOpResultCandidate", w.subject(), func() error { return headWhenScanned{s: w.s}.RunQueuedOpResultCandidate(ctx, q, beat) })
}

func (w *booksT7Writer) RunQueuedOrganize(ctx context.Context, bookID string, beat func(msg string)) error {
	return w.gate.Err(ctx, "RunQueuedOrganize", w.subject(), func() error { return headWhenScanned{s: w.s}.RunQueuedOrganize(ctx, bookID, beat) })
}

func (w *booksT7Writer) OpenBatchApply(ctx context.Context) (batchApplyRun, error) {
	return writer.Value(ctx, w.gate, "OpenBatchApply", w.subject(), func() (batchApplyRun, error) { return headBatchApply{s: w.s}.OpenBatchApply(ctx) })
}

func (w *booksT7Writer) Ready() error {
	return headBatchApply{s: w.s}.Ready()
}

func (w *booksT7Writer) OpenAdvance(source identification.Source, opID string, finish func(identification.Summary)) (identification.Advance, error) {
	return writer.Value(context.Background(), w.gate, "OpenAdvance", w.subject(), func() (identification.Advance, error) {
		return headIdentAdvance{s: w.s}.OpenAdvance(source, opID, finish)
	})
}

func (w *booksT7Writer) WriteBackBooks(ctx context.Context, opID string, bookIDs []string, doRename bool, startIdx int, progress operations.ProgressReporter, onDone func(bookID string)) error {
	return w.gate.Err(ctx, "WriteBackBooks", w.subject(), func() error {
		return w.bulkWriteBack().WriteBackBooks(ctx, opID, bookIDs, doRename, startIdx, progress, onDone)
	})
}

func (w *booksT7Writer) DownloadOLDump(dumpType string, targetDir string, progress openlibrary.ProgressFunc) error {
	if w.s.olService == nil {
		return fmt.Errorf("openlibrary.download: OpenLibrary service not initialized")
	}
	return w.gate.Err(context.Background(), "DownloadOLDump", w.subject(), func() error {
		return headOLDownloadWriter{tracker: w.s.olService.Tracker}.DownloadOLDump(dumpType, targetDir, progress)
	})
}

func (w *booksT7Writer) EnsureOLStore(targetDir string) error {
	if w.s.olService == nil {
		return fmt.Errorf("openlibrary.import: OpenLibrary service not initialized")
	}
	return w.gate.Err(context.Background(), "EnsureOLStore", w.subject(), func() error {
		return headOLImportWriter{svc: w.s.olService}.EnsureOLStore(targetDir)
	})
}

func (w *booksT7Writer) ImportOLDumps(ctx context.Context, progress operations.ProgressReporter, targetDir string, types []string) error {
	if w.s.olService == nil {
		return fmt.Errorf("openlibrary.import: OpenLibrary service not initialized")
	}
	return w.gate.Err(ctx, "ImportOLDumps", w.subject(), func() error {
		return headOLImportWriter{svc: w.s.olService}.ImportOLDumps(ctx, progress, targetDir, types)
	})
}

func (w *booksT7Writer) RunAIAuthorScan(ctx context.Context, scanID int, sink aiscan.ProgressSink) error {
	if w.s.pipelineManager == nil {
		return fmt.Errorf("ai.author-scan: pipeline manager not initialized")
	}
	return w.gate.Err(ctx, "RunAIAuthorScan", w.subject(), func() error {
		return headAIAuthorScanWriter{pm: w.s.pipelineManager}.RunAIAuthorScan(ctx, scanID, sink)
	})
}

func (w *booksT7Writer) CreateAuthor(name string) (*database.Author, error) {
	return writer.Value(context.Background(), w.gate, "CreateAuthor", w.subject(), func() (*database.Author, error) { return w.authorReclassify().CreateAuthor(name) })
}

func (w *booksT7Writer) CreateNarrator(name string) (*database.Narrator, error) {
	return writer.Value(context.Background(), w.gate, "CreateNarrator", w.subject(), func() (*database.Narrator, error) { return w.authorReclassify().CreateNarrator(name) })
}

func (w *booksT7Writer) DeleteAuthor(id int) error {
	return w.gate.Err(context.Background(), "DeleteAuthor", w.subject(), func() error { return w.authorReclassify().DeleteAuthor(id) })
}

func (w *booksT7Writer) ModifyBook(id string, fn func(*database.Book) error) (*database.Book, error) {
	return writer.Value(context.Background(), w.gate, "ModifyBook", w.subject(), func() (*database.Book, error) { return w.authorReclassify().ModifyBook(id, fn) })
}

func (w *booksT7Writer) SetBookAuthors(bookID string, authors []database.BookAuthor) error {
	return w.gate.Err(context.Background(), "SetBookAuthors", w.subject(), func() error { return w.authorReclassify().SetBookAuthors(bookID, authors) })
}

func (w *booksT7Writer) SetBookNarrators(bookID string, narrators []database.BookNarrator) error {
	return w.gate.Err(context.Background(), "SetBookNarrators", w.subject(), func() error { return w.authorReclassify().SetBookNarrators(bookID, narrators) })
}

func (w *booksT7Writer) AuthorMergeDone() {
	headEntities{s: w.s}.AuthorMergeDone()
}

func (w *booksT7Writer) MergeAuthors(ctx context.Context, opID string, spec authorMergeSpec, canceled func() bool, step func(done int, total int)) (authorMergeOutcome, bool) {
	var out authorMergeOutcome
	var stop bool
	if err := w.gate.Err(ctx, "MergeAuthors", w.subject(), func() error {
		out, stop = headEntities{s: w.s}.MergeAuthors(ctx, opID, spec, canceled, step)
		return nil
	}); err != nil {
		return authorMergeOutcome{MergedIDs: map[int]bool{}, Errors: []string{err.Error()}}, false
	}
	return out, stop
}

func (w *booksT7Writer) AssignPublisher(bookID string, publisher string) error {
	return w.gate.Err(context.Background(), "AssignPublisher", w.subject(), func() error { return headEntities{s: w.s}.AssignPublisher(bookID, publisher) })
}

func (w *booksT7Writer) AssignResolvedAuthor(bookID string, resolvedAuthorID int, prodAuthorID int) error {
	return w.gate.Err(context.Background(), "AssignResolvedAuthor", w.subject(), func() error { return headEntities{s: w.s}.AssignResolvedAuthor(bookID, resolvedAuthorID, prodAuthorID) })
}

func (w *booksT7Writer) AuthorsResolved() {
	headEntities{s: w.s}.AuthorsResolved()
}

func (w *booksT7Writer) FetchBookByTitle(ctx context.Context, bookID string) (*metafetch.FetchMetadataResponse, error) {
	return writer.Value(ctx, w.gate, "FetchBookByTitle", w.subject(), func() (*metafetch.FetchMetadataResponse, error) {
		return headEntities{s: w.s}.FetchBookByTitle(ctx, bookID)
	})
}

func (w *booksT7Writer) CleanupMergeCandidates(ids []string) {
	w.void("CleanupMergeCandidates", func() { w.s.headDedupOps().CleanupMergeCandidates(ids) })
}

func (w *booksT7Writer) MergeBooks(opID string, keepID string, mergeIDs []string) (*merge.Result, []SkippedMergeLoser, error) {
	var skipped []SkippedMergeLoser
	res, err := writer.Value(context.Background(), w.gate, "MergeBooks", w.subject(), func() (*merge.Result, error) {
		r, sk, e := w.s.headDedupOps().MergeBooks(opID, keepID, mergeIDs)
		skipped = sk
		return r, e
	})
	return res, skipped, err
}

func (w *booksT7Writer) CombineBooks(ctx context.Context, opID string, ids []string, keepID string, override *merge.CombineOverride) (*merge.CombineResult, error) {
	return writer.Value(ctx, w.gate, "CombineBooks", w.subject(), func() (*merge.CombineResult, error) {
		return w.s.headDedupOps().CombineBooks(ctx, opID, ids, keepID, override)
	})
}

func (w *booksT7Writer) ApplySeriesDedup(ctx context.Context, opID string, scan dedup.ScanStandDownController, progress dedup.ProgressReporter) (dedup.SeriesDedupResult, error) {
	return writer.Value(ctx, w.gate, "ApplySeriesDedup", w.subject(), func() (dedup.SeriesDedupResult, error) {
		return w.s.headDedupOps().ApplySeriesDedup(ctx, opID, scan, progress)
	})
}

func (w *booksT7Writer) PruneSeries(ctx context.Context, opID string, progress operations.ProgressReporter) error {
	return w.gate.Err(ctx, "PruneSeries", w.subject(), func() error { return w.s.headDedupOps().PruneSeries(ctx, opID, progress) })
}

func (w *booksT7Writer) MergeSeries(ctx context.Context, opID string, keepID int, mergeIDs []int, customName string, progress dedup.ProgressReporter, opts dedup.MergeSeriesOptions) (dedup.SeriesMergeResult, error) {
	return writer.Value(ctx, w.gate, "MergeSeries", w.subject(), func() (dedup.SeriesMergeResult, error) {
		return w.s.headDedupOps().MergeSeries(ctx, opID, keepID, mergeIDs, customName, progress, opts)
	})
}

func (w *booksT7Writer) InvalidateSeriesCache() {
	w.seriesNormalize().InvalidateSeriesCache()
}

// PlanSeriesNormalize only reads, so it does not go through the write gate.
func (w *booksT7Writer) PlanSeriesNormalize() ([]seriesNormalizeAction, error) {
	return w.seriesNormalize().PlanSeriesNormalize()
}

func (w *booksT7Writer) NormalizeSeries(ctx context.Context, opID string, priorPositions map[string]int, planned func([]string, map[string]int)) ([]string, error) {
	return writer.Value(ctx, w.gate, "NormalizeSeries", w.subject(), func() ([]string, error) {
		return w.seriesNormalize().NormalizeSeries(ctx, opID, priorPositions, planned)
	})
}

func (w *booksT7Writer) OrganizeBook(book *database.Book, opID string) error {
	return w.gate.Err(context.Background(), "OrganizeBook", w.subject(), func() error { return w.seriesNormalize().OrganizeBook(book, opID) })
}

func (w *booksT7Writer) ExecuteReconcile(ctx context.Context, opID string, saveResult reconcile.SaveResultFunc, matches []reconcile.ReconcileApplyItem, log logger.Logger) error {
	return w.gate.Err(ctx, "ExecuteReconcile", w.subject(), func() error { return w.s.headReconcile().ExecuteReconcile(ctx, opID, saveResult, matches, log) })
}

// t7RunReporter is a native run as the taskkit.Reporter HEAD's harvester takes:
// progress and the log go to the run, IsCanceled reads the run, Checkpoint is
// the run's own. It goes with the v2 reporter (F5-18).
type t7RunReporter struct{ rc *tasks.RC }

var (
	_ taskkit.Reporter        = t7RunReporter{}
	_ taskkit.LivenessToucher = t7RunReporter{}
)

func newT7RunReporter(rc *tasks.RC) taskkit.Reporter { return t7RunReporter{rc: rc} }

func (r t7RunReporter) UpdateProgress(current, total int, message string) error {
	t := tasks.Unknown()
	if total > 0 {
		t = tasks.Known(int64(total))
	}
	r.rc.Progress().Update(int64(current), t, message)
	return nil
}

func (r t7RunReporter) Log(level slog.Level, message string, attrs ...slog.Attr) error {
	r.rc.Log().LogAttrs(r.rc.Context(), level, message, attrs...)
	return nil
}

func (r t7RunReporter) Logger() *slog.Logger { return r.rc.Log() }

func (r t7RunReporter) Checkpoint(state any) error { return r.rc.Checkpoint(state) }

func (r t7RunReporter) IsCanceled() bool { return r.rc.Canceled() }

func (r t7RunReporter) RunPhase(ctx context.Context, name string, fn func(context.Context, taskkit.Reporter) error) error {
	end := r.rc.Phase(name)
	defer end()
	return fn(ctx, r)
}

// Trigger refuses: a native run's events are the executor's.
func (r t7RunReporter) Trigger(context.Context, string, any) error {
	return fmt.Errorf("server: a native run's events are the executor's; %s cannot trigger one", r.rc.Kind())
}

func (r t7RunReporter) SetCurrentItem(label string) { r.rc.Progress().Note(label) }

func (r t7RunReporter) TouchLiveness() { r.rc.Progress().Tick() }

func (w *booksT7Writer) NewBookFills() (*newBookFills, error) {
	return newBookFillHead{w.s}.NewBookFills()
}

func (w *booksT7Writer) FillNewBook(ctx context.Context, f *newBookFills, d newBookFillDecision, claims *applygate.ClaimIndex) (newBookFillDecision, error) {
	return writer.Value(ctx, w.gate, "FillNewBook", w.subject(), func() (newBookFillDecision, error) { return f.fill(ctx, d, claims) })
}

func (w *booksT7Writer) PendingBooks() ([]database.BookCore, error) {
	return pendingHead{w.s}.PendingBooks()
}

func (w *booksT7Writer) WritePending(ctx context.Context, id string, check func() error) error {
	return w.gate.Err(ctx, "WritePending", w.subject(), func() error { return pendingHead{w.s}.WritePending(ctx, id, check) })
}

func (w *booksT7Writer) SaveTagWriteState(ctx context.Context, st tagWriteState) error {
	return w.gate.Err(ctx, "SaveTagWriteState", writer.Ref(string(bookres.Settings), tagWriteStateKey), func() error {
		return pendingHead{w.s}.SaveTagWriteState(ctx, st)
	})
}

func (w *booksT7Writer) TagWriteState() (tagWriteState, error) {
	return pendingHead{w.s}.TagWriteState()
}

func (w *booksT7Writer) TagWriteHolds() (map[string]bool, error) {
	return pendingHead{w.s}.TagWriteHolds()
}

func (w *booksT7Writer) Held(id string) (bool, error) { return pendingHead{w.s}.Held(id) }

func (w *booksT7Writer) StandAside(runID string) string { return pendingHead{w.s}.StandAside(runID) }

func (w *booksT7Writer) WriteSet(id string) []string { return pendingHead{w.s}.WriteSet(id) }

func (w *booksT7Writer) StillPending(id string) (bool, error) {
	return pendingHead{w.s}.StillPending(id)
}

func (w *booksT7Writer) Playing(ids []string, since time.Time) (bool, error) {
	return pendingHead{w.s}.Playing(ids, since)
}
