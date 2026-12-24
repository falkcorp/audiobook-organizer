// file: internal/server/handlers/entities/handler_test.go
// guid: 163bc668-0761-43eb-9d85-f4983e8b014b

package entities_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/audience"
	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/cache"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers/entities"
	entitiesmocks "github.com/falkcorp/audiobook-organizer/internal/server/handlers/entities/mocks"
	"github.com/falkcorp/audiobook-organizer/internal/work"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// deps bundles the mocks + real caches used to construct a Handler under test.
type deps struct {
	store        *entitiesmocks.MockEntitiesStore
	workSvc      *entitiesmocks.MockWorkService
	authorSeries *entitiesmocks.MockAuthorSeriesService
	registry     *entitiesmocks.MockOperationsRegistry
	authorsCache *cache.Cache[*audiobooks.AuthorWithCountListResponse]
	seriesCache  *cache.Cache[*audiobooks.SeriesWithCountsResponse]
	dedupCache   *cache.Cache[gin.H]
	enrichCalls  int
	// seriesRefCounts backs the UNFILTERED series reference counter the delete
	// handlers consult. nil means "no series is referenced by anything", which
	// is what every test that does not care about deletion wants. Set it to
	// assert that a referenced series survives.
	seriesRefCounts map[int]int
	// authorRefCounts is the author-side twin, backing the counter DeleteAuthor
	// and BulkDeleteAuthors guard on. Same nil semantics.
	authorRefCounts map[int]int
}

// entitiesStoreWithRefs adds GetAllSeriesBookRefCounts and
// GetAllAuthorBookRefCounts to the generated EntitiesStore mock.
// SeriesBookRefStore and AuthorBookRefStore are deliberately kept out of the
// store interfaces so widening them does not force every implementation and
// generated mock to grow, and the delete handlers reach them via
// database.AsSeriesBookRefStore / database.AsAuthorBookRefStore and FAIL CLOSED
// when they are missing — so a bare generated mock cannot exercise them at all
// (which is exactly what TestDeleteAuthor_FailsClosedWhenStoreLacksRefCounter
// and its bulk twin rely on).
//
// It reads through to deps so a test can set seriesRefCounts after the handler
// has already been constructed.
type entitiesStoreWithRefs struct {
	*entitiesmocks.MockEntitiesStore
	d *deps
}

func (s entitiesStoreWithRefs) GetAllSeriesBookRefCounts() (map[int]int, error) {
	if s.d.seriesRefCounts == nil {
		return map[int]int{}, nil
	}
	return s.d.seriesRefCounts, nil
}

func (s entitiesStoreWithRefs) GetAllAuthorBookRefCounts() (map[int]int, error) {
	if s.d.authorRefCounts == nil {
		return map[int]int{}, nil
	}
	return s.d.authorRefCounts, nil
}

// newHandler builds a Handler backed by fresh mocks and real (non-nil) caches.
// The enrichBooks stub returns one fixed entry per input book so the items/count
// JSON shape is exercised without depending on server-private enrichment.
func newHandler(t *testing.T) (*entities.Handler, *deps) {
	t.Helper()
	d := &deps{
		store:        entitiesmocks.NewMockEntitiesStore(t),
		workSvc:      entitiesmocks.NewMockWorkService(t),
		authorSeries: entitiesmocks.NewMockAuthorSeriesService(t),
		registry:     entitiesmocks.NewMockOperationsRegistry(t),
		authorsCache: cache.NewWithLimit[*audiobooks.AuthorWithCountListResponse]("authors-test", time.Hour, 1),
		seriesCache:  cache.NewWithLimit[*audiobooks.SeriesWithCountsResponse]("series-test", time.Hour, 1),
		dedupCache:   cache.NewWithLimit[gin.H]("dedup-test", time.Hour, 16),
	}
	enrich := func(books []database.Book) []any {
		d.enrichCalls++
		out := make([]any, len(books))
		for i := range books {
			out[i] = gin.H{"id": books[i].ID}
		}
		return out
	}
	h := entities.New(
		entitiesStoreWithRefs{MockEntitiesStore: d.store, d: d},
		d.workSvc,
		d.authorSeries,
		d.registry,
		d.authorsCache,
		d.seriesCache,
		d.dedupCache,
		enrich,
	)
	return h, d
}

// newHandlerWithoutRefCounters builds a Handler over the BARE generated mock,
// i.e. a store that implements neither SeriesBookRefStore nor
// AuthorBookRefStore. That is the shape a narrow test double or an
// unsupported backend presents in production behind the Bleve decorator, and
// the delete handlers must FAIL CLOSED on it rather than fall back to the
// filtered getter. newHandler cannot express this: it always wraps the mock.
func newHandlerWithoutRefCounters(t *testing.T) (*entities.Handler, *deps) {
	t.Helper()
	d := &deps{
		store:        entitiesmocks.NewMockEntitiesStore(t),
		workSvc:      entitiesmocks.NewMockWorkService(t),
		authorSeries: entitiesmocks.NewMockAuthorSeriesService(t),
		registry:     entitiesmocks.NewMockOperationsRegistry(t),
		authorsCache: cache.NewWithLimit[*audiobooks.AuthorWithCountListResponse]("authors-test", time.Hour, 1),
		seriesCache:  cache.NewWithLimit[*audiobooks.SeriesWithCountsResponse]("series-test", time.Hour, 1),
		dedupCache:   cache.NewWithLimit[gin.H]("dedup-test", time.Hour, 16),
	}
	h := entities.New(
		d.store,
		d.workSvc,
		d.authorSeries,
		d.registry,
		d.authorsCache,
		d.seriesCache,
		d.dedupCache,
		func(books []database.Book) []any { return make([]any, len(books)) },
	)
	return h, d
}

// newCtx builds a gin test context with optional JSON body + path params.
func newCtx(method, path, body string, params gin.Params) (*gin.Context, *httptest.ResponseRecorder) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	var req *http.Request
	if body != "" {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	} else {
		req = httptest.NewRequest(method, path, nil)
	}
	c, _ := gin.CreateTestContext(w)
	c.Request = req
	c.Params = params
	// The server's audience middleware puts the caller's audience on every
	// request; these tests are the owner's, who sees every book.
	c.Request = c.Request.WithContext(audience.WithResolver(c.Request.Context(), func() audience.Audience { return audience.Everything }))
	return c, w
}

func idParam(v string) gin.Params { return gin.Params{{Key: "id", Value: v}} }

// expectModifyBook scripts ModifyBook(seed.ID) over a copy of seed, the way the
// store runs it: the callback mutates the stored row under its lock. It returns
// where the written row lands; *result stays nil when the callback skipped the
// write (database.ErrSkipBookWrite) or was never called.
func expectModifyBook(d *deps, seed *database.Book) **database.Book {
	var wrote *database.Book
	d.store.EXPECT().ModifyBook(seed.ID, mock.Anything).
		RunAndReturn(func(_ string, fn func(*database.Book) error) (*database.Book, error) {
			b := *seed
			if err := fn(&b); err != nil {
				if errors.Is(err, database.ErrSkipBookWrite) {
					return &b, nil
				}
				return nil, err
			}
			wrote = &b
			return &b, nil
		})
	return &wrote
}

// ── Works ──────────────────────────────────────────────────────────────────

func TestListWorks(t *testing.T) {
	h, d := newHandler(t)
	d.workSvc.EXPECT().ListWorks().Return(&work.WorkListResponse{Items: []database.Work{{ID: "w1"}}, Count: 1}, nil)
	c, w := newCtx(http.MethodGet, "/works", "", nil)
	h.ListWorks(c)
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestListWorks_Error(t *testing.T) {
	h, d := newHandler(t)
	d.workSvc.EXPECT().ListWorks().Return(nil, assert.AnError)
	c, w := newCtx(http.MethodGet, "/works", "", nil)
	h.ListWorks(c)
	assert.Equal(t, http.StatusInternalServerError, w.Code)
}

func TestCreateWork(t *testing.T) {
	h, d := newHandler(t)
	d.workSvc.EXPECT().CreateWork(mock.Anything).Return(&database.Work{ID: "w1", Title: "T"}, nil)
	c, w := newCtx(http.MethodPost, "/works", `{"title":"T"}`, nil)
	h.CreateWork(c)
	assert.Equal(t, http.StatusCreated, w.Code)
}

func TestCreateWork_BadJSON(t *testing.T) {
	h, _ := newHandler(t)
	c, w := newCtx(http.MethodPost, "/works", `{bad`, nil)
	h.CreateWork(c)
	assert.Equal(t, http.StatusBadRequest, w.Code)
}

func TestGetWork(t *testing.T) {
	h, d := newHandler(t)
	d.workSvc.EXPECT().GetWork("w1").Return(&database.Work{ID: "w1"}, nil)
	c, w := newCtx(http.MethodGet, "/works/w1", "", idParam("w1"))
	h.GetWork(c)
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestGetWork_NotFound(t *testing.T) {
	h, d := newHandler(t)
	d.workSvc.EXPECT().GetWork("w1").Return(nil, assert.AnError)
	c, w := newCtx(http.MethodGet, "/works/w1", "", idParam("w1"))
	h.GetWork(c)
	assert.Equal(t, http.StatusNotFound, w.Code)
}

func TestUpdateWork(t *testing.T) {
	h, d := newHandler(t)
	d.workSvc.EXPECT().UpdateWork("w1", mock.Anything).Return(&database.Work{ID: "w1", Title: "T"}, nil)
	c, w := newCtx(http.MethodPut, "/works/w1", `{"title":"T"}`, idParam("w1"))
	h.UpdateWork(c)
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestUpdateWork_EmptyTitle(t *testing.T) {
	h, _ := newHandler(t)
	c, w := newCtx(http.MethodPut, "/works/w1", `{"title":"  "}`, idParam("w1"))
	h.UpdateWork(c)
	assert.Equal(t, http.StatusBadRequest, w.Code)
}

func TestUpdateWork_NotFound(t *testing.T) {
	h, d := newHandler(t)
	d.workSvc.EXPECT().UpdateWork("w1", mock.Anything).Return(nil, errString("work not found"))
	c, w := newCtx(http.MethodPut, "/works/w1", `{"title":"T"}`, idParam("w1"))
	h.UpdateWork(c)
	assert.Equal(t, http.StatusNotFound, w.Code)
}

func TestDeleteWork(t *testing.T) {
	h, d := newHandler(t)
	d.workSvc.EXPECT().DeleteWork("w1").Return(nil)
	c, w := newCtx(http.MethodDelete, "/works/w1", "", idParam("w1"))
	h.DeleteWork(c)
	assert.Equal(t, http.StatusNoContent, w.Code)
}

func TestDeleteWork_NotFound(t *testing.T) {
	h, d := newHandler(t)
	d.workSvc.EXPECT().DeleteWork("w1").Return(errString("work not found"))
	c, w := newCtx(http.MethodDelete, "/works/w1", "", idParam("w1"))
	h.DeleteWork(c)
	assert.Equal(t, http.StatusNotFound, w.Code)
}

func TestListWorkBooks(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().GetBooksByWorkID("w1").Return([]database.Book{{ID: "b1"}}, nil)
	c, w := newCtx(http.MethodGet, "/works/w1/books", "", idParam("w1"))
	h.ListWorkBooks(c)
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestListWork(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().GetAllWorks().Return([]database.Work{{ID: "w1", Title: "T"}}, nil)
	d.store.EXPECT().GetAllWorkBookCounts().Return(map[string]int{"w1": 2}, nil)
	d.store.EXPECT().GetBooksByWorkID("w1").Return([]database.Book{{ID: "b1"}}, nil)
	c, w := newCtx(http.MethodGet, "/work", "", nil)
	h.ListWork(c)
	assert.Equal(t, http.StatusOK, w.Code)
}

// A work whose books cannot be read must fail the page. Before 2026-09-12 the
// error was replaced with an empty slice and the work was listed with no books.
func TestListWork_BookReadErrorFailsPage(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().GetAllWorks().Return([]database.Work{{ID: "w1", Title: "T"}}, nil)
	d.store.EXPECT().GetAllWorkBookCounts().Return(map[string]int{"w1": 2}, nil)
	d.store.EXPECT().GetBooksByWorkID("w1").Return(nil, assert.AnError)
	c, w := newCtx(http.MethodGet, "/work", "", nil)
	h.ListWork(c)
	assert.Equal(t, http.StatusInternalServerError, w.Code)
}

func TestGetWorkStats(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().GetAllWorks().Return([]database.Work{{ID: "w1"}, {ID: "w2"}}, nil)
	d.store.EXPECT().GetAllWorkBookCounts().Return(map[string]int{"w1": 3, "w2": 1}, nil)
	c, w := newCtx(http.MethodGet, "/work/stats", "", nil)
	h.GetWorkStats(c)
	assert.Equal(t, http.StatusOK, w.Code)
}

// ── Authors ──────────────────────────────────────────────────────────────

func TestListAuthors(t *testing.T) {
	h, d := newHandler(t)
	d.authorSeries.EXPECT().ListAuthorsWithCounts().Return(&audiobooks.AuthorWithCountListResponse{Count: 1}, nil)
	c, w := newCtx(http.MethodGet, "/authors", "", nil)
	h.ListAuthors(c)
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestListAuthors_Cached(t *testing.T) {
	h, d := newHandler(t)
	d.authorsCache.Set("all", &audiobooks.AuthorWithCountListResponse{Count: 7})
	c, w := newCtx(http.MethodGet, "/authors", "", nil)
	h.ListAuthors(c) // no service call expected
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestCountAuthors(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().CountAuthors().Return(42, nil)
	c, w := newCtx(http.MethodGet, "/authors/count", "", nil)
	h.CountAuthors(c)
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestRenameAuthor(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().UpdateAuthorName(5, "New Name").Return(nil)
	c, w := newCtx(http.MethodPut, "/authors/5/name", `{"name":"New Name"}`, idParam("5"))
	h.RenameAuthor(c)
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestRenameAuthor_BadID(t *testing.T) {
	h, _ := newHandler(t)
	c, w := newCtx(http.MethodPut, "/authors/x/name", `{"name":"N"}`, idParam("x"))
	h.RenameAuthor(c)
	assert.Equal(t, http.StatusBadRequest, w.Code)
}

func TestSplitCompositeAuthor(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().GetAuthorByID(5).Return(&database.Author{ID: 5, Name: "A / B"}, nil)
	d.store.EXPECT().GetAuthorByName("A").Return(nil, errString("not found"))
	d.store.EXPECT().CreateAuthor("A").Return(&database.Author{ID: 10, Name: "A"}, nil)
	d.store.EXPECT().GetAuthorByName("B").Return(nil, errString("not found"))
	d.store.EXPECT().CreateAuthor("B").Return(&database.Author{ID: 11, Name: "B"}, nil)
	d.store.EXPECT().GetBooksByAuthorIDForRelinkCore(5).Return([]database.BookCore{}, nil)
	d.store.EXPECT().DeleteAuthor(5).Return(nil)
	// Provide explicit names so the split is deterministic (not dependent on the
	// dedup auto-detect heuristic).
	c, w := newCtx(http.MethodPost, "/authors/5/split", `{"names":["A","B"]}`, idParam("5"))
	h.SplitCompositeAuthor(c)
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestSplitCompositeAuthor_NotComposite(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().GetAuthorByID(5).Return(&database.Author{ID: 5, Name: "Solo"}, nil)
	c, w := newCtx(http.MethodPost, "/authors/5/split", `{}`, idParam("5"))
	h.SplitCompositeAuthor(c)
	assert.Equal(t, http.StatusBadRequest, w.Code)
}

func TestMergeAuthors(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().GetAuthorByID(1).Return(&database.Author{ID: 1, Name: "Keep"}, nil)
	d.registry.EXPECT().EnqueueOp(mock.Anything, "entities.author-merge", mock.Anything).Return("v2op1", nil)
	c, w := newCtx(http.MethodPost, "/authors/merge", `{"keep_id":1,"merge_ids":[2,3]}`, nil)
	h.MergeAuthors(c)
	assert.Equal(t, http.StatusAccepted, w.Code)

	// The id in the body must be the id EnqueueOp returned. The UI feeds it
	// straight to getOperationStatus, which reads /operations/v2/:id — returning
	// anything else 404s there and surfaces as "Failed to merge" for a merge
	// that actually succeeded.
	assert.Contains(t, w.Body.String(), `"id":"v2op1"`)
}

// honor_locks is optional and passed through as sent: absent stays absent (the op
// reads that as TRUE), an explicit false reaches the op as false.
func TestMergeAuthors_PassesHonorLocksThrough(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		want func(*bool) bool
	}{
		"absent":   {`{"keep_id":1,"merge_ids":[2]}`, func(b *bool) bool { return b == nil }},
		"explicit": {`{"keep_id":1,"merge_ids":[2],"honor_locks":false}`, func(b *bool) bool { return b != nil && !*b }},
	} {
		t.Run(name, func(t *testing.T) {
			h, d := newHandler(t)
			d.store.EXPECT().GetAuthorByID(1).Return(&database.Author{ID: 1, Name: "Keep"}, nil)
			d.registry.EXPECT().EnqueueOp(mock.Anything, "entities.author-merge",
				mock.MatchedBy(func(p entities.AuthorMergeOpParams) bool {
					return p.KeepID == 1 && len(p.MergeIDs) == 1 && p.KeepName == "Keep" && tc.want(p.HonorLocks)
				})).Return("v2op1", nil)
			c, w := newCtx(http.MethodPost, "/authors/merge", tc.body, nil)
			h.MergeAuthors(c)
			assert.Equal(t, http.StatusAccepted, w.Code)
		})
	}
}

func TestMergeAuthors_EmptyMergeIDs(t *testing.T) {
	h, _ := newHandler(t)
	c, w := newCtx(http.MethodPost, "/authors/merge", `{"keep_id":1,"merge_ids":[]}`, nil)
	h.MergeAuthors(c)
	assert.Equal(t, http.StatusBadRequest, w.Code)
}

// TestDeleteAuthor is the POSITIVE CONTROL for the unfiltered guard: an author
// referenced by nothing must STILL be deletable. Without it, a guard that
// refuses every delete would pass every negative test below while silently
// turning DELETE /authors/:id into a no-op.
func TestDeleteAuthor(t *testing.T) {
	h, d := newHandler(t)
	// Referenced by nothing in any state.
	d.store.EXPECT().DeleteAuthor(5).Return(nil)
	c, w := newCtx(http.MethodDelete, "/authors/5", "", idParam("5"))
	h.DeleteAuthor(c)
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestDeleteAuthor_HasBooks(t *testing.T) {
	h, d := newHandler(t)
	// One reference refuses the delete. It deliberately does not matter whether
	// that book is live, trashed, a non-primary version, or attached only
	// through the book_authors junction — blindness to those is the whole bug:
	// the author's name lives only in the row being deleted.
	// No DeleteAuthor expectation: calling it at all fails the mock.
	d.authorRefCounts = map[int]int{5: 1}
	c, w := newCtx(http.MethodDelete, "/authors/5", "", idParam("5"))
	h.DeleteAuthor(c)
	assert.Equal(t, http.StatusConflict, w.Code)
}

// TestDeleteAuthor_FailsClosedWhenStoreLacksRefCounter pins the fail-closed
// contract. A store that cannot answer the UNFILTERED question must make the
// delete refuse — never fall back to the filtered getter, because that fallback
// IS the bug and it fails silently, reporting success while stranding books.
//
// It is built WITHOUT the entitiesStoreWithRefs wrapper on purpose: newHandler
// always supplies the capability, so a test written through it could never
// reach this path.
func TestDeleteAuthor_FailsClosedWhenStoreLacksRefCounter(t *testing.T) {
	h, _ := newHandlerWithoutRefCounters(t)
	// No DeleteAuthor expectation: a fallback to the filtered count would call
	// it and fail the mock.
	c, w := newCtx(http.MethodDelete, "/authors/5", "", idParam("5"))
	h.DeleteAuthor(c)
	assert.Equal(t, http.StatusInternalServerError, w.Code)
}

// TestBulkDeleteAuthors_FailsClosedWhenStoreLacksRefCounter — the bulk path is
// an independent call site and gets its own assertion.
func TestBulkDeleteAuthors_FailsClosedWhenStoreLacksRefCounter(t *testing.T) {
	h, _ := newHandlerWithoutRefCounters(t)
	c, w := newCtx(http.MethodPost, "/authors/bulk-delete", `{"ids":[1,2]}`, nil)
	h.BulkDeleteAuthors(c)
	assert.Equal(t, http.StatusInternalServerError, w.Code)
}

func TestBulkDeleteAuthors(t *testing.T) {
	h, d := newHandler(t)
	d.authorRefCounts = map[int]int{2: 1} // author 1 unreferenced, author 2 referenced
	d.store.EXPECT().DeleteAuthor(1).Return(nil)
	// No DeleteAuthor(2) expectation: calling it at all fails the mock.
	c, w := newCtx(http.MethodPost, "/authors/bulk-delete", `{"ids":[1,2]}`, nil)
	h.BulkDeleteAuthors(c)
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), `"deleted":1`)
	assert.Contains(t, w.Body.String(), `"skipped":1`)
}

// TestBulkDeleteAuthors_SkipsReferencedAuthor is the regression case: an author
// the display counter calls empty because its only book is trashed,
// non-primary, or a junction-only co-author credit must NOT be deleted.
func TestBulkDeleteAuthors_SkipsReferencedAuthor(t *testing.T) {
	h, d := newHandler(t)
	d.authorRefCounts = map[int]int{1: 1}
	// No DeleteAuthor expectation: calling it at all fails the mock.
	c, w := newCtx(http.MethodPost, "/authors/bulk-delete", `{"ids":[1]}`, nil)
	h.BulkDeleteAuthors(c)
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), `"skipped":1`)
	assert.Contains(t, w.Body.String(), `"deleted":0`)
}

func TestBulkDeleteAuthors_BadJSON(t *testing.T) {
	h, _ := newHandler(t)
	c, w := newCtx(http.MethodPost, "/authors/bulk-delete", `{`, nil)
	h.BulkDeleteAuthors(c)
	assert.Equal(t, http.StatusBadRequest, w.Code)
}

func TestGetAuthorBooks(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().GetBooksByAuthorIDCore(5).Return([]database.BookCore{{ID: "b1"}, {ID: "b2"}}, nil)
	c, w := newCtx(http.MethodGet, "/authors/5/books", "", idParam("5"))
	h.GetAuthorBooks(c)
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, 1, d.enrichCalls)
}

func TestGetAuthor(t *testing.T) {
	h, d := newHandler(t)
	// No ListAuthorsWithCounts expectation: with no cached list, one author must
	// not cost the whole library's aggregates (#5877).
	d.authorSeries.EXPECT().AuthorWithCounts(5, audience.Everything).Return(
		&audiobooks.AuthorWithCount{ID: 5, Name: "Right Author", BookCount: 3, FileCount: 9}, nil)
	c, w := newCtx(http.MethodGet, "/authors/5", "", idParam("5"))
	h.GetAuthor(c)
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), "Right Author")
	assert.Zero(t, d.authorsCache.Len(), "one author's row is not the list")
}

func TestGetAuthor_NotFound(t *testing.T) {
	h, d := newHandler(t)
	d.authorSeries.EXPECT().AuthorWithCounts(5, audience.Everything).Return(nil, nil)
	c, w := newCtx(http.MethodGet, "/authors/5", "", idParam("5"))
	h.GetAuthor(c)
	assert.Equal(t, http.StatusNotFound, w.Code)
}

func TestGetAuthor_StoreError(t *testing.T) {
	h, d := newHandler(t)
	d.authorSeries.EXPECT().AuthorWithCounts(5, audience.Everything).Return(nil, errors.New("boom"))
	c, w := newCtx(http.MethodGet, "/authors/5", "", idParam("5"))
	h.GetAuthor(c)
	assert.Equal(t, http.StatusInternalServerError, w.Code)
}

func TestGetAuthor_BadID(t *testing.T) {
	h, _ := newHandler(t)
	c, w := newCtx(http.MethodGet, "/authors/abc", "", idParam("abc"))
	h.GetAuthor(c)
	assert.Equal(t, http.StatusBadRequest, w.Code)
}

func TestGetAuthor_ServesFromTheSameCacheAsTheList(t *testing.T) {
	h, d := newHandler(t)
	// No service call is expected: if GetAuthor built its own aggregate instead
	// of reading the shared cache, the counts it reports could drift from the
	// ones the Authors list shows.
	d.authorsCache.Set("all", &audiobooks.AuthorWithCountListResponse{
		Items: []audiobooks.AuthorWithCount{{ID: 5, Name: "Cached Author", BookCount: 11}},
		Count: 1,
	})
	c, w := newCtx(http.MethodGet, "/authors/5", "", idParam("5"))
	h.GetAuthor(c)
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), "Cached Author")
	assert.Contains(t, w.Body.String(), "11")
}

func TestGetAuthorAliases(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().GetAuthorAliases(5).Return([]database.AuthorAlias{{ID: 1}}, nil)
	c, w := newCtx(http.MethodGet, "/authors/5/aliases", "", idParam("5"))
	h.GetAuthorAliases(c)
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestCreateAuthorAlias(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().CreateAuthorAlias(5, "Pen Name", "alias").Return(&database.AuthorAlias{ID: 9}, nil)
	c, w := newCtx(http.MethodPost, "/authors/5/aliases", `{"alias_name":"Pen Name"}`, idParam("5"))
	h.CreateAuthorAlias(c)
	assert.Equal(t, http.StatusCreated, w.Code)
}

func TestCreateAuthorAlias_MissingName(t *testing.T) {
	h, _ := newHandler(t)
	c, w := newCtx(http.MethodPost, "/authors/5/aliases", `{"alias_name":""}`, idParam("5"))
	h.CreateAuthorAlias(c)
	assert.Equal(t, http.StatusBadRequest, w.Code)
}

func TestDeleteAuthorAlias(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().DeleteAuthorAlias(9).Return(nil)
	c, w := newCtx(http.MethodDelete, "/authors/5/aliases/9", "", gin.Params{{Key: "aliasId", Value: "9"}})
	h.DeleteAuthorAlias(c)
	assert.Equal(t, http.StatusOK, w.Code)
}

// The route queues entities.author-reclassify and answers 202 with that op's id
// (the one /operations/v2/:id resolves), in the shape POST /authors/merge uses. It
// moves nothing itself: the mock store fails the test on any write.
func TestReclassifyAuthorAsNarrator(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().GetAuthorByID(5).Return(&database.Author{ID: 5, Name: "Reader"}, nil)
	d.registry.EXPECT().EnqueueOp(mock.Anything, "entities.author-reclassify", entities.AuthorReclassifyOpParams{AuthorID: 5}).
		Return("v2op-reclass", nil)
	c, w := newCtx(http.MethodPost, "/authors/5/reclassify-as-narrator", "", idParam("5"))
	h.ReclassifyAuthorAsNarrator(c)
	require.Equal(t, http.StatusAccepted, w.Code)

	var resp struct {
		Data struct {
			ID     string `json:"id"`
			Type   string `json:"type"`
			Status string `json:"status"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, "v2op-reclass", resp.Data.ID)
	assert.Equal(t, "entities.author-reclassify", resp.Data.Type)
	assert.Equal(t, "queued", resp.Data.Status)
}

func TestReclassifyAuthorAsNarrator_EnqueueFailureIs500(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().GetAuthorByID(5).Return(&database.Author{ID: 5, Name: "Reader"}, nil)
	d.registry.EXPECT().EnqueueOp(mock.Anything, "entities.author-reclassify", mock.Anything).Return("", fmt.Errorf("queue full"))
	c, w := newCtx(http.MethodPost, "/authors/5/reclassify-as-narrator", "", idParam("5"))
	h.ReclassifyAuthorAsNarrator(c)
	assert.Equal(t, http.StatusInternalServerError, w.Code)
}

func TestReclassifyAuthorAsNarrator_MissingAuthorIs404AndQueuesNothing(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().GetAuthorByID(5).Return(nil, errString("missing"))
	c, w := newCtx(http.MethodPost, "/authors/5/reclassify-as-narrator", "", idParam("5"))
	h.ReclassifyAuthorAsNarrator(c)
	assert.Equal(t, http.StatusNotFound, w.Code)
}

func TestReclassifyAuthorAsNarrator_BadIDIs400(t *testing.T) {
	h, _ := newHandler(t)
	c, w := newCtx(http.MethodPost, "/authors/x/reclassify-as-narrator", "", idParam("x"))
	h.ReclassifyAuthorAsNarrator(c)
	assert.Equal(t, http.StatusBadRequest, w.Code)
}

// The body of the move is exercised directly: the op calls it.
func TestReclassifyAuthorAsNarrator_NoBooksDeletesTheAuthor(t *testing.T) {
	_, d := newHandler(t)
	d.store.EXPECT().GetAuthorByID(5).Return(&database.Author{ID: 5, Name: "Reader"}, nil)
	d.store.EXPECT().GetNarratorByName("Reader").Return(nil, errString("not found"))
	d.store.EXPECT().CreateNarrator("Reader").Return(&database.Narrator{ID: 3, Name: "Reader"}, nil)
	d.store.EXPECT().GetBooksByAuthorIDForRelinkCore(5).Return([]database.BookCore{}, nil)
	d.store.EXPECT().DeleteAuthor(5).Return(nil)
	out, err := entities.ReclassifyAuthorAsNarrator(d.store, 5, entities.ReclassifyOptions{})
	require.NoError(t, err)
	assert.Equal(t, 3, out.NarratorID)
}

func TestResolveProductionAuthor_NotProduction(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().GetAuthorByID(5).Return(&database.Author{ID: 5, Name: "Jane Real Author"}, nil)
	c, w := newCtx(http.MethodPost, "/authors/5/resolve-production", "", idParam("5"))
	h.ResolveProductionAuthor(c)
	assert.Equal(t, http.StatusBadRequest, w.Code)
}

func TestResolveProductionAuthor_NotFound(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().GetAuthorByID(5).Return(nil, errString("missing"))
	c, w := newCtx(http.MethodPost, "/authors/5/resolve-production", "", idParam("5"))
	h.ResolveProductionAuthor(c)
	assert.Equal(t, http.StatusNotFound, w.Code)
}

// ── Series ──────────────────────────────────────────────────────────────

func TestCountSeries(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().CountSeries().Return(11, nil)
	c, w := newCtx(http.MethodGet, "/series/count", "", nil)
	h.CountSeries(c)
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestListSeries(t *testing.T) {
	h, d := newHandler(t)
	d.authorSeries.EXPECT().ListSeriesWithCounts().Return(&audiobooks.SeriesWithCountsResponse{Count: 2}, nil)
	c, w := newCtx(http.MethodGet, "/series", "", nil)
	h.ListSeries(c)
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestListSeries_Cached(t *testing.T) {
	h, d := newHandler(t)
	d.seriesCache.Set("all", &audiobooks.SeriesWithCountsResponse{Count: 9})
	c, w := newCtx(http.MethodGet, "/series", "", nil)
	h.ListSeries(c)
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestGetSeriesBooks(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().GetBooksBySeriesIDCore(5).Return([]database.BookCore{{ID: "b1"}}, nil)
	c, w := newCtx(http.MethodGet, "/series/5/books", "", idParam("5"))
	h.GetSeriesBooks(c)
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, 1, d.enrichCalls)
}

// seriesRenameParams matches the params EnqueueOp receives by their JSON
// encoding, which is what the server-side op decodes. A tag drift between the
// two mirrored structs fails here.
func seriesRenameParams(want string) any {
	return mock.MatchedBy(func(p any) bool {
		b, err := json.Marshal(p)
		return err == nil && string(b) == want
	})
}

// PUT /series/:id/name no longer writes: it enqueues entities.series-rename
// and answers 202 with the op id. No UpdateSeriesName expectation is set, so
// a synchronous write fails the mock.
func TestRenameSeries(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().GetSeriesByID(5).Return(&database.Series{ID: 5, Name: "Old"}, nil)
	d.registry.EXPECT().EnqueueOp(mock.Anything, "entities.series-rename",
		seriesRenameParams(`{"series_id":5,"name":"New"}`)).Return("v2rename1", nil)
	c, w := newCtx(http.MethodPut, "/series/5/name", `{"name":"  New  "}`, idParam("5"))
	h.RenameSeries(c)
	assert.Equal(t, http.StatusAccepted, w.Code)
	assert.Contains(t, w.Body.String(), `"id":"v2rename1"`)
	assert.Contains(t, w.Body.String(), `"type":"entities.series-rename"`)
	assert.Contains(t, w.Body.String(), `"status":"queued"`)
}

func TestRenameSeries_EmptyName(t *testing.T) {
	h, _ := newHandler(t)
	c, w := newCtx(http.MethodPut, "/series/5/name", `{"name":"   "}`, idParam("5"))
	h.RenameSeries(c)
	assert.Equal(t, http.StatusBadRequest, w.Code)
}

func TestRenameSeries_UnknownSeries(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().GetSeriesByID(9).Return(nil, nil)
	c, w := newCtx(http.MethodPut, "/series/9/name", `{"name":"New"}`, idParam("9"))
	h.RenameSeries(c)
	assert.Equal(t, http.StatusNotFound, w.Code)
}

func TestRenameSeries_EnqueueFails(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().GetSeriesByID(5).Return(&database.Series{ID: 5, Name: "Old"}, nil)
	d.registry.EXPECT().EnqueueOp(mock.Anything, "entities.series-rename", mock.Anything).Return("", fmt.Errorf("queue full"))
	c, w := newCtx(http.MethodPut, "/series/5/name", `{"name":"New"}`, idParam("5"))
	h.RenameSeries(c)
	assert.Equal(t, http.StatusInternalServerError, w.Code)
}

func TestRenameSeries_BadID(t *testing.T) {
	h, _ := newHandler(t)
	c, w := newCtx(http.MethodPut, "/series/0/name", `{"name":"N"}`, idParam("0"))
	h.RenameSeries(c)
	assert.Equal(t, http.StatusBadRequest, w.Code)
}

func TestSplitSeries(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().GetSeriesByID(5).Return(&database.Series{ID: 5, Name: "S"}, nil)
	d.store.EXPECT().CreateSeries("S (Split)", (*int)(nil)).Return(&database.Series{ID: 6, Name: "S (Split)"}, nil)
	wrote := expectModifyBook(d, &database.Book{ID: "b1", SeriesID: new(5)})
	c, w := newCtx(http.MethodPost, "/series/5/split", `{"book_ids":["b1"]}`, idParam("5"))
	h.SplitSeries(c)
	assert.Equal(t, http.StatusOK, w.Code)
	require.NotNil(t, *wrote, "the book must be written into the new series")
	assert.Equal(t, 6, *(*wrote).SeriesID)
}

func TestSplitSeries_EmptyBookIDs(t *testing.T) {
	h, _ := newHandler(t)
	c, w := newCtx(http.MethodPost, "/series/5/split", `{"book_ids":[]}`, idParam("5"))
	h.SplitSeries(c)
	assert.Equal(t, http.StatusBadRequest, w.Code)
}

func TestDeleteEmptySeries(t *testing.T) {
	h, d := newHandler(t)
	// Referenced by nothing in any state.
	d.store.EXPECT().DeleteSeries(5).Return(nil)
	c, w := newCtx(http.MethodDelete, "/series/5", "", idParam("5"))
	h.DeleteEmptySeries(c)
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestDeleteEmptySeries_HasBooks(t *testing.T) {
	h, d := newHandler(t)
	// One reference refuses the delete. It deliberately does not matter whether
	// that book is live, trashed or a non-primary version — blindness to the
	// last two is what stranded 13,322 books behind deleted series.
	d.seriesRefCounts = map[int]int{5: 1}
	c, w := newCtx(http.MethodDelete, "/series/5", "", idParam("5"))
	h.DeleteEmptySeries(c)
	assert.Equal(t, http.StatusConflict, w.Code)
}

func TestBulkDeleteSeries(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().DeleteSeries(1).Return(nil)
	c, w := newCtx(http.MethodPost, "/series/bulk-delete", `{"ids":[1]}`, nil)
	h.BulkDeleteSeries(c)
	assert.Equal(t, http.StatusOK, w.Code)
}

// TestBulkDeleteSeries_SkipsReferencedSeries is the regression case: a series
// the display counter calls empty because its only book is trashed or a
// non-primary version must NOT be deleted.
func TestBulkDeleteSeries_SkipsReferencedSeries(t *testing.T) {
	h, d := newHandler(t)
	d.seriesRefCounts = map[int]int{1: 1}
	// No DeleteSeries expectation: calling it at all fails the mock.
	c, w := newCtx(http.MethodPost, "/series/bulk-delete", `{"ids":[1]}`, nil)
	h.BulkDeleteSeries(c)
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), `"skipped":1`)
	assert.Contains(t, w.Body.String(), `"deleted":0`)
}

// PATCH /series/:id is the same queued op as PUT /series/:id/name.
func TestUpdateSeriesName(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().GetSeriesByID(5).Return(&database.Series{ID: 5, Name: "Old"}, nil)
	d.registry.EXPECT().EnqueueOp(mock.Anything, "entities.series-rename",
		seriesRenameParams(`{"series_id":5,"name":"New"}`)).Return("v2rename2", nil)
	c, w := newCtx(http.MethodPatch, "/series/5", `{"name":"New"}`, idParam("5"))
	h.UpdateSeriesName(c)
	assert.Equal(t, http.StatusAccepted, w.Code)
	assert.Contains(t, w.Body.String(), `"id":"v2rename2"`)
}

func TestUpdateSeriesName_EmptyName(t *testing.T) {
	h, _ := newHandler(t)
	c, w := newCtx(http.MethodPatch, "/series/5", `{"name":""}`, idParam("5"))
	h.UpdateSeriesName(c)
	assert.Equal(t, http.StatusBadRequest, w.Code)
}

func TestUpdateSeriesName_UnknownSeries(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().GetSeriesByID(9).Return(nil, nil)
	c, w := newCtx(http.MethodPatch, "/series/9", `{"name":"New"}`, idParam("9"))
	h.UpdateSeriesName(c)
	assert.Equal(t, http.StatusNotFound, w.Code)
}

func TestUpdateSeriesName_BadID(t *testing.T) {
	h, _ := newHandler(t)
	c, w := newCtx(http.MethodPatch, "/series/x", `{"name":"N"}`, idParam("x"))
	h.UpdateSeriesName(c)
	assert.Equal(t, http.StatusBadRequest, w.Code)
}

// ── Narrators ──────────────────────────────────────────────────────────────

func TestListNarrators(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().ListNarrators().Return([]database.Narrator{{ID: 1}}, nil)
	c, w := newCtx(http.MethodGet, "/narrators", "", nil)
	h.ListNarrators(c)
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestCountNarrators(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().ListNarrators().Return([]database.Narrator{{ID: 1}, {ID: 2}}, nil)
	c, w := newCtx(http.MethodGet, "/narrators/count", "", nil)
	h.CountNarrators(c)
	assert.Equal(t, http.StatusOK, w.Code)
}

// ── helpers ──────────────────────────────────────────────────────────────

type errString string

func (e errString) Error() string { return string(e) }

// ── Authors paging ───────────────────────────────────────────────────────
//
// 🔴 GET /authors ignored limit and offset entirely: on the production library
// `?limit=5` returned all 9,203 authors — about 765 KB — exactly like
// `?limit=1000`. Every page view paid for the whole list.

// authorsFixture builds a response with n synthetic authors.
func authorsFixture(n int) *audiobooks.AuthorWithCountListResponse {
	items := make([]audiobooks.AuthorWithCount, n)
	for i := range items {
		items[i].ID = i + 1
		items[i].Name = fmt.Sprintf("Author %03d", i+1)
	}
	return &audiobooks.AuthorWithCountListResponse{Items: items, Count: n}
}

func decodeAuthors(t *testing.T, w *httptest.ResponseRecorder) (items []map[string]any, count int) {
	t.Helper()
	var body struct {
		Data struct {
			Items []map[string]any `json:"items"`
			Count int              `json:"count"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	return body.Data.Items, body.Data.Count
}

func TestListAuthors_HonoursLimit(t *testing.T) {
	h, d := newHandler(t)
	d.authorsCache.Set("all", authorsFixture(50))
	c, w := newCtx(http.MethodGet, "/authors?limit=5", "", nil)
	h.ListAuthors(c)
	assert.Equal(t, http.StatusOK, w.Code)

	items, count := decodeAuthors(t, w)
	assert.Len(t, items, 5, "limit=5 must return 5 authors, not the whole list")
	assert.Equal(t, 50, count, "count must stay the FULL total so a client knows how much is left")
	assert.Equal(t, "Author 001", items[0]["name"])
}

func TestListAuthors_HonoursOffset(t *testing.T) {
	h, d := newHandler(t)
	d.authorsCache.Set("all", authorsFixture(50))
	c, w := newCtx(http.MethodGet, "/authors?limit=3&offset=10", "", nil)
	h.ListAuthors(c)

	items, count := decodeAuthors(t, w)
	require.Len(t, items, 3)
	assert.Equal(t, 50, count)
	assert.Equal(t, "Author 011", items[0]["name"], "offset=10 must skip the first ten")
}

// 🔑 BACKWARD COMPATIBILITY. The current UI fetches this endpoint with no
// parameters and expects every author. Defaulting to a page size here would
// silently truncate it, so an absent limit must still return the whole list.
func TestListAuthors_NoParamsStillReturnsEverything(t *testing.T) {
	h, d := newHandler(t)
	d.authorsCache.Set("all", authorsFixture(50))
	c, w := newCtx(http.MethodGet, "/authors", "", nil)
	h.ListAuthors(c)

	items, count := decodeAuthors(t, w)
	assert.Len(t, items, 50, "an unpaged request must still return everything")
	assert.Equal(t, 50, count)
}

// An offset past the end is an empty page, not a panic or a wrapped slice.
func TestListAuthors_OffsetBeyondEndIsEmpty(t *testing.T) {
	h, d := newHandler(t)
	d.authorsCache.Set("all", authorsFixture(10))
	c, w := newCtx(http.MethodGet, "/authors?offset=999&limit=5", "", nil)
	h.ListAuthors(c)

	items, count := decodeAuthors(t, w)
	assert.Empty(t, items)
	assert.Equal(t, 10, count)
}

// A limit larger than the set returns the set, not a slice-out-of-range panic.
func TestListAuthors_LimitBeyondEndIsClamped(t *testing.T) {
	h, d := newHandler(t)
	d.authorsCache.Set("all", authorsFixture(4))
	c, w := newCtx(http.MethodGet, "/authors?limit=100", "", nil)
	h.ListAuthors(c)

	items, _ := decodeAuthors(t, w)
	assert.Len(t, items, 4)
}

// Unparseable values are ignored rather than erroring, matching the other list
// endpoints -- a bad limit must not turn a working page into a 400.
func TestListAuthors_IgnoresUnparseableParams(t *testing.T) {
	h, d := newHandler(t)
	d.authorsCache.Set("all", authorsFixture(6))
	c, w := newCtx(http.MethodGet, "/authors?limit=abc&offset=xyz", "", nil)
	h.ListAuthors(c)
	assert.Equal(t, http.StatusOK, w.Code)
	items, _ := decodeAuthors(t, w)
	assert.Len(t, items, 6)
}

// A NEGATIVE window is a pager that underflowed, not noise: it is a 400 on both
// list endpoints, never a page nobody asked for and never a negative slice index.
func TestListAuthorsAndSeries_RejectNegativeWindow(t *testing.T) {
	for _, path := range []string{"offset=-1", "limit=-1", "limit=5&offset=-3"} {
		h, d := newHandler(t)
		d.authorsCache.Set("all", authorsFixture(6))
		d.seriesCache.Set("all", batmanSeriesFixture())
		c, w := newCtx(http.MethodGet, "/authors?"+path, "", nil)
		h.ListAuthors(c)
		assert.Equal(t, http.StatusBadRequest, w.Code, "authors "+path)
		c, w = newCtx(http.MethodGet, "/series?"+path, "", nil)
		h.ListSeries(c)
		assert.Equal(t, http.StatusBadRequest, w.Code, "series "+path)
	}
}

// A limit of MaxInt must not overflow start+limit, and an offset past the end is
// an empty page, on both endpoints.
func TestListAuthorsAndSeries_HugeLimitAndOffsetPastEnd(t *testing.T) {
	h, d := newHandler(t)
	d.authorsCache.Set("all", batmanAuthorsFixture())
	d.seriesCache.Set("all", batmanSeriesFixture())
	huge := strconv.Itoa(math.MaxInt)

	c, w := newCtx(http.MethodGet, "/authors?offset=2&limit="+huge, "", nil)
	h.ListAuthors(c)
	require.Equal(t, http.StatusOK, w.Code)
	items, _ := decodeAuthors(t, w)
	assert.Len(t, items, 3, "offset 2 of 5 with an unbounded limit is the tail")

	c, w = newCtx(http.MethodGet, "/series?offset="+huge+"&limit=2", "", nil)
	h.ListSeries(c)
	require.Equal(t, http.StatusOK, w.Code)
	items, _ = decodeAuthors(t, w)
	assert.Empty(t, items)

	c, w = newCtx(http.MethodGet, "/series?offset=6&limit=2", "", nil)
	h.ListSeries(c)
	items, _ = decodeAuthors(t, w)
	assert.Empty(t, items, "offset 6 > 5 rows")
}

// ── Authors / series search, filter, sort (WEB-01 / WEB-02) ──────────────
//
// The pages used to download the whole table and search, filter, sort and page
// it in the browser. These pin the server doing it, on a Batman fixture.

func batmanAuthorsFixture() *audiobooks.AuthorWithCountListResponse {
	alias := func(id, authorID int, name string) database.AuthorAlias {
		return database.AuthorAlias{ID: id, AuthorID: authorID, AliasName: name, AliasType: "alias"}
	}
	items := []audiobooks.AuthorWithCount{
		{ID: 1, Name: "Bruce Wayne", BookCount: 4, Aliases: []database.AuthorAlias{alias(1, 1, "The Dark Knight")}},
		{ID: 2, Name: "Alfred Pennyworth", BookCount: 2, Aliases: []database.AuthorAlias{}},
		{ID: 3, Name: "Selina Kyle", BookCount: 0, Aliases: []database.AuthorAlias{alias(2, 3, "Catwoman")}},
		{ID: 4, Name: "Dick Grayson", BookCount: 3, Aliases: []database.AuthorAlias{}},
		{ID: 5, Name: "Barbara Gordon", BookCount: 0, Aliases: []database.AuthorAlias{}},
	}
	return &audiobooks.AuthorWithCountListResponse{Items: items, Count: len(items), Total: len(items)}
}

func authorNames(items []map[string]any) []string {
	out := make([]string, len(items))
	for i, it := range items {
		out[i], _ = it["name"].(string)
	}
	return out
}

func decodeListTotals(t *testing.T, w *httptest.ResponseRecorder) (count, total int) {
	t.Helper()
	var body struct {
		Data struct {
			Count int `json:"count"`
			Total int `json:"total"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	return body.Data.Count, body.Data.Total
}

func TestListAuthors_SortsAndPagesOnTheServer(t *testing.T) {
	h, d := newHandler(t)
	d.authorsCache.Set("all", batmanAuthorsFixture())

	// Name descending: Selina Kyle, Dick Grayson, Bruce Wayne, Barbara Gordon,
	// Alfred Pennyworth. Page 2 of size 2 is the third and fourth.
	c, w := newCtx(http.MethodGet, "/authors?sort=name&order=desc&limit=2&offset=2", "", nil)
	h.ListAuthors(c)
	require.Equal(t, http.StatusOK, w.Code)
	items, _ := decodeAuthors(t, w)
	assert.Equal(t, []string{"Bruce Wayne", "Barbara Gordon"}, authorNames(items))
	count, total := decodeListTotals(t, w)
	assert.Equal(t, 5, count)
	assert.Equal(t, 5, total)
}

func TestListAuthors_SortByBookCountDescendingIsServerSide(t *testing.T) {
	h, d := newHandler(t)
	d.authorsCache.Set("all", batmanAuthorsFixture())
	c, w := newCtx(http.MethodGet, "/authors?sort=book_count&order=desc&limit=3", "", nil)
	h.ListAuthors(c)
	items, _ := decodeAuthors(t, w)
	assert.Equal(t, []string{"Bruce Wayne", "Dick Grayson", "Alfred Pennyworth"}, authorNames(items))
}

func TestListAuthors_SearchMatchesAliasAndCountsMatches(t *testing.T) {
	h, d := newHandler(t)
	d.authorsCache.Set("all", batmanAuthorsFixture())
	c, w := newCtx(http.MethodGet, "/authors?q=cat&limit=25", "", nil)
	h.ListAuthors(c)
	items, _ := decodeAuthors(t, w)
	assert.Equal(t, []string{"Selina Kyle"}, authorNames(items), "the alias Catwoman finds Selina Kyle")
	count, total := decodeListTotals(t, w)
	assert.Equal(t, 1, count, "count is the matches, not the table")
	assert.Equal(t, 5, total, "total is the whole table")
}

func TestListAuthors_FilterZeroBooks(t *testing.T) {
	h, d := newHandler(t)
	d.authorsCache.Set("all", batmanAuthorsFixture())
	c, w := newCtx(http.MethodGet, "/authors?filter=zero_books&sort=name&limit=25", "", nil)
	h.ListAuthors(c)
	items, _ := decodeAuthors(t, w)
	assert.Equal(t, []string{"Barbara Gordon", "Selina Kyle"}, authorNames(items))

	c, w = newCtx(http.MethodGet, "/authors?filter=with_books&limit=25", "", nil)
	h.ListAuthors(c)
	items, _ = decodeAuthors(t, w)
	assert.Len(t, items, 3)
}

func TestListAuthors_RejectsUnknownSortFilterOrder(t *testing.T) {
	for _, path := range []string{
		"/authors?sort=created_at",
		"/authors?filter=empty",
		"/authors?sort=name&order=sideways",
	} {
		h, d := newHandler(t)
		d.authorsCache.Set("all", batmanAuthorsFixture())
		c, w := newCtx(http.MethodGet, path, "", nil)
		h.ListAuthors(c)
		assert.Equal(t, http.StatusBadRequest, w.Code, path)
	}
}

// Sorting a request must not reorder the cached list every other request reads.
func TestListAuthors_SortDoesNotReorderTheCache(t *testing.T) {
	h, d := newHandler(t)
	d.authorsCache.Set("all", batmanAuthorsFixture())
	c, w := newCtx(http.MethodGet, "/authors?sort=name&order=desc&limit=5", "", nil)
	h.ListAuthors(c)
	require.Equal(t, http.StatusOK, w.Code)

	c, w = newCtx(http.MethodGet, "/authors", "", nil)
	h.ListAuthors(c)
	items, _ := decodeAuthors(t, w)
	assert.Equal(t, []string{"Bruce Wayne", "Alfred Pennyworth", "Selina Kyle", "Dick Grayson", "Barbara Gordon"}, authorNames(items))
}

func batmanSeriesFixture() *audiobooks.SeriesWithCountsResponse {
	return &audiobooks.SeriesWithCountsResponse{Items: []audiobooks.SeriesWithCount{
		{ID: 1, Name: "Year One", BookCount: 1, AuthorName: "Frank Miller"},
		{ID: 2, Name: "The Long Halloween", BookCount: 3, AuthorName: "Jeph Loeb"},
		{ID: 3, Name: "Hush", BookCount: 0, AuthorName: "Jeph Loeb"},
		{ID: 4, Name: "Knightfall", BookCount: 3},
		{ID: 5, Name: "Court of Owls", BookCount: 0, AuthorName: "Scott Snyder"},
	}, Count: 5, Total: 5}
}

func TestListSeries_PagesSortsFiltersAndSearchesOnTheServer(t *testing.T) {
	h, d := newHandler(t)
	d.seriesCache.Set("all", batmanSeriesFixture())

	c, w := newCtx(http.MethodGet, "/series?filter=with_books&sort=name&limit=2&offset=0", "", nil)
	h.ListSeries(c)
	require.Equal(t, http.StatusOK, w.Code)
	items, _ := decodeAuthors(t, w)
	assert.Equal(t, []string{"Knightfall", "The Long Halloween"}, authorNames(items))
	count, total := decodeListTotals(t, w)
	assert.Equal(t, 3, count)
	assert.Equal(t, 5, total)

	c, w = newCtx(http.MethodGet, "/series?filter=with_books&sort=name&limit=2&offset=2", "", nil)
	h.ListSeries(c)
	items, _ = decodeAuthors(t, w)
	assert.Equal(t, []string{"Year One"}, authorNames(items), "page 2 is the tail of the sorted, filtered list")

	c, w = newCtx(http.MethodGet, "/series?q=loeb&sort=author_name&order=desc&limit=25", "", nil)
	h.ListSeries(c)
	items, _ = decodeAuthors(t, w)
	assert.Equal(t, []string{"The Long Halloween", "Hush"}, authorNames(items), "author name is searchable; both rows tie on author, so id ascending decides, even when descending")

	c, w = newCtx(http.MethodGet, "/series?filter=empty&limit=25", "", nil)
	h.ListSeries(c)
	items, _ = decodeAuthors(t, w)
	assert.Equal(t, []string{"Hush", "Court of Owls"}, authorNames(items))
}

// An unparameterised GET /series keeps returning every series: the Library
// page's series filter reads the list that way.
func TestListSeries_NoParamsStillReturnsEverything(t *testing.T) {
	h, d := newHandler(t)
	d.seriesCache.Set("all", batmanSeriesFixture())
	c, w := newCtx(http.MethodGet, "/series", "", nil)
	h.ListSeries(c)
	items, count := decodeAuthors(t, w)
	assert.Len(t, items, 5)
	assert.Equal(t, 5, count)
}

func TestListSeries_RejectsUnknownSortAndFilter(t *testing.T) {
	for _, path := range []string{"/series?sort=created_at", "/series?filter=zero_books", "/series?order=up"} {
		h, d := newHandler(t)
		d.seriesCache.Set("all", batmanSeriesFixture())
		c, w := newCtx(http.MethodGet, path, "", nil)
		h.ListSeries(c)
		assert.Equal(t, http.StatusBadRequest, w.Code, path)
	}
}

// TestSplitCompositeAuthor_RepointsPrimaryAuthorID pins the fix for the dangling
// book.AuthorID leak.
//
// TestSplitCompositeAuthor above returns an EMPTY book list, so it exercises the
// junction rewrite and the DeleteAuthor and nothing in between -- which is
// exactly why this shipped. The bug only exists for books whose PRIMARY author is
// the composite, and a zero-book fixture has none. Any future edit that drops the
// repoint will still pass that test; it must fail this one.
//
// DeleteAuthor sweeps book_authors but never touches book.AuthorID, so without
// the repoint every book here keeps a pointer into a deleted row. On the memdb
// list path that renders as NO AUTHOR (GetAuthorsByIDs omits the miss and
// service_query.go leaves AuthorName nil); on the full-row path it renders the
// stale name. Same book, two answers.
func TestSplitCompositeAuthor_RepointsPrimaryAuthorID(t *testing.T) {
	h, d := newHandler(t)
	composite := 5

	d.store.EXPECT().GetAuthorByID(5).Return(&database.Author{ID: 5, Name: "A / B"}, nil)
	d.store.EXPECT().GetAuthorByName("A").Return(nil, errString("not found"))
	d.store.EXPECT().CreateAuthor("A").Return(&database.Author{ID: 10, Name: "A"}, nil)
	d.store.EXPECT().GetAuthorByName("B").Return(nil, errString("not found"))
	d.store.EXPECT().CreateAuthor("B").Return(&database.Author{ID: 11, Name: "B"}, nil)

	d.store.EXPECT().GetBooksByAuthorIDForRelinkCore(5).
		Return([]database.BookCore{{ID: "b1", AuthorID: &composite}}, nil).Once()
	// Post-relink re-check (database.VerifyAuthorUnlinked): nothing left.
	d.store.EXPECT().GetBooksByAuthorIDForRelinkCore(5).Return(nil, nil)
	d.store.EXPECT().GetBookAuthors("b1").
		Return([]database.BookAuthor{{BookID: "b1", AuthorID: 5, Role: "author"}}, nil)
	d.store.EXPECT().SetBookAuthors("b1", mock.Anything).Return(nil)
	wrote := expectModifyBook(d, &database.Book{
		ID:       "b1",
		AuthorID: &composite,
		Author:   &database.Author{ID: 5, Name: "A / B"},
	})
	d.store.EXPECT().DeleteAuthor(5).Return(nil)

	c, w := newCtx(http.MethodPost, "/authors/5/split", `{"names":["A","B"]}`, idParam("5"))
	h.SplitCompositeAuthor(c)
	assert.Equal(t, http.StatusOK, w.Code)

	require.NotNil(t, *wrote,
		"the book row must be written: leaving AuthorID on the about-to-be-deleted "+
			"composite is the leak itself")
	require.NotNil(t, (*wrote).AuthorID, "AuthorID must not be cleared")
	assert.Equal(t, 10, *(*wrote).AuthorID,
		"AuthorID must move to the first individual author, not stay on the deleted composite")
	require.NotNil(t, (*wrote).Author,
		"Author must be written alongside AuthorID -- the store's preserve-on-nil guard "+
			"(pebble_store.go:2407) would otherwise keep the stale composite snapshot")
	assert.Equal(t, 10, (*wrote).Author.ID,
		"the denormalized Author must agree with AuthorID, not lag it")
}

// TestSplitCompositeAuthor_LeavesNonPrimaryBooksAlone is the negative half: a book
// that merely LISTS the composite author (not as its primary) needs only the
// junction rewrite. Writing the book row for it would be a needless write and
// would silently promote a secondary contributor to primary. No ModifyBook is
// EXPECTed here, so the mock fails the test if it is called.
func TestSplitCompositeAuthor_LeavesNonPrimaryBooksAlone(t *testing.T) {
	h, d := newHandler(t)
	otherPrimary := 99

	d.store.EXPECT().GetAuthorByID(5).Return(&database.Author{ID: 5, Name: "A / B"}, nil)
	d.store.EXPECT().GetAuthorByName("A").Return(nil, errString("not found"))
	d.store.EXPECT().CreateAuthor("A").Return(&database.Author{ID: 10, Name: "A"}, nil)
	d.store.EXPECT().GetAuthorByName("B").Return(nil, errString("not found"))
	d.store.EXPECT().CreateAuthor("B").Return(&database.Author{ID: 11, Name: "B"}, nil)

	d.store.EXPECT().GetBooksByAuthorIDForRelinkCore(5).
		Return([]database.BookCore{{ID: "b2", AuthorID: &otherPrimary}}, nil).Once()
	// Post-relink re-check (database.VerifyAuthorUnlinked): nothing left.
	d.store.EXPECT().GetBooksByAuthorIDForRelinkCore(5).Return(nil, nil)
	d.store.EXPECT().GetBookAuthors("b2").
		Return([]database.BookAuthor{{BookID: "b2", AuthorID: 5, Role: "contributor"}}, nil)
	d.store.EXPECT().SetBookAuthors("b2", mock.Anything).Return(nil)
	d.store.EXPECT().DeleteAuthor(5).Return(nil)

	c, w := newCtx(http.MethodPost, "/authors/5/split", `{"names":["A","B"]}`, idParam("5"))
	h.SplitCompositeAuthor(c)
	assert.Equal(t, http.StatusOK, w.Code)
}

// TestReclassifyAuthorAsNarrator_PromotesSurvivingAuthor covers the reclassify
// half of the dangling-AuthorID leak, where the book keeps a second author.
//
// Reclassify has no designated successor the way a split does -- the person
// becomes a NARRATOR, so nothing replaces them as author. When the junction
// still lists someone else, that someone is promoted to primary.
//
// Like TestSplitCompositeAuthor, the pre-existing TestReclassifyAuthorAsNarrator
// passes an EMPTY book list and so cannot observe any of this.
// GetAuthorByID follows the author tombstone: asked for a merged-away id it
// answers with the author it was merged into. Reclassifying that answer would
// turn the WRONG author into a narrator, so the route answers 404 for a
// tombstoned id and touches nothing.
func TestReclassifyAuthorAsNarrator_TombstonedIDIs404AndTouchesNothing(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().GetAuthorByID(5).Return(&database.Author{ID: 9, Name: "The Survivor"}, nil)
	// No other store call is expected: the mock fails the test on any.
	c, w := newCtx(http.MethodPost, "/authors/5/reclassify-as-narrator", "", idParam("5"))
	h.ReclassifyAuthorAsNarrator(c)
	assert.Equal(t, http.StatusNotFound, w.Code)
}

func TestReclassifyAuthorAsNarrator_PromotesSurvivingAuthor(t *testing.T) {
	_, d := newHandler(t)
	reclassified := 5

	d.store.EXPECT().GetAuthorByID(5).Return(&database.Author{ID: 5, Name: "Reader"}, nil)
	d.store.EXPECT().GetNarratorByName("Reader").Return(nil, errString("not found"))
	d.store.EXPECT().CreateNarrator("Reader").Return(&database.Narrator{ID: 3, Name: "Reader"}, nil)

	d.store.EXPECT().GetBooksByAuthorIDForRelinkCore(5).
		Return([]database.BookCore{{ID: "b1", AuthorID: &reclassified}}, nil).Once()
	// Post-relink re-check (database.VerifyAuthorUnlinked): nothing left.
	d.store.EXPECT().GetBooksByAuthorIDForRelinkCore(5).Return(nil, nil)
	d.store.EXPECT().GetBookAuthors("b1").Return([]database.BookAuthor{
		{BookID: "b1", AuthorID: 5, Role: "author", Position: 0},
		{BookID: "b1", AuthorID: 7, Role: "author", Position: 1},
	}, nil)
	d.store.EXPECT().SetBookAuthors("b1", mock.Anything).Return(nil)
	// The surviving junction entry is looked up so a real Author object can be
	// written next to the new AuthorID.
	d.store.EXPECT().GetAuthorByID(7).Return(&database.Author{ID: 7, Name: "Real Author"}, nil)
	wrote := expectModifyBook(d, &database.Book{
		ID:       "b1",
		AuthorID: &reclassified,
		Author:   &database.Author{ID: 5, Name: "Reader"},
	})
	d.store.EXPECT().GetBookNarrators("b1").Return(nil, nil)
	d.store.EXPECT().SetBookNarrators("b1", mock.Anything).Return(nil)
	d.store.EXPECT().DeleteAuthor(5).Return(nil)

	_, err := entities.ReclassifyAuthorAsNarrator(d.store, 5, entities.ReclassifyOptions{})
	require.NoError(t, err)

	require.NotNil(t, *wrote, "the book row must be written; otherwise AuthorID still points at the deleted author")
	require.NotNil(t, (*wrote).AuthorID, "a surviving author exists, so AuthorID must be repointed, not cleared")
	assert.Equal(t, 7, *(*wrote).AuthorID, "the surviving junction author must become primary")
	require.NotNil(t, (*wrote).Author)
	assert.Equal(t, 7, (*wrote).Author.ID, "the denormalized Author must agree with the new AuthorID")
}

// TestReclassifyAuthorAsNarrator_FallsBackToUnknownAuthorWhenNoAuthorSurvives
// covers the case with no successor at all: the reclassified person was the
// book's ONLY author. AuthorID is repointed to the Unknown Author row the name
// index resolves -- never cleared (it used to be, which left the book
// authorless) and never left naming the deleted row.
func TestReclassifyAuthorAsNarrator_FallsBackToUnknownAuthorWhenNoAuthorSurvives(t *testing.T) {
	_, d := newHandler(t)
	reclassified := 5

	d.store.EXPECT().GetAuthorByID(5).Return(&database.Author{ID: 5, Name: "Reader"}, nil)
	d.store.EXPECT().GetNarratorByName("Reader").Return(nil, errString("not found"))
	d.store.EXPECT().CreateNarrator("Reader").Return(&database.Narrator{ID: 3, Name: "Reader"}, nil)

	d.store.EXPECT().GetBooksByAuthorIDForRelinkCore(5).
		Return([]database.BookCore{{ID: "b1", AuthorID: &reclassified}}, nil).Once()
	// Post-relink re-check (database.VerifyAuthorUnlinked): nothing left.
	d.store.EXPECT().GetBooksByAuthorIDForRelinkCore(5).Return(nil, nil)
	d.store.EXPECT().GetBookAuthors("b1").Return([]database.BookAuthor{
		{BookID: "b1", AuthorID: 5, Role: "author", Position: 0},
	}, nil)
	var wroteCredits []database.BookAuthor
	d.store.EXPECT().SetBookAuthors("b1", mock.Anything).
		RunAndReturn(func(_ string, ba []database.BookAuthor) error { wroteCredits = ba; return nil })
	d.store.EXPECT().GetAuthorByName(database.UnknownAuthorName).
		Return(&database.Author{ID: 9, Name: database.UnknownAuthorName}, nil)
	wrote := expectModifyBook(d, &database.Book{
		ID:       "b1",
		AuthorID: &reclassified,
		Author:   &database.Author{ID: 5, Name: "Reader"},
	})
	d.store.EXPECT().GetBookNarrators("b1").Return(nil, nil)
	d.store.EXPECT().SetBookNarrators("b1", mock.Anything).Return(nil)
	d.store.EXPECT().DeleteAuthor(5).Return(nil)

	_, err := entities.ReclassifyAuthorAsNarrator(d.store, 5, entities.ReclassifyOptions{})
	require.NoError(t, err)

	require.NotNil(t, *wrote, "the book row must be written to drop the dangling pointer")
	require.NotNil(t, (*wrote).AuthorID, "AuthorID must never be cleared")
	assert.Equal(t, 9, *(*wrote).AuthorID, "with no surviving author, AuthorID must fall back to Unknown Author")
	require.NotNil(t, (*wrote).Author)
	assert.Equal(t, 9, (*wrote).Author.ID, "the denormalized Author must agree with the new AuthorID")
	// The credit list is the ordered source of truth: Unknown Author is written
	// into it too, never an empty list beside a non-empty primary.
	require.Len(t, wroteCredits, 1, "the credit list must not be left empty")
	assert.Equal(t, database.BookAuthor{BookID: "b1", AuthorID: 9, Role: "author", Position: 0}, wroteCredits[0])
}

// The split relink list includes the trash (GetBooksByAuthorIDForRelinkCore):
// a trashed book crediting the composite is rewritten onto the individual
// authors before the composite is deleted, instead of losing its credit to
// DeleteAuthor's junction sweep.
func TestSplitCompositeAuthor_RelinksTrashedBook(t *testing.T) {
	h, d := newHandler(t)
	trashed := true
	d.store.EXPECT().GetAuthorByID(5).Return(&database.Author{ID: 5, Name: "A / B"}, nil)
	d.store.EXPECT().GetAuthorByName("A").Return(nil, errString("not found"))
	d.store.EXPECT().CreateAuthor("A").Return(&database.Author{ID: 10, Name: "A"}, nil)
	d.store.EXPECT().GetAuthorByName("B").Return(nil, errString("not found"))
	d.store.EXPECT().CreateAuthor("B").Return(&database.Author{ID: 11, Name: "B"}, nil)
	d.store.EXPECT().GetBooksByAuthorIDForRelinkCore(5).
		Return([]database.BookCore{{ID: "bt", MarkedForDeletion: &trashed}}, nil).Once()
	d.store.EXPECT().GetBookAuthors("bt").
		Return([]database.BookAuthor{{BookID: "bt", AuthorID: 5, Role: "author"}}, nil)
	var wrote []database.BookAuthor
	d.store.EXPECT().SetBookAuthors("bt", mock.Anything).
		RunAndReturn(func(_ string, ba []database.BookAuthor) error { wrote = ba; return nil })
	d.store.EXPECT().GetBooksByAuthorIDForRelinkCore(5).Return(nil, nil)
	d.store.EXPECT().DeleteAuthor(5).Return(nil)

	c, w := newCtx(http.MethodPost, "/authors/5/split", `{"names":["A","B"]}`, idParam("5"))
	h.SplitCompositeAuthor(c)
	assert.Equal(t, http.StatusOK, w.Code)
	ids := make([]int, 0, len(wrote))
	for _, ba := range wrote {
		ids = append(ids, ba.AuthorID)
	}
	assert.Equal(t, []int{10, 11}, ids, "trashed book must be credited to the split authors")
}

// A book still crediting the composite after the relink (here: one the first
// read did not return) blocks the delete with a 409. No DeleteAuthor
// expectation is set, so reaching it fails the mock.
func TestSplitCompositeAuthor_RefusesDeleteWhileStillLinked(t *testing.T) {
	h, d := newHandler(t)
	trashed := true
	d.store.EXPECT().GetAuthorByID(5).Return(&database.Author{ID: 5, Name: "A / B"}, nil)
	d.store.EXPECT().GetAuthorByName("A").Return(nil, errString("not found"))
	d.store.EXPECT().CreateAuthor("A").Return(&database.Author{ID: 10, Name: "A"}, nil)
	d.store.EXPECT().GetAuthorByName("B").Return(nil, errString("not found"))
	d.store.EXPECT().CreateAuthor("B").Return(&database.Author{ID: 11, Name: "B"}, nil)
	d.store.EXPECT().GetBooksByAuthorIDForRelinkCore(5).Return([]database.BookCore{}, nil).Once()
	d.store.EXPECT().GetBooksByAuthorIDForRelinkCore(5).
		Return([]database.BookCore{{ID: "b9", MarkedForDeletion: &trashed}}, nil)

	c, w := newCtx(http.MethodPost, "/authors/5/split", `{"names":["A","B"]}`, idParam("5"))
	h.SplitCompositeAuthor(c)
	assert.Equal(t, http.StatusConflict, w.Code)
}

// A lost scan stand-down lease stops the loop before any write and before the
// delete: the mock has no GetBookAuthors / SetBookAuthors / DeleteAuthor expectation.
func TestReclassifyAuthorAsNarrator_ALostLeaseStopsBeforeAnyWriteOrTheDelete(t *testing.T) {
	_, d := newHandler(t)
	reclassified := 5
	d.store.EXPECT().GetAuthorByID(5).Return(&database.Author{ID: 5, Name: "Reader"}, nil)
	d.store.EXPECT().GetNarratorByName("Reader").Return(&database.Narrator{ID: 3, Name: "Reader"}, nil)
	d.store.EXPECT().GetBooksByAuthorIDForRelinkCore(5).
		Return([]database.BookCore{{ID: "b1", AuthorID: &reclassified}}, nil)
	_, err := entities.ReclassifyAuthorAsNarrator(d.store, 5, entities.ReclassifyOptions{Lease: func() bool { return false }})
	assert.ErrorIs(t, err, entities.ErrReclassifyLeaseLost)
}

// An author with no books never reaches the per-book lease check, so the
// post-loop check is the only thing between a lost lease and DeleteAuthor.
func TestReclassifyAuthorAsNarrator_ALostLeaseStopsTheDeleteOfABooklessAuthor(t *testing.T) {
	_, d := newHandler(t)
	d.store.EXPECT().GetAuthorByID(5).Return(&database.Author{ID: 5, Name: "Reader"}, nil)
	d.store.EXPECT().GetNarratorByName("Reader").Return(&database.Narrator{ID: 3, Name: "Reader"}, nil)
	d.store.EXPECT().GetBooksByAuthorIDForRelinkCore(5).Return([]database.BookCore{}, nil)
	_, err := entities.ReclassifyAuthorAsNarrator(d.store, 5, entities.ReclassifyOptions{Lease: func() bool { return false }})
	assert.ErrorIs(t, err, entities.ErrReclassifyLeaseLost)
}

// The lease held through the loop but is gone right before the delete: the
// verify ran, the delete did not (no DeleteAuthor expectation on the mock).
func TestReclassifyAuthorAsNarrator_ALeaseLostAfterVerifyStopsTheDelete(t *testing.T) {
	_, d := newHandler(t)
	d.store.EXPECT().GetAuthorByID(5).Return(&database.Author{ID: 5, Name: "Reader"}, nil)
	d.store.EXPECT().GetNarratorByName("Reader").Return(&database.Narrator{ID: 3, Name: "Reader"}, nil)
	d.store.EXPECT().GetBooksByAuthorIDForRelinkCore(5).Return([]database.BookCore{}, nil).Twice()
	calls := 0
	lease := func() bool { calls++; return calls < 2 } // true before verify, false before delete
	_, err := entities.ReclassifyAuthorAsNarrator(d.store, 5, entities.ReclassifyOptions{Lease: lease})
	assert.ErrorIs(t, err, entities.ErrReclassifyLeaseLost)
	assert.Equal(t, 2, calls)
}

// Same gate on the reclassify body (the op surfaces it as a failed run).
func TestReclassifyAuthorAsNarrator_RefusesDeleteWhileStillLinked(t *testing.T) {
	_, d := newHandler(t)
	trashed := true
	d.store.EXPECT().GetAuthorByID(5).Return(&database.Author{ID: 5, Name: "Reader"}, nil)
	d.store.EXPECT().GetNarratorByName("Reader").Return(nil, errString("not found"))
	d.store.EXPECT().CreateNarrator("Reader").Return(&database.Narrator{ID: 3, Name: "Reader"}, nil)
	d.store.EXPECT().GetBooksByAuthorIDForRelinkCore(5).Return([]database.BookCore{}, nil).Once()
	d.store.EXPECT().GetBooksByAuthorIDForRelinkCore(5).
		Return([]database.BookCore{{ID: "b9", MarkedForDeletion: &trashed}}, nil)

	_, err := entities.ReclassifyAuthorAsNarrator(d.store, 5, entities.ReclassifyOptions{})
	assert.ErrorIs(t, err, database.ErrAuthorStillLinked)
}

// A handler built without an operations registry answers 500 from the
// enqueue paths instead of panicking on the nil interface.
func TestRenameSeries_NilRegistryIs500(t *testing.T) {
	store := entitiesmocks.NewMockEntitiesStore(t)
	store.EXPECT().GetSeriesByID(5).Return(&database.Series{ID: 5, Name: "Old"}, nil)
	h := entities.New(store, nil, nil, nil, nil, nil, nil, nil)
	c, w := newCtx(http.MethodPut, "/series/5/name", `{"name":"New"}`, idParam("5"))
	require.NotPanics(t, func() { h.RenameSeries(c) })
	assert.Equal(t, http.StatusInternalServerError, w.Code)
}
