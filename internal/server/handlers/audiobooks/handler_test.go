// file: internal/server/handlers/audiobooks/handler_test.go
// guid: 5cd764d5-8036-425c-842e-c49d0d44acec

// Tests for the audiobooks-domain handlers (main library list / CRUD). The
// store / audiobook-service / updater / write-back / metadata-state /
// metadata-fetch / batch / changelog / external-id deps are generated mocks; the
// injected helper funcs (buildListResponse, buildFacetsResponse, isProtectedPath,
// enrichBook, getFieldStates, getExternalIDStore, publishEvent) are stub closures
// returning canned payloads or recording invocations. There is at least one test
// per public method (36 methods) plus key branches.

package audiobookshandler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/mock"

	"github.com/falkcorp/audiobook-organizer/internal/audience"
	audiobookspkg "github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	"github.com/falkcorp/audiobook-organizer/internal/batch"
	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/topics"
	"github.com/falkcorp/audiobook-organizer/internal/cache"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	audiobookshandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/audiobooks"
	audiobooksmocks "github.com/falkcorp/audiobook-organizer/internal/server/handlers/audiobooks/mocks"
	"github.com/falkcorp/audiobook-organizer/internal/tagger"
	"github.com/falkcorp/audiobook-organizer/internal/versionprimary"
)

func init() { gin.SetMode(gin.TestMode) }

// recorders captures side effects of injected closures so tests can assert.
type recorders struct {
	protectedPaths   []string
	protectedReturn  bool
	enrichCalls      int
	fieldStatesCalls int
	fieldStatesVal   any
	fieldStatesErr   error
	publishedEvents  []topics.BookDeletedV1
	listResp         gin.H
	listErr          error
	// listFilters records the ListFilters the handler actually handed to
	// buildListResponse. Asserting on the response body alone cannot see a
	// dropped predicate -- the stub returns the same canned page either way.
	listFilters     audiobookspkg.ListFilters
	listFiltersSeen bool
	// listHook, when set, runs inside buildListResponse before it returns
	// (a test uses it to hold a build open while identical requests arrive).
	listHook    func()
	facetsResp  gin.H
	facetsErr   error
	facetsCalls int
	extIDStore  audiobookshandler.ExternalIDStore
}

type testDeps struct {
	store      *audiobooksmocks.MockAudiobooksStore
	svc        *audiobooksmocks.MockAudiobookService
	updater    *audiobooksmocks.MockAudiobookUpdater
	metaState  *audiobooksmocks.MockMetadataStateService
	metaFetch  *audiobooksmocks.MockMetadataFetchService
	batchSvc   *audiobooksmocks.MockBatchService
	changelog  *audiobooksmocks.MockChangelogService
	listCache  *cache.Cache[gin.H]
	facetCache *cache.Cache[gin.H]
	authCache  *cache.Cache[*audiobookspkg.AuthorWithCountListResponse]
	serCache   *cache.Cache[*audiobookspkg.SeriesWithCountsResponse]
	rec        *recorders
}

// newHandler wires a Handler with fresh mocks + stub injected funcs.
func newHandler(t *testing.T) (*audiobookshandler.Handler, testDeps) {
	t.Helper()
	return newHandlerWithStore(t, nil)
}

// newHandlerWithStore is newHandler with an optional store decorator, for tests
// that need the store to advertise a capability the bare mock does not have
// (ListBooksWithFileErrors, GetAllBookIDsForQuickQuery). wrap receives the mock
// and returns the value actually handed to the Handler; testDeps.store stays
// the underlying mock so EXPECT() calls still work.
func newHandlerWithStore(t *testing.T, wrap func(*audiobooksmocks.MockAudiobooksStore) audiobookshandler.AudiobooksStore) (*audiobookshandler.Handler, testDeps) {
	t.Helper()
	mockStore := audiobooksmocks.NewMockAudiobooksStore(t)
	var store audiobookshandler.AudiobooksStore = mockStore
	if wrap != nil {
		store = wrap(mockStore)
	}
	svc := audiobooksmocks.NewMockAudiobookService(t)
	updater := audiobooksmocks.NewMockAudiobookUpdater(t)
	metaState := audiobooksmocks.NewMockMetadataStateService(t)
	metaFetch := audiobooksmocks.NewMockMetadataFetchService(t)
	batchSvc := audiobooksmocks.NewMockBatchService(t)
	changelog := audiobooksmocks.NewMockChangelogService(t)

	lc := cache.New[gin.H]("list-test", 0)
	fc := cache.New[gin.H]("facets-test", 0)
	ac := cache.New[*audiobookspkg.AuthorWithCountListResponse]("authors-test", 0)
	sc := cache.New[*audiobookspkg.SeriesWithCountsResponse]("series-test", 0)

	rec := &recorders{}

	h := audiobookshandler.New(
		store,
		svc,
		updater,
		metaState,
		metaFetch,
		batchSvc,
		changelog,
		lc, fc, ac, sc,
		func(ctx context.Context, limit, offset int, search string, authorID, seriesID *int, filters audiobookspkg.ListFilters, showQuarantined bool) (gin.H, error) {
			if rec.listHook != nil {
				rec.listHook()
			}
			rec.listFilters = filters
			rec.listFiltersSeen = true
			if rec.listResp == nil {
				rec.listResp = gin.H{"items": []any{}, "count": 0, "limit": limit, "offset": offset}
			}
			return rec.listResp, rec.listErr
		},
		func(ctx context.Context) (gin.H, error) {
			rec.facetsCalls++
			if rec.facetsResp == nil && rec.facetsErr == nil {
				rec.facetsResp = gin.H{"genres": []string{}, "languages": []string{}}
			}
			return rec.facetsResp, rec.facetsErr
		},
		func(filePath string) bool {
			rec.protectedPaths = append(rec.protectedPaths, filePath)
			return rec.protectedReturn
		},
		func(b *database.Book) any {
			rec.enrichCalls++
			return gin.H{"id": b.ID, "title": b.Title}
		},
		func(id string) (any, error) {
			rec.fieldStatesCalls++
			return rec.fieldStatesVal, rec.fieldStatesErr
		},
		func() audiobookshandler.ExternalIDStore { return rec.extIDStore },
		deletedRecorder{rec: rec},
	)
	return h, testDeps{mockStore, svc, updater, metaState, metaFetch, batchSvc, changelog, lc, fc, ac, sc, rec}
}

// newCtx builds a gin test context for the given method/target with optional
// JSON body and route params.
func newCtx(method, target string, body any, params gin.Params) (*gin.Context, *httptest.ResponseRecorder) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	var r *http.Request
	if body != nil {
		b, _ := json.Marshal(body)
		r = httptest.NewRequest(method, target, bytes.NewReader(b))
		r.Header.Set("Content-Type", "application/json")
	} else {
		r = httptest.NewRequest(method, target, nil)
	}
	c.Request = r
	c.Params = params
	// The server's audience middleware puts the caller's audience on every
	// request; these tests are the owner's, who sees every book.
	c.Request = c.Request.WithContext(audience.WithResolver(c.Request.Context(), func() audience.Audience { return audience.Everything }))
	return c, w
}

func p(key, val string) gin.Params { return gin.Params{{Key: key, Value: val}} }

func errString(s string) error { return errors.New(s) }

// ---- list / count / facets ----

func TestListAudiobooks_CacheMiss(t *testing.T) {
	h, d := newHandler(t)
	d.rec.listResp = gin.H{"items": []any{}, "count": 0, "limit": 50, "offset": 0}
	c, w := newCtx("GET", "/audiobooks", nil, nil)
	h.ListAudiobooks(c)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d (%s)", w.Code, w.Body.String())
	}
}

func TestListAudiobooks_FileErrorsFastPath(t *testing.T) {
	h, d := newHandler(t)
	// store does not implement ListBooksWithFileErrors/Unwrap → bookIDs nil → empty set
	c, w := newCtx("GET", "/audiobooks?has_file_errors=true", nil, nil)
	_ = d
	h.ListAudiobooks(c)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
	var resp map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
}

func TestListAudiobooks_QuickQueryEmpty(t *testing.T) {
	h, _ := newHandler(t)
	// store doesn't implement GetAllBookIDsForQuickQuery → empty set
	c, w := newCtx("GET", "/audiobooks?missing_covers=true", nil, nil)
	h.ListAudiobooks(c)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
}

func TestCountAudiobooks(t *testing.T) {
	h, d := newHandler(t)
	d.svc.EXPECT().CountPrimaryAudiobooks(mock.Anything).Return(42, nil)
	c, w := newCtx("GET", "/audiobooks/count", nil, nil)
	h.CountAudiobooks(c)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
}

// TestAudiobookFacets_NilIndexFallbackShape pins the INIT-4 T4 nil-index
// fallback contract: when buildFacetsResponse (the shared handler+warmer
// builder in package server) can't reach the Bleve index, the response
// deep-equals the pre-task shape exactly — the genre_counts/language_counts/
// tag_counts keys are OMITTED, not present-but-empty.
func TestAudiobookFacets_NilIndexFallbackShape(t *testing.T) {
	h, d := newHandler(t)
	d.rec.facetsResp = gin.H{"genres": []string{"Fantasy"}, "languages": []string{"en"}}
	c, w := newCtx("GET", "/audiobooks/facets", nil, nil)
	h.AudiobookFacets(c)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
	var resp struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	want := map[string]any{
		"genres":    []any{"Fantasy"},
		"languages": []any{"en"},
	}
	if !reflect.DeepEqual(resp.Data, want) {
		t.Errorf("body = %#v, want %#v (no *_counts keys)", resp.Data, want)
	}
	if d.rec.facetsCalls != 1 {
		t.Errorf("facetsCalls = %d, want 1", d.rec.facetsCalls)
	}
}

// TestAudiobookFacets_WithIndexShape pins the with-index shape: the
// additive genre_counts/language_counts/tag_counts keys are present
// alongside the unchanged genres/languages lists.
func TestAudiobookFacets_WithIndexShape(t *testing.T) {
	h, d := newHandler(t)
	d.rec.facetsResp = gin.H{
		"genres":          []string{"Fantasy"},
		"languages":       []string{"en"},
		"genre_counts":    map[string]int{"Fantasy": 3},
		"language_counts": map[string]int{"en": 3},
		"tag_counts":      map[string]int{},
	}
	c, w := newCtx("GET", "/audiobooks/facets", nil, nil)
	h.AudiobookFacets(c)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
	body := w.Body.String()
	for _, key := range []string{"genre_counts", "language_counts", "tag_counts"} {
		if !strings.Contains(body, key) {
			t.Errorf("body missing %q: %s", key, body)
		}
	}
}

// TestAudiobookFacets_NonOwnerNeverGetsTheOwnersCounts: when the counts
// cannot be narrowed to what a non-owner may see (here the store cannot list
// the books they may not see), they are dropped, never served whole.
func TestAudiobookFacets_NonOwnerNeverGetsTheOwnersCounts(t *testing.T) {
	h, d := newHandler(t)
	d.rec.facetsResp = gin.H{
		"genres":          []string{"Fantasy"},
		"languages":       []string{"en"},
		"genre_counts":    map[string]int{"Fantasy": 3},
		"language_counts": map[string]int{"en": 3},
		"tag_counts":      map[string]int{},
	}
	c, w := newCtx("GET", "/audiobooks/facets", nil, nil)
	c.Request = c.Request.WithContext(audience.WithResolver(context.Background(), func() audience.Audience { return audience.Clean }))
	h.AudiobookFacets(c)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
	body := w.Body.String()
	for _, key := range []string{"genre_counts", "language_counts", "tag_counts"} {
		if strings.Contains(body, key) {
			t.Errorf("non-owner body carries the owner's %q: %s", key, body)
		}
	}
	if !strings.Contains(body, "Fantasy") {
		t.Errorf("the plain genre list should still be served: %s", body)
	}
}

// TestAudiobookFacets_CacheHitSkipsBuilder confirms a warm cache entry is
// served without invoking buildFacetsResponse again.
func TestAudiobookFacets_CacheHitSkipsBuilder(t *testing.T) {
	h, d := newHandler(t)
	// newHandler's caches use a 0 default TTL (always-expired, so every other
	// test here forces a cache miss on purpose) — this test needs an entry
	// that is still live when AudiobookFacets reads it, hence SetWithTTL.
	d.facetCache.SetWithTTL("all", gin.H{"genres": []string{"Fantasy"}, "languages": []string{"en"}}, time.Minute)
	c, w := newCtx("GET", "/audiobooks/facets", nil, nil)
	h.AudiobookFacets(c)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
	if d.rec.facetsCalls != 0 {
		t.Errorf("facetsCalls = %d, want 0 (cache hit should skip the builder)", d.rec.facetsCalls)
	}
}

// TestAudiobookFacets_BuilderError covers the pre-existing (unrelated to
// INIT-4 T4) DB-fetch-failure path: buildFacetsResponse returning an error
// (e.g. store not initialized, GetDistinctGenres/Languages erroring) is
// still a 500 — only a FacetCounts-specific error fails open, per the
// builder's own doc comment (audiobooks_helpers.go).
func TestAudiobookFacets_BuilderError(t *testing.T) {
	h, d := newHandler(t)
	d.rec.facetsErr = errString("database not initialized")
	c, w := newCtx("GET", "/audiobooks/facets", nil, nil)
	h.AudiobookFacets(c)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("want 500, got %d", w.Code)
	}
}

// ---- soft-delete / restore / purge ----

func TestListSoftDeletedAudiobooks(t *testing.T) {
	h, d := newHandler(t)
	d.svc.EXPECT().GetSoftDeletedBooks(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return([]database.Book{{ID: "b1"}}, nil)
	// 12,345 is deliberately above the old fetch-and-len path's 10,000 cap AND
	// unequal to len(items): the assertion below fails if total ever again
	// derives from the fetched page or a capped refetch.
	d.svc.EXPECT().CountSoftDeletedBooks(mock.Anything, mock.Anything).Return(12345, nil)
	d.svc.EXPECT().TrashProgress(mock.Anything, []string{"b1"}).
		Return(map[string]audiobookspkg.TrashProgressInfo{"b1": {}}, nil)
	d.svc.EXPECT().LastPurgeBreakdown().Return(nil)
	d.svc.EXPECT().PendingFileRemovals().Return(audiobookspkg.PendingFileCounts{}, nil)
	c, w := newCtx("GET", "/audiobooks/soft-deleted", nil, nil)
	h.ListSoftDeletedAudiobooks(c)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
	var body struct {
		Data struct {
			Total int `json:"total"`
			Count int `json:"count"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if body.Data.Total != 12345 {
		t.Fatalf("total must come from the count capability (want 12345), got %d", body.Data.Total)
	}
	if body.Data.Count != 1 {
		t.Fatalf("count must be the page size, got %d", body.Data.Count)
	}
}

// TestListSoftDeletedAudiobooks_CountErrorIs500 pins the error propagation:
// the pre-2026-08-14 code discarded the count error into `_` and reported
// total 0 — indistinguishable from an empty trash, the alarming direction to
// be wrong in. A failed count must be a failed request.
func TestListSoftDeletedAudiobooks_CountErrorIs500(t *testing.T) {
	h, d := newHandler(t)
	d.svc.EXPECT().GetSoftDeletedBooks(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return([]database.Book{{ID: "b1"}}, nil)
	d.svc.EXPECT().CountSoftDeletedBooks(mock.Anything, mock.Anything).
		Return(0, errString("pebble iterator failed"))
	c, w := newCtx("GET", "/audiobooks/soft-deleted", nil, nil)
	h.ListSoftDeletedAudiobooks(c)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("a failed count must 500, not report total 0; got %d", w.Code)
	}
}

// purgeEnqueueRecorder is a PurgeEnqueuer stub that records the params the
// handler sends and answers with a fixed op id (or error).
type purgeEnqueueRecorder struct {
	calls  int
	actor  string
	params []byte
	err    error
}

func (r *purgeEnqueueRecorder) enqueue(_ context.Context, actorUserID string, params any) (string, error) {
	r.calls++
	r.actor = actorUserID
	r.params, _ = json.Marshal(params)
	if r.err != nil {
		return "", r.err
	}
	return "op-purge-1", nil
}

// DELETE purge-soft-deleted queues the op (202 + id) and never purges inside
// the request. It used to run synchronously and answer 200 with a breakdown the
// UI discarded.
func TestPurgeSoftDeletedAudiobooks_QueuesOpAndAnswers202(t *testing.T) {
	h, _ := newHandler(t)
	rec := &purgeEnqueueRecorder{}
	h.SetPurgeEnqueuer(rec.enqueue)
	c, w := newCtx("DELETE", "/audiobooks/purge-soft-deleted?delete_files=true&older_than_days=7&trashed_before=2026-10-23T12:00:00.123456789Z", nil, nil)
	h.PurgeSoftDeletedAudiobooks(c)
	if w.Code != http.StatusAccepted {
		t.Fatalf("want 202, got %d: %s", w.Code, w.Body.String())
	}
	if rec.calls != 1 {
		t.Fatalf("want exactly one enqueue, got %d", rec.calls)
	}
	var sent map[string]any
	if err := json.Unmarshal(rec.params, &sent); err != nil {
		t.Fatal(err)
	}
	if sent["dry_run"] != false {
		t.Fatalf("a purge must send dry_run=false explicitly (the op defaults to preview), got %v", sent["dry_run"])
	}
	if sent["delete_files"] != true || sent["older_than_days"] != float64(7) {
		t.Fatalf("query params must reach the op, got %v", sent)
	}
	if sent["trashed_before"] != "2026-10-23T12:00:00.123456789Z" {
		t.Fatalf("the preview's trashed_before must reach the op unchanged, got %v", sent["trashed_before"])
	}
	var body struct {
		Data struct {
			ID     string `json:"id"`
			DryRun bool   `json:"dry_run"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Data.ID != "op-purge-1" || body.Data.DryRun {
		t.Fatalf("unexpected response data: %+v", body.Data)
	}
}

// A purge is bound to the preview before it: without that preview's
// trashed_before the endpoint is a 400 that enqueues nothing, and so is a value
// that is not an RFC 3339 instant.
func TestPurgeSoftDeletedAudiobooks_RequiresThePreviewsTrashedBefore(t *testing.T) {
	for _, target := range []string{
		"/audiobooks/purge-soft-deleted",
		"/audiobooks/purge-soft-deleted?delete_files=true",
		"/audiobooks/purge-soft-deleted?trashed_before=yesterday",
		"/audiobooks/purge-soft-deleted?trashed_before=1729684800",
	} {
		h, _ := newHandler(t)
		rec := &purgeEnqueueRecorder{}
		h.SetPurgeEnqueuer(rec.enqueue)
		c, w := newCtx("DELETE", target, nil, nil)
		h.PurgeSoftDeletedAudiobooks(c)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%s: want 400, got %d: %s", target, w.Code, w.Body.String())
		}
		if rec.calls != 0 {
			t.Fatalf("%s: a refused request must enqueue nothing, got %d enqueue(s)", target, rec.calls)
		}
	}
}

// A preview takes no trashed_before: it is what produces it. One sent anyway is
// not forwarded, and a malformed one is still refused.
func TestPreviewPurgeSoftDeleted_DoesNotForwardTrashedBefore(t *testing.T) {
	h, _ := newHandler(t)
	rec := &purgeEnqueueRecorder{}
	h.SetPurgeEnqueuer(rec.enqueue)
	c, w := newCtx("POST", "/audiobooks/purge-soft-deleted/preview?trashed_before=2026-10-23T12:00:00Z", nil, nil)
	h.PreviewPurgeSoftDeleted(c)
	if w.Code != http.StatusAccepted {
		t.Fatalf("want 202, got %d: %s", w.Code, w.Body.String())
	}
	var sent map[string]any
	if err := json.Unmarshal(rec.params, &sent); err != nil {
		t.Fatal(err)
	}
	if _, ok := sent["trashed_before"]; ok {
		t.Fatalf("a preview must not carry trashed_before, got %v", sent)
	}
	c, w = newCtx("POST", "/audiobooks/purge-soft-deleted/preview?trashed_before=nope", nil, nil)
	h.PreviewPurgeSoftDeleted(c)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("malformed trashed_before: want 400, got %d", w.Code)
	}
}

// The preview endpoint queues the SAME op as a dry run.
func TestPreviewPurgeSoftDeleted_QueuesDryRun(t *testing.T) {
	h, _ := newHandler(t)
	rec := &purgeEnqueueRecorder{}
	h.SetPurgeEnqueuer(rec.enqueue)
	c, w := newCtx("POST", "/audiobooks/purge-soft-deleted/preview", nil, nil)
	h.PreviewPurgeSoftDeleted(c)
	if w.Code != http.StatusAccepted {
		t.Fatalf("want 202, got %d: %s", w.Code, w.Body.String())
	}
	var sent map[string]any
	if err := json.Unmarshal(rec.params, &sent); err != nil {
		t.Fatal(err)
	}
	if sent["dry_run"] != true {
		t.Fatalf("preview must send dry_run=true, got %v", sent["dry_run"])
	}
}

// Without a wired enqueuer the endpoints fail loudly instead of purging
// inline; an enqueue error is a 500, not a silent 202.
func TestPurgeSoftDeletedAudiobooks_NoEnqueuerOrEnqueueErrorIs500(t *testing.T) {
	h, _ := newHandler(t)
	c, w := newCtx("DELETE", "/audiobooks/purge-soft-deleted", nil, nil)
	h.PurgeSoftDeletedAudiobooks(c)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("unwired enqueuer: want 500, got %d", w.Code)
	}
	rec := &purgeEnqueueRecorder{err: errString("registry down")}
	h.SetPurgeEnqueuer(rec.enqueue)
	c, w = newCtx("POST", "/audiobooks/purge-soft-deleted/preview", nil, nil)
	h.PreviewPurgeSoftDeleted(c)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("enqueue error: want 500, got %d", w.Code)
	}
}

// The trash listing reports the last purge pass's purgeable-versus-blocked
// split so the page can say how many a purge would actually remove.
func TestListSoftDeletedAudiobooks_CarriesPurgeBreakdown(t *testing.T) {
	h, d := newHandler(t)
	d.svc.EXPECT().GetSoftDeletedBooks(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return([]database.Book{{ID: "b1"}}, nil)
	d.svc.EXPECT().CountSoftDeletedBooks(mock.Anything, mock.Anything).Return(10, nil)
	d.svc.EXPECT().TrashProgress(mock.Anything, []string{"b1"}).
		Return(map[string]audiobookspkg.TrashProgressInfo{"b1": {}}, nil)
	d.svc.EXPECT().LastPurgeBreakdown().Return(&audiobookspkg.PurgeBreakdown{
		FromPreview: true, Total: 10, Purgeable: 4, OwnsFiles: 3, UndoPossible: 2, HasListeningState: 1,
	})
	d.svc.EXPECT().PendingFileRemovals().Return(audiobookspkg.PendingFileCounts{}, nil)
	c, w := newCtx("GET", "/audiobooks/soft-deleted", nil, nil)
	h.ListSoftDeletedAudiobooks(c)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
	var body struct {
		Data struct {
			Breakdown map[string]any `json:"purge_breakdown"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Data.Breakdown["purgeable"] != float64(4) || body.Data.Breakdown["undo_possible"] != float64(2) ||
		body.Data.Breakdown["owns_files"] != float64(3) || body.Data.Breakdown["has_listening_state"] != float64(1) {
		t.Fatalf("breakdown not carried through: %v", body.Data.Breakdown)
	}
}

// The listing carries how many file removals an earlier purge left pending,
// apart from the trash's own count, so the toolbar can offer to finish them
// when the trash is empty. A failed read is null (unknown), never 0.
func TestListSoftDeletedAudiobooks_CarriesPendingFileRemovals(t *testing.T) {
	for _, tc := range []struct {
		name        string
		counts      audiobookspkg.PendingFileCounts
		err         error
		want        any
		wantWaiting any
	}{
		{"pending", audiobookspkg.PendingFileCounts{Pending: 7}, nil, float64(7), float64(0)},
		{"none", audiobookspkg.PendingFileCounts{}, nil, float64(0), float64(0)},
		// Records waiting for a missing or empty folder are a count of their
		// own: they are not in the pending one, so the dialog never offers to
		// "finish" them.
		{"waiting apart from pending", audiobookspkg.PendingFileCounts{Pending: 2, WaitingForFolder: 5}, nil, float64(2), float64(5)},
		{"only waiting", audiobookspkg.PendingFileCounts{WaitingForFolder: 3}, nil, float64(0), float64(3)},
		{"unreadable is null not zero", audiobookspkg.PendingFileCounts{}, errString("journal unreadable"), nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, d := newHandler(t)
			d.svc.EXPECT().GetSoftDeletedBooks(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
				Return([]database.Book{{ID: "b1"}}, nil)
			d.svc.EXPECT().CountSoftDeletedBooks(mock.Anything, mock.Anything).Return(1, nil)
			d.svc.EXPECT().TrashProgress(mock.Anything, []string{"b1"}).
				Return(map[string]audiobookspkg.TrashProgressInfo{"b1": {}}, nil)
			d.svc.EXPECT().LastPurgeBreakdown().Return(nil)
			d.svc.EXPECT().PendingFileRemovals().Return(tc.counts, tc.err)
			c, w := newCtx("GET", "/audiobooks/soft-deleted", nil, nil)
			h.ListSoftDeletedAudiobooks(c)
			if w.Code != http.StatusOK {
				t.Fatalf("want 200, got %d", w.Code)
			}
			var body struct {
				Data map[string]any `json:"data"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			got, present := body.Data["files_pending_from_earlier_pass"]
			if !present {
				t.Fatalf("files_pending_from_earlier_pass missing: %v", body.Data)
			}
			if got != tc.want {
				t.Fatalf("files_pending_from_earlier_pass = %v, want %v", got, tc.want)
			}
			waiting, present := body.Data["files_waiting_for_folder"]
			if !present {
				t.Fatalf("files_waiting_for_folder missing: %v", body.Data)
			}
			if waiting != tc.wantWaiting {
				t.Fatalf("files_waiting_for_folder = %v, want %v", waiting, tc.wantWaiting)
			}
		})
	}
}

func TestRestoreAudiobook(t *testing.T) {
	h, d := newHandler(t)
	d.svc.EXPECT().RestoreAudiobook(mock.Anything, "b1").Return(&database.Book{ID: "b1"}, nil)
	c, w := newCtx("POST", "/audiobooks/b1/restore", nil, p("id", "b1"))
	h.RestoreAudiobook(c)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
}

func TestRestoreAudiobook_NotFound(t *testing.T) {
	h, d := newHandler(t)
	d.svc.EXPECT().RestoreAudiobook(mock.Anything, "x").Return(nil, fmt.Errorf("restore x: %w", audiobookspkg.ErrAudiobookNotFound))
	c, w := newCtx("POST", "/audiobooks/x/restore", nil, p("id", "x"))
	h.RestoreAudiobook(c)
	if w.Code != http.StatusNotFound {
		t.Fatalf("want 404, got %d", w.Code)
	}
}

// RestoreAudiobook answers 404 only for a missing book, 409 RETIRED_SHELL for a
// retire shell, and 500 for any other failure: a fail-closed shell check that
// could not read retired rows must not read as "audiobook not found".
func TestRestoreAudiobook_StatusMapping(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		want     int
		wantCode string
	}{
		{"not found", audiobookspkg.ErrAudiobookNotFound, http.StatusNotFound, ""},
		{"retired shell", fmt.Errorf("restore x refused: %w (1 retired file record(s) still held)", database.ErrBookIsRetiredShell), http.StatusConflict, "RETIRED_SHELL"},
		{"retired lookup failed", fmt.Errorf("restore x refused: %w", database.ErrRetiredReaderUnavailable), http.StatusInternalServerError, ""},
		{"other", errString("pebble closed"), http.StatusInternalServerError, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, d := newHandler(t)
			d.svc.EXPECT().RestoreAudiobook(mock.Anything, "x").Return(nil, tc.err)
			c, w := newCtx("POST", "/audiobooks/x/restore", nil, p("id", "x"))
			h.RestoreAudiobook(c)
			if w.Code != tc.want {
				t.Fatalf("want %d, got %d (%s)", tc.want, w.Code, w.Body.String())
			}
			if tc.wantCode != "" {
				var body struct {
					Code string `json:"code"`
				}
				if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
					t.Fatal(err)
				}
				if body.Code != tc.wantCode {
					t.Fatalf("code = %q, want %q", body.Code, tc.wantCode)
				}
			}
		})
	}
}

// A restore that finds a merge or combine running answers 409 MERGE_BUSY so
// the page can say "try again" (it used to hang for the combine's whole run).
func TestRestoreAudiobook_MergeBusyIs409(t *testing.T) {
	h, d := newHandler(t)
	d.svc.EXPECT().RestoreAudiobook(mock.Anything, "b1").Return(nil, merge.ErrMergeBusy)
	c, w := newCtx("POST", "/audiobooks/b1/restore", nil, p("id", "b1"))
	h.RestoreAudiobook(c)
	if w.Code != http.StatusConflict {
		t.Fatalf("want 409, got %d (%s)", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "MERGE_BUSY") {
		t.Fatalf("want MERGE_BUSY code, got %s", w.Body.String())
	}
}

// A restore that fails for any other reason is not "audiobook not found": the
// retired-shell check fails closed (database.ErrRetiredReaderUnavailable) and a
// read can fail, and neither says anything about whether the book exists. Both
// answer 500 and the body must not claim the book is missing.
func TestRestoreAudiobook_LookupFailureIsNot404(t *testing.T) {
	for name, cause := range map[string]error{
		"retired reader unavailable": fmt.Errorf("restore s1: cannot verify it is not the shell of a retired version: %w", database.ErrRetiredReaderUnavailable),
		"read error":                 errString("pebble: read failed"),
	} {
		t.Run(name, func(t *testing.T) {
			h, d := newHandler(t)
			d.svc.EXPECT().RestoreAudiobook(mock.Anything, "s1").Return(nil, cause)
			c, w := newCtx("POST", "/audiobooks/s1/restore", nil, p("id", "s1"))
			h.RestoreAudiobook(c)
			if w.Code != http.StatusInternalServerError {
				t.Fatalf("want 500, got %d: %s", w.Code, w.Body.String())
			}
			if strings.Contains(w.Body.String(), "not found") {
				t.Errorf("a failed lookup must not say the audiobook was not found: %s", w.Body.String())
			}
		})
	}
}

// A restore the service refuses because the book is the shell of a retired
// version is a 409 that carries the reason, not the 404 every other error maps
// to: the book exists, its files are kept as a retired version.
func TestRestoreAudiobook_RetiredShellIsConflict(t *testing.T) {
	h, d := newHandler(t)
	refused := fmt.Errorf("restore s1: %w (version v1 keeps its files under book h1)", database.ErrBookIsRetiredShell)
	d.svc.EXPECT().RestoreAudiobook(mock.Anything, "s1").Return(nil, refused)
	c, w := newCtx("POST", "/audiobooks/s1/restore", nil, p("id", "s1"))
	h.RestoreAudiobook(c)
	if w.Code != http.StatusConflict {
		t.Fatalf("want 409, got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "retired version") {
		t.Errorf("the 409 should carry the reason, got %s", w.Body.String())
	}
}

// A restore that loses the version-group lock race (versionprimary.LockBookGroups
// gives up after five tries) is transient: 409 with "retry", not the 500 of an
// unclassified failure. Controls: the 500 test above keeps every other error a
// 500, so the 409 is specific to ErrMembershipChanged.
func TestRestoreAudiobook_MembershipChangedIsAConflictToRetry(t *testing.T) {
	h, d := newHandler(t)
	changed := fmt.Errorf("lock version groups of [s1]: %w", versionprimary.ErrMembershipChanged)
	d.svc.EXPECT().RestoreAudiobook(mock.Anything, "s1").Return(nil, changed)
	c, w := newCtx("POST", "/audiobooks/s1/restore", nil, p("id", "s1"))
	h.RestoreAudiobook(c)
	if w.Code != http.StatusConflict {
		t.Fatalf("want 409, got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "retry") {
		t.Errorf("the 409 should say to retry, got %s", w.Body.String())
	}
}

func TestReconcileAudiobookFiles_NotFound(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().GetBookByID("x").Return(nil, errString("nope"))
	c, w := newCtx("POST", "/audiobooks/x/reconcile-files", nil, p("id", "x"))
	h.ReconcileAudiobookFiles(c)
	if w.Code != http.StatusNotFound {
		t.Fatalf("want 404, got %d", w.Code)
	}
}

func TestReconcileAudiobookFiles_NoFiles(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().GetBookByID("b1").Return(&database.Book{ID: "b1"}, nil)
	d.store.EXPECT().GetBookFiles("b1").Return([]database.BookFile{}, nil)
	c, w := newCtx("POST", "/audiobooks/b1/reconcile-files", nil, p("id", "b1"))
	h.ReconcileAudiobookFiles(c)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
}

// ---- cover / get ----

func TestServeAudiobookCover_NoRootDir(t *testing.T) {
	// config.AppConfig.RootDir is empty in the test environment; SanitizeFilename
	// maps "" → "_" so the id check is bypassed and the handler returns 500 on the
	// unconfigured root_dir, matching the original behavior.
	h, _ := newHandler(t)
	c, w := newCtx("GET", "/audiobooks/b1/cover", nil, p("id", "b1"))
	h.ServeAudiobookCover(c)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("want 500, got %d", w.Code)
	}
}

func TestGetAudiobook(t *testing.T) {
	h, d := newHandler(t)
	d.svc.EXPECT().GetAudiobook(mock.Anything, "b1").Return(&database.Book{ID: "b1", Title: "T"}, nil)
	c, w := newCtx("GET", "/audiobooks/b1", nil, p("id", "b1"))
	h.GetAudiobook(c)
	if w.Code != http.StatusOK || d.rec.enrichCalls != 1 {
		t.Fatalf("want 200 + enrich, got %d enrich=%d", w.Code, d.rec.enrichCalls)
	}
}

func TestGetAudiobook_NotFound(t *testing.T) {
	h, d := newHandler(t)
	d.svc.EXPECT().GetAudiobook(mock.Anything, "x").Return(nil, errString("not found"))
	c, w := newCtx("GET", "/audiobooks/x", nil, p("id", "x"))
	h.GetAudiobook(c)
	if w.Code != http.StatusNotFound {
		t.Fatalf("want 404, got %d", w.Code)
	}
}

// ---- files / segments ----

func TestListAudiobookSegments(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().GetBookByID("b1").Return(&database.Book{ID: "b1"}, nil)
	d.store.EXPECT().GetBookFiles("b1").Return([]database.BookFile{{ID: "f1", BookID: "b1"}}, nil)
	c, w := newCtx("GET", "/audiobooks/b1/segments", nil, p("id", "b1"))
	h.ListAudiobookSegments(c)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
}

func TestListBookFiles(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().GetBookFiles("b1").Return([]database.BookFile{{ID: "f1", BookID: "b1"}}, nil)
	c, w := newCtx("GET", "/audiobooks/b1/files", nil, p("id", "b1"))
	h.ListBookFiles(c)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
}

// The wire unit of "duration" is seconds, including for a row written before
// the storage chokepoint repaired millisecond values.
func TestListBookFiles_DurationIsSeconds(t *testing.T) {
	h, d := newHandler(t)
	const size = 57_600_000 // one hour at 128 kbps
	legacyMillis, seconds := 3_600_000, 3600
	d.store.EXPECT().GetBookFiles("b1").Return([]database.BookFile{
		{ID: "ms", BookID: "b1", FileSize: size, Duration: &legacyMillis},
		{ID: "s", BookID: "b1", FileSize: size, Duration: &seconds},
	}, nil)
	c, w := newCtx("GET", "/audiobooks/b1/files?disk_check=false", nil, p("id", "b1"))
	h.ListBookFiles(c)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
	var env struct {
		Data struct {
			Files []struct {
				ID       string `json:"id"`
				Duration int    `json:"duration"`
			} `json:"files"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode: %v (%s)", err, w.Body.String())
	}
	if len(env.Data.Files) != 2 {
		t.Fatalf("want two files, got %s", w.Body.String())
	}
	for _, f := range env.Data.Files {
		if f.Duration != 3600 {
			t.Errorf("file %s duration = %d, want 3600 seconds", f.ID, f.Duration)
		}
	}
}

// TestListBookFiles_FileExistsIsLiveDiskCheck: file_exists must come from the
// disk, not from !Missing. A row whose stored flag says present but whose path
// is gone used to read file_exists=true; the stored flag is still reported, as
// "missing", so a caller can see the two disagree.
func TestListBookFiles_FileExistsIsLiveDiskCheck(t *testing.T) {
	dir := t.TempDir()
	present := filepath.Join(dir, "a.m4b")
	if err := os.WriteFile(present, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	gone := filepath.Join(dir, "gone.m4b")
	h, d := newHandler(t)
	d.store.EXPECT().GetBookFiles("b1").Return([]database.BookFile{
		{ID: "f1", BookID: "b1", FilePath: present, Missing: true},
		{ID: "f2", BookID: "b1", FilePath: gone, Missing: false},
	}, nil)
	c, w := newCtx("GET", "/audiobooks/b1/files", nil, p("id", "b1"))
	h.ListBookFiles(c)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
	var env struct {
		Data struct {
			Files []struct {
				ID         string `json:"id"`
				Missing    bool   `json:"missing"`
				FileExists *bool  `json:"file_exists"`
			} `json:"files"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode: %v (%s)", err, w.Body.String())
	}
	files := env.Data.Files
	if len(files) != 2 {
		t.Fatalf("want 2 files, got %d (%s)", len(files), w.Body.String())
	}
	f1, f2 := files[0], files[1]
	if f1.FileExists == nil || !*f1.FileExists || !f1.Missing {
		t.Fatalf("f1: want file_exists=true missing=true, got %+v", f1)
	}
	if f2.FileExists == nil || *f2.FileExists || f2.Missing {
		t.Fatalf("f2: want file_exists=false missing=false, got %+v", f2)
	}
}

// TestListAudiobookSegments_FileExistsIsLiveDiskCheck: same contract on the
// legacy segments endpoint.
func TestListAudiobookSegments_FileExistsIsLiveDiskCheck(t *testing.T) {
	gone := filepath.Join(t.TempDir(), "gone.mp3")
	h, d := newHandler(t)
	d.store.EXPECT().GetBookByID("b1").Return(&database.Book{ID: "b1"}, nil)
	d.store.EXPECT().GetBookFiles("b1").Return([]database.BookFile{
		{ID: "f1", BookID: "b1", FilePath: gone, Missing: false},
	}, nil)
	c, w := newCtx("GET", "/audiobooks/b1/segments", nil, p("id", "b1"))
	h.ListAudiobookSegments(c)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
	var env struct {
		Data []struct {
			Missing    bool  `json:"missing"`
			FileExists *bool `json:"file_exists"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode: %v (%s)", err, w.Body.String())
	}
	segs := env.Data
	if len(segs) != 1 || segs[0].FileExists == nil || *segs[0].FileExists || segs[0].Missing {
		t.Fatalf("want one segment file_exists=false missing=false, got %s", w.Body.String())
	}
}

// TestListBookFiles_DiskCheckFalseSkipsStat: the opt-out reports unknown, never
// a guessed true/false.
func TestListBookFiles_DiskCheckFalseSkipsStat(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().GetBookFiles("b1").Return([]database.BookFile{
		{ID: "f1", BookID: "b1", FilePath: filepath.Join(t.TempDir(), "gone.m4b")},
	}, nil)
	c, w := newCtx("GET", "/audiobooks/b1/files?disk_check=false", nil, p("id", "b1"))
	h.ListBookFiles(c)
	var env struct {
		Data struct {
			Files []struct {
				FileExists     *bool  `json:"file_exists"`
				FileCheckError string `json:"file_check_error"`
			} `json:"files"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(env.Data.Files) != 1 || env.Data.Files[0].FileExists != nil || env.Data.Files[0].FileCheckError != "not checked" {
		t.Fatalf("want file_exists=null file_check_error=not checked, got %s", w.Body.String())
	}
}

// retiredReadingStore advertises database.RetiredBookFileReader on top of the
// mock, the way the production store does; only the include-retired listing is
// real, the other readers are never reached by ListBookFiles.
type retiredReadingStore struct {
	audiobookshandler.AudiobooksStore
	all []database.BookFile
}

func (s retiredReadingStore) GetBookFilesIncludingRetired(string) ([]database.BookFile, error) {
	return s.all, nil
}
func (retiredReadingStore) GetRetiredBookFiles(string) ([]database.BookFile, error) { return nil, nil }
func (retiredReadingStore) GetAllBookFilesCoreIncludingRetired() ([]database.BookFileCore, error) {
	return nil, nil
}
func (retiredReadingStore) GetRetiredVersionsFromBook(string) ([]database.BookVersion, error) {
	return nil, nil
}
func (retiredReadingStore) GetBookFileByPIDIncludingRetired(string) (*database.BookFile, error) {
	return nil, nil
}
func (retiredReadingStore) GetBookFileByPathIncludingRetired(string) (*database.BookFile, error) {
	return nil, nil
}

// TestListBookFiles_IncludeRetired: the default listing never shows a retired
// row (the store's GetBookFiles is the only read); ?include_retired=true reads
// through the retired reader instead and flags each retired row.
func TestListBookFiles_IncludeRetired(t *testing.T) {
	type resp struct {
		Data struct {
			Files []struct {
				ID        string `json:"id"`
				Retired   bool   `json:"retired"`
				VersionID string `json:"version_id"`
			} `json:"files"`
		} `json:"data"`
	}
	live := database.BookFile{ID: "live", BookID: "b1", FilePath: "/lib/b1/01.m4b"}
	gone := database.BookFile{ID: "gone", BookID: "b1", FilePath: "/lib/shell/01.m4b", Retired: true, VersionID: "v-retired"}

	t.Run("default is live only", func(t *testing.T) {
		h, d := newHandlerWithStore(t, func(m *audiobooksmocks.MockAudiobooksStore) audiobookshandler.AudiobooksStore {
			return retiredReadingStore{AudiobooksStore: m, all: []database.BookFile{live, gone}}
		})
		d.store.EXPECT().GetBookFiles("b1").Return([]database.BookFile{live}, nil)
		c, w := newCtx("GET", "/audiobooks/b1/files?disk_check=false", nil, p("id", "b1"))
		h.ListBookFiles(c)
		var env resp
		if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if len(env.Data.Files) != 1 || env.Data.Files[0].ID != "live" || env.Data.Files[0].Retired {
			t.Fatalf("want only the live row, got %s", w.Body.String())
		}
	})
	t.Run("include_retired adds and flags", func(t *testing.T) {
		h, _ := newHandlerWithStore(t, func(m *audiobooksmocks.MockAudiobooksStore) audiobookshandler.AudiobooksStore {
			return retiredReadingStore{AudiobooksStore: m, all: []database.BookFile{live, gone}}
		})
		c, w := newCtx("GET", "/audiobooks/b1/files?disk_check=false&include_retired=true", nil, p("id", "b1"))
		h.ListBookFiles(c)
		var env resp
		if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if len(env.Data.Files) != 2 {
			t.Fatalf("want both rows, got %s", w.Body.String())
		}
		if env.Data.Files[0].Retired || !env.Data.Files[1].Retired || env.Data.Files[1].VersionID != "v-retired" {
			t.Fatalf("want the second row flagged retired with its version, got %s", w.Body.String())
		}
	})
	t.Run("only true counts", func(t *testing.T) {
		h, d := newHandlerWithStore(t, func(m *audiobooksmocks.MockAudiobooksStore) audiobookshandler.AudiobooksStore {
			return retiredReadingStore{AudiobooksStore: m, all: []database.BookFile{live, gone}}
		})
		d.store.EXPECT().GetBookFiles("b1").Return([]database.BookFile{live}, nil)
		c, w := newCtx("GET", "/audiobooks/b1/files?disk_check=false&include_retired=1", nil, p("id", "b1"))
		h.ListBookFiles(c)
		var env resp
		if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if len(env.Data.Files) != 1 {
			t.Fatalf("include_retired=1 must not include retired rows, got %s", w.Body.String())
		}
	})
}

func TestPatchBookFile_NotFound(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().PatchBookFileFields("b1", "f1", mock.Anything).Return(nil, nil, nil)
	c, w := newCtx("PATCH", "/audiobooks/b1/files/f1", map[string]any{"skip_scan": true},
		gin.Params{{Key: "id", Value: "b1"}, {Key: "file_id", Value: "f1"}})
	h.PatchBookFile(c)
	if w.Code != http.StatusNotFound {
		t.Fatalf("want 404, got %d", w.Code)
	}
}

func TestPatchBookFile_Success(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().PatchBookFileFields("b1", "f1", mock.MatchedBy(func(p database.BookFileFieldPatch) bool {
		return p.SkipScan != nil && *p.SkipScan && p.TrackNumber == nil && p.DiscNumber == nil && p.DownloadHash == nil
	})).Return(&database.BookFile{ID: "f1"}, &database.BookFile{ID: "f1", SkipScan: true}, nil)
	c, w := newCtx("PATCH", "/audiobooks/b1/files/f1", map[string]any{"skip_scan": true},
		gin.Params{{Key: "id", Value: "b1"}, {Key: "file_id", Value: "f1"}})
	h.PatchBookFile(c)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
}

func TestPatchBookFile_SetsDownloadHash(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().PatchBookFileFields("b1", "f1", mock.MatchedBy(func(p database.BookFileFieldPatch) bool {
		return p.DownloadHash != nil && *p.DownloadHash == "abc123" && p.SkipScan == nil
	})).Return(&database.BookFile{ID: "f1"}, &database.BookFile{ID: "f1", DownloadHash: "abc123"}, nil)
	c, w := newCtx("PATCH", "/audiobooks/b1/files/f1", map[string]any{"download_hash": "abc123"},
		gin.Params{{Key: "id", Value: "b1"}, {Key: "file_id", Value: "f1"}})
	h.PatchBookFile(c)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
}

// Un-ticking skip_scan must reach the store as an explicit false. It goes
// through the field-level PatchBookFileFields, never an upsert: the upsert paths
// keep a stored true when the incoming value is the zero false.
func TestPatchBookFile_ClearsSkipScanViaFieldPatch(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().PatchBookFileFields("b1", "f1", mock.MatchedBy(func(p database.BookFileFieldPatch) bool {
		return p.SkipScan != nil && !*p.SkipScan
	})).Return(&database.BookFile{ID: "f1", SkipScan: true}, &database.BookFile{ID: "f1"}, nil)
	c, w := newCtx("PATCH", "/audiobooks/b1/files/f1", map[string]any{"skip_scan": false},
		gin.Params{{Key: "id", Value: "b1"}, {Key: "file_id", Value: "f1"}})
	h.PatchBookFile(c)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
}

func TestExtractTrackInfo(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().GetBookByID("b1").Return(&database.Book{ID: "b1"}, nil)
	d.store.EXPECT().GetBookFiles("b1").Return([]database.BookFile{}, nil)
	c, w := newCtx("POST", "/audiobooks/b1/extract-track-info", nil, p("id", "b1"))
	h.ExtractTrackInfo(c)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
}

func TestRelocateBookFiles_BadRequest(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().GetBookByID("b1").Return(&database.Book{ID: "b1"}, nil)
	d.store.EXPECT().GetBookFiles("b1").Return([]database.BookFile{}, nil)
	c, w := newCtx("POST", "/audiobooks/b1/relocate", map[string]any{}, p("id", "b1"))
	h.RelocateBookFiles(c)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("want 400, got %d", w.Code)
	}
}

// TestRelocateBookFiles_RejectsDisallowedPath verifies the relocate target is
// gated by the allow-list: a clean absolute path outside the allowed roots
// (RootDir empty + default prefixes in tests) is rejected (go/path-injection).
func TestRelocateBookFiles_RejectsDisallowedPath(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().GetBookByID("b1").Return(&database.Book{ID: "b1"}, nil)
	d.store.EXPECT().GetBookFiles("b1").Return([]database.BookFile{{ID: "s1", BookID: "b1"}}, nil)
	c, w := newCtx("POST", "/audiobooks/b1/relocate",
		map[string]any{"segment_id": "s1", "new_path": "/etc/cron.d/evil"}, p("id", "b1"))
	h.RelocateBookFiles(c)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("want 400, got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "not in an allowed directory") {
		t.Fatalf("expected allow-list rejection, got: %s", w.Body.String())
	}
}

// A file record names one audio file. Relocating one onto a folder used to store
// the folder as its path; the mocked store has no UpdateBookFile expectation, so
// a write fails the test.
func TestRelocateBookFiles_RejectsFolderAsFile(t *testing.T) {
	h, d := newHandler(t)
	folder := t.TempDir()
	roots.InstallForTest(t).AddForTest(t, folder, "test")
	album := filepath.Join(folder, "Album")
	if err := os.Mkdir(album, 0o755); err != nil {
		t.Fatal(err)
	}
	d.store.EXPECT().GetBookByID("b1").Return(&database.Book{ID: "b1"}, nil)
	d.store.EXPECT().GetBookFiles("b1").Return([]database.BookFile{{ID: "s1", BookID: "b1"}}, nil)
	c, w := newCtx("POST", "/audiobooks/b1/relocate",
		map[string]any{"segment_id": "s1", "new_path": album}, p("id", "b1"))
	h.RelocateBookFiles(c)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "not a file") {
		t.Fatalf("want 400 naming a folder, got %d: %s", w.Code, w.Body.String())
	}
}

func TestGetSegmentTags_SegmentNotFound(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().GetBookByID("b1").Return(&database.Book{ID: "b1"}, nil)
	d.store.EXPECT().GetBookFileByID("b1", "s1").Return(nil, nil)
	c, w := newCtx("GET", "/audiobooks/b1/segments/s1/tags", nil,
		gin.Params{{Key: "id", Value: "b1"}, {Key: "segmentId", Value: "s1"}})
	h.GetSegmentTags(c)
	if w.Code != http.StatusNotFound {
		t.Fatalf("want 404, got %d", w.Code)
	}
}

// ---- metadata history / undo / field states ----

func TestGetBookMetadataHistory(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().GetBookChangeHistory("b1", 100).Return([]database.MetadataChangeRecord{}, nil)
	c, w := newCtx("GET", "/audiobooks/b1/metadata-history", nil, p("id", "b1"))
	h.GetBookMetadataHistory(c)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
}

func TestGetAudiobookFieldStates(t *testing.T) {
	h, d := newHandler(t)
	d.rec.fieldStatesVal = map[string]any{"title": "locked"}
	c, w := newCtx("GET", "/audiobooks/b1/field-states", nil, p("id", "b1"))
	h.GetAudiobookFieldStates(c)
	if w.Code != http.StatusOK || d.rec.fieldStatesCalls != 1 {
		t.Fatalf("want 200 + 1 call, got %d calls=%d", w.Code, d.rec.fieldStatesCalls)
	}
}

func TestGetFieldMetadataHistory(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().GetMetadataChangeHistory("b1", "title", 50).Return([]database.MetadataChangeRecord{}, nil)
	c, w := newCtx("GET", "/audiobooks/b1/metadata-history/title", nil,
		gin.Params{{Key: "id", Value: "b1"}, {Key: "field", Value: "title"}})
	h.GetFieldMetadataHistory(c)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
}

func TestUndoMetadataChange_NoHistory(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().GetMetadataChangeHistory("b1", "title", 1).Return([]database.MetadataChangeRecord{}, nil)
	c, w := newCtx("POST", "/audiobooks/b1/metadata-history/title/undo", nil,
		gin.Params{{Key: "id", Value: "b1"}, {Key: "field", Value: "title"}})
	h.UndoMetadataChange(c)
	if w.Code != http.StatusNotFound {
		t.Fatalf("want 404, got %d", w.Code)
	}
}

func TestUndoLastApply_NoHistory(t *testing.T) {
	h, d := newHandler(t)
	d.metaFetch.EXPECT().UndoLastApply("b1").Return(nil, metafetch.ErrNoApplyToUndo)
	c, w := newCtx("POST", "/audiobooks/b1/undo-last-apply", nil, p("id", "b1"))
	h.UndoLastApply(c)
	if w.Code != http.StatusNotFound {
		t.Fatalf("want 404, got %d", w.Code)
	}
}

func TestGetAudiobookExternalIDs_NoStore(t *testing.T) {
	h, _ := newHandler(t)
	// rec.extIDStore is nil by default
	c, w := newCtx("GET", "/audiobooks/b1/external-ids", nil, p("id", "b1"))
	h.GetAudiobookExternalIDs(c)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
}

func TestGetAudiobookExternalIDs_WithStore(t *testing.T) {
	h, d := newHandler(t)
	eid := audiobooksmocks.NewMockExternalIDStore(t)
	eid.EXPECT().GetExternalIDsForBook("b1").Return([]database.ExternalIDMapping{{Source: "itunes"}}, nil)
	d.rec.extIDStore = eid
	c, w := newCtx("GET", "/audiobooks/b1/external-ids", nil, p("id", "b1"))
	h.GetAudiobookExternalIDs(c)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
}

// ---- changelog / changes ----

func TestGetBookChangelog(t *testing.T) {
	h, d := newHandler(t)
	d.changelog.EXPECT().GetBookChangelog("b1", mock.Anything).Return(nil, nil)
	c, w := newCtx("GET", "/audiobooks/b1/changelog", nil, p("id", "b1"))
	h.GetBookChangelog(c)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
}

func TestGetBookChanges(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().GetBookChanges("b1").Return(nil, nil)
	c, w := newCtx("GET", "/audiobooks/b1/changes", nil, p("id", "b1"))
	h.GetBookChanges(c)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
}

// ---- tags ----

func TestGetAudiobookTags(t *testing.T) {
	h, d := newHandler(t)
	d.svc.EXPECT().GetAudiobookTags(mock.Anything, "b1", "", "").Return(map[string]any{"ok": true}, nil)
	c, w := newCtx("GET", "/audiobooks/b1/tags", nil, p("id", "b1"))
	h.GetAudiobookTags(c)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
}

func TestGetAudiobookTags_BadSnapshot(t *testing.T) {
	h, _ := newHandler(t)
	c, w := newCtx("GET", "/audiobooks/b1/tags?snapshot_ts=notatime", nil, p("id", "b1"))
	h.GetAudiobookTags(c)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("want 400, got %d", w.Code)
	}
}

func TestListAllUserTags(t *testing.T) {
	h, d := newHandler(t)
	d.svc.EXPECT().ListAllUserTags().Return(nil, nil)
	c, w := newCtx("GET", "/tags", nil, nil)
	h.ListAllUserTags(c)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
}

func TestGetBookUserTags(t *testing.T) {
	h, d := newHandler(t)
	d.svc.EXPECT().GetBookUserTags("b1").Return(nil, nil)
	c, w := newCtx("GET", "/audiobooks/b1/user-tags", nil, p("id", "b1"))
	h.GetBookUserTags(c)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
}

func TestGetBookTagsDetailed(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().GetBookTagsDetailed("b1").Return(nil, nil)
	c, w := newCtx("GET", "/audiobooks/b1/tags-detailed", nil, p("id", "b1"))
	h.GetBookTagsDetailed(c)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
}

func TestBatchUpdateTags(t *testing.T) {
	h, d := newHandler(t)
	d.svc.EXPECT().BatchUpdateUserTags([]string{"b1"}, []string{"new"}, []string{}).Return(1, nil)
	c, w := newCtx("POST", "/audiobooks/batch-tags",
		map[string]any{"book_ids": []string{"b1"}, "add_tags": []string{"new"}}, nil)
	h.BatchUpdateTags(c)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
}

func TestBatchUpdateTags_MissingBookIDs(t *testing.T) {
	h, _ := newHandler(t)
	c, w := newCtx("POST", "/audiobooks/batch-tags", map[string]any{"add_tags": []string{"x"}}, nil)
	h.BatchUpdateTags(c)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("want 400, got %d", w.Code)
	}
}

// ---- CRUD / batch ----

func TestUpdateAudiobook_NotFound(t *testing.T) {
	h, d := newHandler(t)
	d.updater.EXPECT().UpdateAudiobookWithWarnings(mock.Anything, "x", mock.Anything).Return(nil, nil, errString("not found"))
	c, w := newCtx("PUT", "/audiobooks/x", map[string]any{"title": "T"}, p("id", "x"))
	h.UpdateAudiobook(c)
	if w.Code != http.StatusNotFound {
		t.Fatalf("want 404, got %d", w.Code)
	}
}

func TestUpdateAudiobook_Success(t *testing.T) {
	h, d := newHandler(t)
	d.updater.EXPECT().UpdateAudiobookWithWarnings(mock.Anything, "b1", mock.Anything).
		Return(&database.Book{ID: "b1", Title: "New"}, nil, nil)
	d.svc.EXPECT().InvalidateListCache().Return()
	c, w := newCtx("PUT", "/audiobooks/b1", map[string]any{"title": "New"}, p("id", "b1"))
	h.UpdateAudiobook(c)
	if w.Code != http.StatusOK || d.rec.enrichCalls != 1 {
		t.Fatalf("want 200 + enrich, got %d enrich=%d (%s)", w.Code, d.rec.enrichCalls, w.Body.String())
	}
}

// An edit that committed only in part (its field locks were not saved) is a
// 200 -- the edit landed -- whose body is the book plus "warnings", so the
// client can say so. A clean edit carries no "warnings" key.
func TestUpdateAudiobook_PartialSaveReturnsWarnings(t *testing.T) {
	h, d := newHandler(t)
	warn := "the edit was saved but its field locks and overrides were not (a later metadata fetch may overwrite the edited fields): disk full"
	d.updater.EXPECT().UpdateAudiobookWithWarnings(mock.Anything, "b1", mock.Anything).
		Return(&database.Book{ID: "b1", Title: "New"}, []string{warn}, nil)
	d.svc.EXPECT().InvalidateListCache().Return()
	c, w := newCtx("PUT", "/audiobooks/b1", map[string]any{"title": "New"}, p("id", "b1"))
	h.UpdateAudiobook(c)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d (%s)", w.Code, w.Body.String())
	}
	var body struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v (%s)", err, w.Body.String())
	}
	if body.Data["title"] != "New" || body.Data["id"] != "b1" {
		t.Fatalf("the book stays a flat object: %v", body.Data)
	}
	ws, ok := body.Data["warnings"].([]any)
	if !ok || len(ws) != 1 || ws[0] != warn {
		t.Fatalf("want warnings [%q], got %v", warn, body.Data["warnings"])
	}
}

func TestUpdateAudiobook_CleanSaveHasNoWarningsKey(t *testing.T) {
	h, d := newHandler(t)
	d.updater.EXPECT().UpdateAudiobookWithWarnings(mock.Anything, "b1", mock.Anything).
		Return(&database.Book{ID: "b1", Title: "New"}, nil, nil)
	d.svc.EXPECT().InvalidateListCache().Return()
	c, w := newCtx("PUT", "/audiobooks/b1", map[string]any{"title": "New"}, p("id", "b1"))
	h.UpdateAudiobook(c)
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), `"warnings"`) {
		t.Fatalf("want 200 without warnings, got %d (%s)", w.Code, w.Body.String())
	}
}

// tagEdited is book b1 as the update service returns it from an edit that
// changed something a file tag holds.
func tagEdited(path string) *database.Book {
	now := time.Now().Add(time.Minute)
	return &database.Book{ID: "b1", Title: "New", FilePath: path, MetadataUpdatedAt: &now}
}

// writeBackWarnings runs PUT /audiobooks/b1 for a book with a file, with the
// write-back failing as writeErr says, and returns the response's "warnings".
func writeBackWarnings(t *testing.T, existing []string, writeErr error) []any {
	t.Helper()
	h, d := newHandler(t)
	h.SetEditWriteBack(func(context.Context, string) error { return writeErr })
	d.updater.EXPECT().UpdateAudiobookWithWarnings(mock.Anything, "b1", mock.Anything).
		Return(tagEdited("/lib/book.m4b"), existing, nil)
	d.svc.EXPECT().InvalidateListCache().Return()
	c, w := newCtx("PUT", "/audiobooks/b1", map[string]any{"title": "New"}, p("id", "b1"))
	h.UpdateAudiobook(c)
	if w.Code != http.StatusOK {
		t.Fatalf("a failed write-back must not fail the committed edit: want 200, got %d (%s)", w.Code, w.Body.String())
	}
	var body struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v (%s)", err, w.Body.String())
	}
	ws, _ := body.Data["warnings"].([]any)
	return ws
}

// A verify_after_write failure of the file write-back is a 200 whose warnings
// name the keys that did not stick, after the update service's own warnings.
func TestUpdateAudiobook_VerifyFailureWarnsWithKeys(t *testing.T) {
	verr := &tagger.VerifyAfterWriteError{
		Path: "/lib/book.m4b",
		Keys: []string{"PUBLISHER", "TITLE"},
		Diffs: []tagger.KeyDiff{
			{Key: "PUBLISHER", Want: []string{"P"}},
			{Key: "TITLE", Want: []string{"New"}, Got: []string{"Old"}},
		},
	}
	ws := writeBackWarnings(t, []string{"locks not saved"}, fmt.Errorf("write metadata to x: %w", verr))
	if len(ws) != 2 || ws[0] != "locks not saved" {
		t.Fatalf("want the service warning then the write-back warning, got %v", ws)
	}
	got, _ := ws[1].(string)
	if !strings.Contains(got, "PUBLISHER, TITLE") || !strings.Contains(got, "did not stick") {
		t.Fatalf("the warning must name the keys that did not stick: %q", got)
	}
}

// Any other write-back failure is a warning too, not a silent log line.
func TestUpdateAudiobook_WriteBackFailureWarns(t *testing.T) {
	ws := writeBackWarnings(t, nil, errors.New("unsupported file format: .xyz"))
	if len(ws) != 1 {
		t.Fatalf("want one warning, got %v", ws)
	}
	got, _ := ws[0].(string)
	if !strings.Contains(got, "writing it to the audio file failed") || !strings.Contains(got, "unsupported file format") {
		t.Fatalf("the warning must say the file write failed and why: %q", got)
	}
}

// A write that goes on after the reply is said as such, not as a failure.
func TestUpdateAudiobook_PendingWriteBackSaysSo(t *testing.T) {
	ws := writeBackWarnings(t, nil, audiobookshandler.ErrWriteBackPending)
	if len(ws) != 1 || ws[0] != audiobookshandler.ErrWriteBackPending.Error() {
		t.Fatalf("got %v", ws)
	}
}

// The write-back gets the request's ctx values, so an opt-out such as
// tagger.WithoutBackup reaches the tag writer.
func TestUpdateAudiobook_WriteBackGetsTheRequestContext(t *testing.T) {
	h, d := newHandler(t)
	var wanted []bool
	h.SetEditWriteBack(func(ctx context.Context, id string) error {
		if id != "b1" {
			t.Errorf("wrote book %q", id)
		}
		wanted = append(wanted, tagger.BackupWanted(ctx))
		return nil
	})
	d.updater.EXPECT().UpdateAudiobookWithWarnings(mock.Anything, "b1", mock.Anything).
		Return(tagEdited("/lib/book.m4b"), nil, nil)
	d.svc.EXPECT().InvalidateListCache().Return()
	c, _ := newCtx("PUT", "/audiobooks/b1", map[string]any{"title": "New"}, p("id", "b1"))
	c.Request = c.Request.WithContext(tagger.WithoutBackup(c.Request.Context()))
	h.UpdateAudiobook(c)
	if len(wanted) != 1 || wanted[0] {
		t.Fatalf("BackupWanted at the write-back = %v, want [false]", wanted)
	}
}

// A bulk edit queues one file write for the books whose tags it changed, and
// names the job in the reply. With none changed it queues nothing.
func TestBatchUpdateAudiobooks_QueuesTheFileWrite(t *testing.T) {
	for _, tc := range []struct {
		name    string
		changed []string
		err     error
		wantOp  string
	}{
		{"tags changed", []string{"b1", "b2"}, nil, "op-1"},
		{"no tag changed", nil, nil, ""},
		{"job not queued", []string{"b1"}, errors.New("registry stopped"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, d := newHandler(t)
			var queued [][]string
			h.SetBatchWriteBack(func(_ context.Context, ids []string) (string, error) {
				queued = append(queued, ids)
				if tc.err != nil {
					return "", tc.err
				}
				return "op-1", nil
			})
			d.batchSvc.EXPECT().UpdateAudiobooks(mock.Anything).
				Return(&batch.BatchResponse{Success: 2, Total: 2, TagsChanged: tc.changed})
			d.svc.EXPECT().InvalidateListCache().Return().Maybe()
			c, w := newCtx("POST", "/audiobooks/batch",
				map[string]any{"ids": []string{"b1", "b2"}, "updates": map[string]any{"publisher": "P"}}, nil)
			h.BatchUpdateAudiobooks(c)
			if w.Code != http.StatusOK {
				t.Fatalf("want 200, got %d (%s)", w.Code, w.Body.String())
			}
			if len(tc.changed) == 0 && len(queued) != 0 || len(tc.changed) > 0 && (len(queued) != 1 || !slices.Equal(queued[0], tc.changed)) {
				t.Errorf("queued %v, want %v once", queued, tc.changed)
			}
			var body struct {
				Data struct {
					Op string `json:"write_back_operation_id"`
				} `json:"data"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body.Data.Op != tc.wantOp {
				t.Errorf("operation id = %q (%v), want %q", body.Data.Op, err, tc.wantOp)
			}
		})
	}
}

func TestWriteBackWarning_Shapes(t *testing.T) {
	if got := audiobookshandler.WriteBackWarning(tagger.ErrVerifyAfterWrite); !strings.Contains(got, "could not be verified") {
		t.Fatalf("a bare ErrVerifyAfterWrite names no keys: %q", got)
	}
	long := audiobookshandler.WriteBackWarning(errors.New(strings.Repeat("x", 5000)))
	if len(long) > 400 {
		t.Fatalf("the error text must be bounded, got %d bytes", len(long))
	}
}

func TestUpdateAudiobook_ProtectedPathSkipsWriteBack(t *testing.T) {
	h, d := newHandler(t)
	d.rec.protectedReturn = true // isProtectedPath returns true → write-back skipped
	d.updater.EXPECT().UpdateAudiobookWithWarnings(mock.Anything, "b1", mock.Anything).
		Return(tagEdited("/protected/book.m4b"), nil, nil)
	h.SetEditWriteBack(func(context.Context, string) error {
		t.Error("a protected book's files were written")
		return nil
	})
	d.svc.EXPECT().InvalidateListCache().Return()
	c, w := newCtx("PUT", "/audiobooks/b1", map[string]any{"title": "New"}, p("id", "b1"))
	h.UpdateAudiobook(c)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d (%s)", w.Code, w.Body.String())
	}
	// isProtectedPath must have been consulted with the updated file path.
	if len(d.rec.protectedPaths) != 1 || d.rec.protectedPaths[0] != "/protected/book.m4b" {
		t.Fatalf("expected isProtectedPath called once with the file path, got %v", d.rec.protectedPaths)
	}
}

func TestDeleteAudiobook(t *testing.T) {
	h, d := newHandler(t)
	d.svc.EXPECT().DeleteAudiobook(mock.Anything, "b1", mock.Anything).Return(map[string]any{"deleted": true}, nil)
	c, w := newCtx("DELETE", "/audiobooks/b1", nil, p("id", "b1"))
	h.DeleteAudiobook(c)
	if w.Code != http.StatusOK || len(d.rec.publishedEvents) != 1 {
		t.Fatalf("want 200 + 1 event, got %d events=%d", w.Code, len(d.rec.publishedEvents))
	}
}

func TestDeleteAudiobook_Conflict(t *testing.T) {
	h, d := newHandler(t)
	d.svc.EXPECT().DeleteAudiobook(mock.Anything, "b1", mock.Anything).Return(nil, errString("already soft deleted"))
	c, w := newCtx("DELETE", "/audiobooks/b1", nil, p("id", "b1"))
	h.DeleteAudiobook(c)
	if w.Code != http.StatusConflict {
		t.Fatalf("want 409, got %d", w.Code)
	}
}

func TestBatchUpdateAudiobooks(t *testing.T) {
	h, d := newHandler(t)
	d.batchSvc.EXPECT().UpdateAudiobooks(mock.Anything).Return(&batch.BatchResponse{})
	c, w := newCtx("POST", "/audiobooks/batch", map[string]any{"ids": []string{}}, nil)
	h.BatchUpdateAudiobooks(c)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
}

func TestBatchOperations_NoOps(t *testing.T) {
	h, _ := newHandler(t)
	c, w := newCtx("POST", "/audiobooks/batch-operations", map[string]any{"operations": []any{}}, nil)
	h.BatchOperations(c)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("want 400, got %d", w.Code)
	}
}

func TestBatchOperations_Success(t *testing.T) {
	h, d := newHandler(t)
	d.batchSvc.EXPECT().ExecuteOperations(mock.Anything).Return(&batch.BatchResponse{})
	c, w := newCtx("POST", "/audiobooks/batch-operations",
		map[string]any{"operations": []map[string]any{{"id": "b1", "action": "update"}}}, nil)
	h.BatchOperations(c)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d (%s)", w.Code, w.Body.String())
	}
}

// N-3. The signed-in user's id reaches the enqueue, so the operation row names
// who may cancel their own preview; with no user (auth off) it is empty.
func TestPreviewPurgeSoftDeleted_PassesTheRequestingUserToTheEnqueue(t *testing.T) {
	h, _ := newHandler(t)
	rec := &purgeEnqueueRecorder{}
	h.SetPurgeEnqueuer(rec.enqueue)

	c, w := newCtx("POST", "/audiobooks/purge-soft-deleted/preview", nil, nil)
	c.Set("auth_user", &database.User{ID: "user-bruce", Username: "bruce"})
	h.PreviewPurgeSoftDeleted(c)
	if w.Code != http.StatusAccepted || rec.actor != "user-bruce" {
		t.Fatalf("code %d actor %q, want 202 and user-bruce", w.Code, rec.actor)
	}

	c, w = newCtx("POST", "/audiobooks/purge-soft-deleted/preview", nil, nil)
	h.PreviewPurgeSoftDeleted(c)
	if w.Code != http.StatusAccepted || rec.actor != "" {
		t.Fatalf("code %d actor %q, want 202 and no actor", w.Code, rec.actor)
	}
}

// A series_id that names a series which no longer exists is the caller's bad
// input: 400 naming the series. The store's refusal also says "not found", and
// before it was matched first the handler answered 404 "audiobook not found" for
// a book that is there.
func TestUpdateAudiobook_DeletedSeriesIDIs400NotAnAudiobook404(t *testing.T) {
	h, d := newHandler(t)
	refused := fmt.Errorf("book b1: series 4715 does not exist, so the book cannot be linked to it: %w", database.ErrSeriesNotFound)
	d.updater.EXPECT().UpdateAudiobookWithWarnings(mock.Anything, "b1", mock.Anything).Return(nil, nil, refused)
	c, w := newCtx("PUT", "/audiobooks/b1", map[string]any{"series_id": 4715}, p("id", "b1"))
	h.UpdateAudiobook(c)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("want 400, got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "4715") {
		t.Fatalf("the answer must name the series: %s", w.Body.String())
	}
}

// deletedRecorder is the handler's books publisher in tests: it records each
// book.deleted payload. The embedded nil Publisher panics on any other topic,
// which this handler never publishes.
type deletedRecorder struct {
	topics.Publisher
	rec *recorders
}

func (r deletedRecorder) BookDeleted(_ context.Context, p topics.BookDeletedV1) {
	r.rec.publishedEvents = append(r.rec.publishedEvents, p)
}
