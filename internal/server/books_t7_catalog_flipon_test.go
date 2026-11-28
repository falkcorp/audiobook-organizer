// file: internal/server/books_t7_catalog_flipon_test.go
// version: 1.0.0
// guid: 9d3a6f18-27c4-4e51-b0a9-6e1c8d75f203
// last-edited: 2026-11-28

package server

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/books/cutover/m4"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/organizer"
	"github.com/falkcorp/audiobook-organizer/internal/search"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
)

// retiredClaimLine is the text of a write core refuses in a retired claim
// (core/storage/db.go: "storage: <op> <key> in a retired claim of <owner>").
const retiredClaimLine = "in a retired claim of"

// booksT7SlogSink captures every record logged through slog's default logger, as
// the lead's census captured the app log.
type booksT7SlogSink struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *booksT7SlogSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *booksT7SlogSink) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

// booksT7CaptureLog routes slog's default logger to a sink for the test.
func booksT7CaptureLog(t *testing.T) *booksT7SlogSink {
	t.Helper()
	sink := &booksT7SlogSink{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(sink, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return sink
}

// booksT7FlippedStore is a real store whose M4 families are retired claims, as the
// tasks flip leaves them (internal/books/cutover/steps.go: a claim under
// m4.SourcePrefixes() is storage.ClaimRetired). Opened without
// ExpectClaimViolations, so the test binary's claim guard also fails the run at
// Close for any out-of-claim access.
func booksT7FlippedStore(t *testing.T) *database.PebbleStore {
	t.Helper()
	ps, err := database.OpenStandalone(filepath.Join(t.TempDir(), "flipped.pebble"), database.StandaloneOptions{
		FS: storage.MemFS(),
		Spec: func(spec storage.Spec) storage.Spec {
			spec.Claims = append([]storage.Claim(nil), spec.Claims...)
			for i := range spec.Claims {
				c := &spec.Claims[i]
				if c.Prefix != "" && underAnyPrefix(c.Prefix, m4.SourcePrefixes()) {
					c.Mode = storage.ClaimRetired
				}
			}
			return spec
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, ps.Close()) })
	return ps
}

func underAnyPrefix(p string, prefixes []string) bool {
	for _, q := range prefixes {
		if strings.HasPrefix(p, q) {
			return true
		}
	}
	return false
}

// booksT7DatedIndex is a search index holding one book added two days ago and one
// added sixty, so a "date_added:>-7d" collection materializes the first alone.
func booksT7DatedIndex(t *testing.T) *search.BleveIndex {
	t.Helper()
	idx, err := search.Open(filepath.Join(t.TempDir(), "bleve"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = idx.Close() })
	require.NoError(t, idx.MarkRebuilt())
	added := func(days int) *time.Time { d := time.Now().AddDate(0, 0, -days); return &d }
	require.NoError(t, idx.IndexBookBatch([]search.BookDocument{
		{BookID: "book-year-one", Title: "Batman Year One", DateAdded: added(2)},
		{BookID: "book-long-halloween", Title: "The Long Halloween", DateAdded: added(60)},
	}))
	return idx
}

// booksT7DynamicCollection stores a dynamic collection whose query has a relative
// date, with a stale member list the refresh replaces.
func booksT7DynamicCollection(t *testing.T, ps *database.PebbleStore) string {
	t.Helper()
	col, err := ps.CreateCollection(&database.Collection{
		Name: "Recently added", Type: database.CollectionTypeDynamic,
		Query: "date_added:>-7d", MaterializedBookIDs: []string{"book-stale"},
	})
	require.NoError(t, err)
	return col.ID
}

func booksT7Materialized(t *testing.T, ps *database.PebbleStore, id string) []string {
	t.Helper()
	col, err := ps.GetCollection(id)
	require.NoError(t, err)
	return col.MaterializedBookIDs
}

// Cell: RefreshRelativeDynamic runs HEAD's refresh on the real store. A preview
// counts the collection and stores nothing; a live run through the gate re-
// materializes it from the index; the two never agree on the stored list.
// Mutants, each killed by the named FAIL: have PreviewRefreshRelativeDynamic pass
// dryRun=false (TestBooksT7Catalog_RefreshRelativeDynamicPreviewAndLive/preview:
// "a preview stores nothing"); have RefreshRelativeDynamic pass dryRun=true
// (.../live: "the live run stores the members").
func TestBooksT7Catalog_RefreshRelativeDynamicPreviewAndLive(t *testing.T) {
	ps, err := database.NewPebbleStoreInMemory(filepath.Join(t.TempDir(), "refresh.pebble"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = ps.Close() })
	id := booksT7DynamicCollection(t, ps)
	s := &Server{store: ps, searchIndex: booksT7DatedIndex(t)}
	deps := s.booksT7Deps("")

	t.Run("preview", func(t *testing.T) {
		res, err := deps.Store.PreviewRefreshRelativeDynamic(t.Context(), nil)
		require.NoError(t, err)
		require.Equal(t, 1, res.Considered)
		require.Equal(t, 1, res.Refreshed, "a preview counts what a live run would store")
		require.Equal(t, []string{"book-stale"}, booksT7Materialized(t, ps, id), "a preview stores nothing")
	})
	t.Run("live", func(t *testing.T) {
		fence := booksT7CatalogFence(t, booksT7CollectionsKind, tasks.ModeLive)
		res, err := deps.NewWriter(fence).RefreshRelativeDynamic(t.Context(), nil)
		require.NoError(t, err)
		require.Equal(t, 1, res.Refreshed)
		require.Equal(t, []string{"book-year-one"}, booksT7Materialized(t, ps, id), "the live run stores the members")
		require.Equal(t, map[string]bool{"books/collections": true}, fence.Stamped())
		require.NoError(t, fence.RequireClean())
	})
}

// Cell (REQUIRED, flip-on): with the tasks flip's retired claims in force, the
// cluster 1 bodies that touch the store run with ZERO refusals of the retired
// families, and the captured app log holds no "in a retired claim of" line. The
// same store REFUSES a CreateOperationResult (op_result: is retired), so the
// absence is evidence and not a store that refuses nothing.
//
// Covered here, on the real store: collections.refresh's refresh, series-prune
// (an orphan series is deleted and its opchange: row written), series-normalize
// (a contaminated series name is cleaned), MarkIdentDirty and a FetchCandidate for
// a book the store lacks. candidate-fetch's CreateOperationResult is the HOLD: it
// is not built, so no run of it reaches the store.
//
// Mutant: restore a CreateOperationResult call in a body (add
// database.CreateOperationResult(store, ...) at the end of executeSeriesPrune's
// success path): killed by FAIL TestBooksT7Catalog_FlipOnRunsTouchNoRetiredClaim:
// "no refusal in a retired claim of" (the call's error carries the line).
func TestBooksT7Catalog_FlipOnRunsTouchNoRetiredClaim(t *testing.T) {
	sink := booksT7CaptureLog(t)
	ps := booksT7FlippedStore(t)

	// Self-check: the flipped store refuses a write in a retired family.
	err := ps.CreateOperationResult(&database.OperationResult{OperationID: "op-self-check", BookID: "book-year-one", Status: "ok"})
	require.Error(t, err, "self-check: the flipped store refuses op_result:")
	require.ErrorIs(t, err, storage.ErrClaimMode)
	require.Contains(t, err.Error(), retiredClaimLine, "self-check: the refusal names the line")

	sink0 := sink.String()
	s := &Server{
		store:                ps,
		searchIndex:          booksT7DatedIndex(t),
		metadataFetchService: metafetch.NewService(ps),
		organizeService:      organizer.NewService(ps),
	}
	deps := s.booksT7Deps("")
	noRefusal := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			require.NotContains(t, err.Error(), retiredClaimLine, "no refusal in a retired claim of")
		}
	}

	colID := booksT7DynamicCollection(t, ps)
	t.Run("RefreshRelativeDynamic", func(t *testing.T) {
		_, err := deps.NewWriter(booksT7CatalogFence(t, booksT7CollectionsKind, tasks.ModeLive)).RefreshRelativeDynamic(t.Context(), nil)
		require.NoError(t, err)
		require.Equal(t, []string{"book-year-one"}, booksT7Materialized(t, ps, colID))
	})

	t.Run("PruneSeries", func(t *testing.T) {
		orphan, err := ps.CreateSeries("The Court of Owls", nil)
		require.NoError(t, err)
		err = deps.NewWriter(booksT7CatalogFence(t, booksT7SeriesPruneKind, tasks.ModeLive)).PruneSeries(t.Context(), "op-prune", booksT7SpyReporter())
		noRefusal(t, err)
		require.NoError(t, err)
		gone, gerr := ps.GetSeriesByID(orphan.ID)
		require.NoError(t, gerr)
		require.Nil(t, gone, "the orphan series was deleted")
		changes, cerr := ps.GetOperationChanges("op-prune")
		require.NoError(t, cerr)
		require.NotEmpty(t, changes, "the opchange: ledger row was written (opchange: is not retired)")
	})

	t.Run("NormalizeSeries", func(t *testing.T) {
		ser, err := ps.CreateSeries("Gotham Knights, Book 1", nil)
		require.NoError(t, err)
		_, err = ps.CreateBook(&database.Book{ID: "book-gotham-knights-1", Title: "Gotham Knights", FilePath: "/library/gotham-knights.m4b", SeriesID: &ser.ID})
		require.NoError(t, err)
		_, err = deps.NewWriter(booksT7CatalogFence(t, booksT7SeriesNormKind, tasks.ModeLive)).NormalizeSeries(t.Context(), "op-normalize")
		noRefusal(t, err)
		renamed, gerr := ps.GetSeriesByID(ser.ID)
		require.NoError(t, gerr)
		require.NotNil(t, renamed)
		require.Equal(t, "Gotham Knights", renamed.Name, "the series name was cleaned")
	})

	t.Run("MarkIdentDirty", func(t *testing.T) {
		_, err := ps.CreateBook(&database.Book{ID: "book-dark-victory", Title: "Dark Victory", FilePath: "/library/dark-victory.m4b"})
		require.NoError(t, err)
		require.True(t, deps.NewWriter(booksT7CatalogFence(t, booksT7CandidateKind, tasks.ModeLive)).MarkIdentDirty("book-dark-victory", "flip-on cell"))
	})

	t.Run("FetchCandidate", func(t *testing.T) {
		res := deps.NewWriter(booksT7CatalogFence(t, booksT7CandidateKind, tasks.ModeLive)).
			FetchCandidate(context.Background(), nil, "op-fetch", "book-no-such-book", false, false, nil, false)
		require.Equal(t, "error", res.Status)
		require.Contains(t, res.Error, "book not found")
		noRefusal(t, errString(res.Error))
	})

	logged := strings.TrimPrefix(sink.String(), sink0)
	require.NotContains(t, logged, retiredClaimLine, "no refusal in a retired claim of (captured app log)")
	_ = ops.ResBooks
}

// Cell: OrganizeBook moves one book's file in place on the real store, recorded
// under the run's operation so the move can be undone: the file lands in the
// target folder, the opchange: ledger rows are written (an organize_rename and a
// metadata_update for a one-file book), the call is one gated write stamped with the row of
// booksT7OrganizeBookWrites, and it runs on a store whose retired families
// refuse (nothing the move writes is one).
// Mutants, each killed by the named FAIL: pass "" for the operation id in
// OrganizeBook (TestBooksT7Catalog_OrganizeBookMovesAndJournals: "the journal
// rows of the move"); call organizeService.ReOrganizeInPlace (the unrecorded
// twin) (same FAIL); drop the gate (TestBooksT7Catalog_OrganizeBookIsGated/
// outside_effects: "store untouched").
func TestBooksT7Catalog_OrganizeBookMovesAndJournals(t *testing.T) {
	prev := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(prev) })
	root := t.TempDir()
	config.ReplaceForTest(config.Config{RootDir: root, FolderNamingPattern: "{author}/{title}", FileNamingPattern: "{title}"})
	ps := booksT7FlippedStore(t)
	ps.WaitForWarmup()
	ps.UseMemDB = true

	src := filepath.Join(root, "incoming", "Hush", "01.mp3")
	require.NoError(t, os.MkdirAll(filepath.Dir(src), 0o775))
	require.NoError(t, os.WriteFile(src, bytes.Repeat([]byte{7}, 130), 0o644))
	book, err := ps.CreateBook(&database.Book{ID: "book-hush", Title: "Hush", FilePath: src})
	require.NoError(t, err)
	require.NoError(t, ps.CreateBookFile(&database.BookFile{ID: "book-hush-f", BookID: book.ID, FilePath: src, FileSize: 130}))
	book.Author = &database.Author{Name: "Jeph Loeb"}

	s := &Server{store: ps, organizeService: organizer.NewService(ps)}
	fence := booksT7CatalogFence(t, booksT7SeriesNormKind, tasks.ModeLive)
	const opID = "op-series-normalize-hush"
	require.NoError(t, s.booksT7Deps("").NewWriter(fence).OrganizeBook(book, opID))

	_, statErr := os.Stat(src)
	require.True(t, os.IsNotExist(statErr), "the file left its old folder")
	rows, err := ps.GetBookFiles(book.ID)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.NotEqual(t, src, rows[0].FilePath, "the book_file row follows the move")
	_, statErr = os.Stat(rows[0].FilePath)
	require.NoError(t, statErr, "the file is at the row's path")

	changes, err := ps.GetOperationChanges(opID)
	require.NoError(t, err)
	var kinds []string
	for _, c := range changes {
		kinds = append(kinds, c.ChangeType)
	}
	require.ElementsMatch(t, []string{"organize_rename", "metadata_update"}, kinds, "the journal rows of the move")

	require.Equal(t, booksT7StampKeys(booksT7CatalogRows()["OrganizeBook"]), fence.Stamped())
	require.Len(t, fence.Writes(), 1)
	require.Equal(t, "books.OrganizeBook", fence.Writes()[0].Name)
	require.NoError(t, fence.RequireClean())
}

type errString string

func (e errString) Error() string { return string(e) }
