// file: internal/server/handlers/dedup/handler_test.go
// guid: 6d8011eb-bed6-430b-959e-2a2b0738ffbc

// Tests for the dedup-domain handlers. The embedding store is exercised through
// a REAL pebble-backed *database.EmbeddingStore (it is a concrete db type the
// handler holds by pointer, not an interface — it cannot be mocked). The
// surrounding deps (DedupStore, MergeService, DedupEngine) are
// generated mocks and the task client records its starts; publishEvent / markDuplicatesFlaggedDirty are stub funcs
// that record their invocations. There is at least one test per public method.

package deduphandler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/mock"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart/taskstarttest"
	"github.com/falkcorp/audiobook-organizer/internal/books/topics"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	dedupengine "github.com/falkcorp/audiobook-organizer/internal/dedup"
	unifiedpkg "github.com/falkcorp/audiobook-organizer/internal/dedup/unified"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
	deduphandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/dedup"
	dedupmocks "github.com/falkcorp/audiobook-organizer/internal/server/handlers/dedup/mocks"
	"github.com/falkcorp/audiobook-organizer/internal/serverdecode"
	"github.com/falkcorp/mediacore/tasks"
)

func init() { gin.SetMode(gin.TestMode) }

// testDeps bundles the mocks + the real embedding store + the injected-func
// recorders so each test can wire exactly what it needs.
type testDeps struct {
	es           *database.EmbeddingStore
	store        *dedupmocks.MockDedupStore
	seriesBooks  *dedupmocks.MockSeriesBooksStore
	merge        *dedupmocks.MockMergeService
	engine       *dedupmocks.MockDedupEngine
	reg          *taskstarttest.Client
	publishedN   *int
	dirtyReasons *[]string
}

// newHandler builds a Handler backed by a real pebble EmbeddingStore and fresh
// mocks. Any of opReg/merge/engine can be left out of expectations; the typed
// nils are only created when requested via the with* args so the in-method nil
// guards can be exercised.
func newHandler(t *testing.T, opts ...func(*handlerCfg)) (*deduphandler.Handler, testDeps) {
	t.Helper()
	db, err := pebble.Open(t.TempDir(), &pebble.Options{})
	if err != nil {
		t.Fatalf("pebble.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	es := database.NewEmbeddingStore(database.NewGatedDB(db))

	cfg := &handlerCfg{hasReg: true, hasMerge: true, hasEngine: true, hasEmbed: true}
	for _, o := range opts {
		o(cfg)
	}

	store := dedupmocks.NewMockDedupStore(t)
	seriesBooksMock := dedupmocks.NewMockSeriesBooksStore(t)
	mergeMock := dedupmocks.NewMockMergeService(t)
	engineMock := dedupmocks.NewMockDedupEngine(t)
	regMock := &taskstarttest.Client{Ref: tasks.RunRef{ID: "op-123"}}

	publishedN := 0
	dirtyReasons := []string{}

	var embedArg *database.EmbeddingStore
	if cfg.hasEmbed {
		embedArg = es
	}

	var regArg taskstart.Starter
	if cfg.hasReg {
		regArg = taskstart.New(regMock.Provider())
	}
	var mergeArg deduphandler.MergeService
	if cfg.hasMerge {
		mergeArg = mergeMock
	}
	var engineArg deduphandler.DedupEngine
	if cfg.hasEngine {
		engineArg = engineMock
	}

	h := deduphandler.New(
		store,
		seriesBooksMock,
		embedArg,
		regArg,
		mergeArg,
		engineArg,
		mergedCounter{n: &publishedN},
		func(reason string) { dirtyReasons = append(dirtyReasons, reason) },
	)
	// The cap is read the way the server wires it, so withBulkApplyCap applies.
	h.SetBulkApplyMax(func() int { return config.Get().BulkApplyMaxItems })
	return h, testDeps{es, store, seriesBooksMock, mergeMock, engineMock, regMock, &publishedN, &dirtyReasons}
}

type handlerCfg struct {
	hasReg, hasMerge, hasEngine, hasEmbed bool
}

func noReg(c *handlerCfg)    { c.hasReg = false }
func noMerge(c *handlerCfg)  { c.hasMerge = false }
func noEngine(c *handlerCfg) { c.hasEngine = false }
func noEmbed(c *handlerCfg)  { c.hasEmbed = false }

// doReq drives a single handler with the supplied method/url/body/params.
func doReq(t *testing.T, fn gin.HandlerFunc, method, url string, body any, params gin.Params) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	var reader *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		reader = bytes.NewReader(b)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, url, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	c.Request = asOwner(req)
	c.Params = params
	fn(c)
	return w
}

// insertCandidate creates a pending book dedup candidate; returns its id + the
// canonicalised A/B ids (UpsertCandidate swaps so smaller ID is A).
func insertCandidate(t *testing.T, es *database.EmbeddingStore, aID, bID string) (int64, string, string) {
	t.Helper()
	sim := 0.95
	if err := es.UpsertCandidate(database.DedupCandidate{
		EntityType: "book",
		EntityAID:  aID,
		EntityBID:  bID,
		Layer:      "embedding",
		Similarity: &sim,
		Status:     "pending",
	}); err != nil {
		t.Fatalf("UpsertCandidate: %v", err)
	}
	cA, cB := aID, bID
	if cA > cB {
		cA, cB = cB, cA
	}
	cands, _, err := es.ListCandidates(database.CandidateFilter{EntityType: "book", Status: "pending", Limit: 100})
	if err != nil {
		t.Fatalf("ListCandidates: %v", err)
	}
	for _, c := range cands {
		if c.EntityAID == cA && c.EntityBID == cB {
			return c.ID, cA, cB
		}
	}
	t.Fatalf("inserted candidate not found")
	return 0, "", ""
}

// ───────────────────────── listing / stats / export ─────────────────────────

func TestListDedupCandidates(t *testing.T) {
	h, d := newHandler(t)
	insertCandidate(t, d.es, "book-a", "book-b")
	// Both books exist → candidate survives the dead-book filter.
	d.store.EXPECT().GetBookByID(mock.Anything).Return(&database.Book{ID: "x"}, nil).Maybe()

	w := doReq(t, h.ListDedupCandidates, http.MethodGet, "/api/v1/dedup/candidates", nil, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d want 200; body=%s", w.Code, w.Body.String())
	}
}

// allowITunesFlagReads lets a test that lists with include_books=true ignore the
// reads behind each book's is_itunes flag: books with no files and no external
// ids, so every flag is false. TestListDedupCandidates_IncludeBooks_ITunesFlag
// pins the flag itself.
func allowITunesFlagReads(d testDeps) {
	d.store.EXPECT().GetBookFilesForIDsCore(mock.Anything).
		Return(map[string][]database.BookFileCore{}, nil).Maybe()
	d.store.EXPECT().GetExternalIDsForBook(mock.Anything).Return(nil, nil).Maybe()
}

func TestListDedupCandidates_IncludeBooks(t *testing.T) {
	h, d := newHandler(t)
	allowKeepReads(d)
	allowITunesFlagReads(d)
	insertCandidate(t, d.es, "book-a", "book-b")
	d.store.EXPECT().GetBookByID(mock.Anything).
		Return(&database.Book{ID: "x", Title: "Enriched Title"}, nil).Maybe()

	decode := func(w *httptest.ResponseRecorder) []map[string]any {
		t.Helper()
		var resp struct {
			Data struct {
				Candidates []map[string]any `json:"candidates"`
			} `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode body: %v; body=%s", err, w.Body.String())
		}
		return resp.Data.Candidates
	}

	// Without include_books: rows carry no book_a/book_b.
	wOff := doReq(t, h.ListDedupCandidates, http.MethodGet, "/api/v1/dedup/candidates", nil, nil)
	if wOff.Code != http.StatusOK {
		t.Fatalf("status=%d want 200; body=%s", wOff.Code, wOff.Body.String())
	}
	off := decode(wOff)
	if len(off) == 0 {
		t.Fatalf("expected at least one candidate row")
	}
	if _, ok := off[0]["book_a"]; ok {
		t.Fatalf("book_a should be absent without include_books; got %v", off[0])
	}

	// With include_books=true: rows carry enriched book objects.
	wOn := doReq(t, h.ListDedupCandidates, http.MethodGet, "/api/v1/dedup/candidates?include_books=true", nil, nil)
	if wOn.Code != http.StatusOK {
		t.Fatalf("status=%d want 200; body=%s", wOn.Code, wOn.Body.String())
	}
	on := decode(wOn)
	if len(on) == 0 {
		t.Fatalf("expected at least one candidate row")
	}
	bookA, ok := on[0]["book_a"].(map[string]any)
	if !ok {
		t.Fatalf("book_a should be present with include_books; got %v", on[0])
	}
	if bookA["title"] != "Enriched Title" {
		t.Fatalf("book_a.title=%v want %q", bookA["title"], "Enriched Title")
	}
	if _, ok := on[0]["book_b"].(map[string]any); !ok {
		t.Fatalf("book_b should be present with include_books; got %v", on[0])
	}
}

func TestListDedupCandidates_BothUnmatched(t *testing.T) {
	h, d := newHandler(t)
	allowKeepReads(d)
	allowITunesFlagReads(d)
	matched := "matched"
	asin := "B00ABC1234"
	insertCandidate(t, d.es, "u1", "u2")    // both unmatched → should appear
	insertCandidate(t, d.es, "u3", "m1")    // m1 matched (review status) → filtered out
	insertCandidate(t, d.es, "u4", "asin1") // asin1 matched (external ID) → filtered out

	d.store.EXPECT().GetBookByID("u1").Return(&database.Book{ID: "u1"}, nil).Maybe()
	d.store.EXPECT().GetBookByID("u2").Return(&database.Book{ID: "u2"}, nil).Maybe()
	d.store.EXPECT().GetBookByID("u3").Return(&database.Book{ID: "u3"}, nil).Maybe()
	d.store.EXPECT().GetBookByID("u4").Return(&database.Book{ID: "u4"}, nil).Maybe()
	d.store.EXPECT().GetBookByID("m1").
		Return(&database.Book{ID: "m1", MetadataReviewStatus: &matched}, nil).Maybe()
	d.store.EXPECT().GetBookByID("asin1").
		Return(&database.Book{ID: "asin1", ASIN: &asin}, nil).Maybe()

	w := doReq(t, h.ListDedupCandidates, http.MethodGet,
		"/api/v1/dedup/candidates?both_unmatched=true&include_books=true", nil, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d want 200; body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		Data struct {
			Candidates []map[string]any `json:"candidates"`
			Total      int              `json:"total"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v; body=%s", err, w.Body.String())
	}
	if resp.Data.Total != 1 || len(resp.Data.Candidates) != 1 {
		t.Fatalf("want exactly 1 both-unmatched pair; got total=%d len=%d body=%s",
			resp.Data.Total, len(resp.Data.Candidates), w.Body.String())
	}
	row := resp.Data.Candidates[0]
	a, _ := row["entity_a_id"].(string)
	b, _ := row["entity_b_id"].(string)
	if a == "m1" || b == "m1" || a == "asin1" || b == "asin1" {
		t.Fatalf("matched pair leaked through the both_unmatched filter: %v", row)
	}
}

func TestListDedupCandidates_EntityID(t *testing.T) {
	// Backs the ?book= deep link. The behaviour that matters is not "filters by
	// book" but "filters at scan level": the frontend previously narrowed the
	// LOADED PAGE client-side, so arriving for a book whose candidate sorted
	// onto page 2 showed an empty list under a banner naming that book.
	h, d := newHandler(t)
	// Pair ordering normalises (a,b) so that a < b. These two ids straddle
	// "m-target", putting it on side B in one pair and side A in the other --
	// the either-side case the predicate exists for.
	insertCandidate(t, d.es, "a-x", "m-target") // target normalises to B
	insertCandidate(t, d.es, "m-target", "z-y") // target normalises to A
	insertCandidate(t, d.es, "n-1", "n-2")
	insertCandidate(t, d.es, "n-3", "n-4")
	insertCandidate(t, d.es, "n-5", "n-6")
	insertCandidate(t, d.es, "n-7", "n-8")
	d.store.EXPECT().GetBookByID(mock.Anything).
		Return(&database.Book{ID: "x", Title: "T"}, nil).Maybe()

	// limit=2 is deliberate: without a scan-level filter, a client-side narrow
	// of this page could only ever have found candidates that happened to land
	// in the first two rows.
	w := doReq(t, h.ListDedupCandidates, http.MethodGet,
		"/api/v1/dedup/candidates?entity_id=m-target&limit=2", nil, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d want 200; body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		Data struct {
			Candidates []map[string]any `json:"candidates"`
			Total      int              `json:"total"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v; body=%s", err, w.Body.String())
	}
	// total is the whole matching set, not the page -- this is what lets the UI
	// paginate a deep-linked book correctly.
	if resp.Data.Total != 2 {
		t.Fatalf("total=%d want 2 (the matching set, not the unfiltered 6); body=%s",
			resp.Data.Total, w.Body.String())
	}
	if len(resp.Data.Candidates) != 2 {
		t.Fatalf("len=%d want 2", len(resp.Data.Candidates))
	}
	sawA, sawB := false, false
	for _, row := range resp.Data.Candidates {
		a, _ := row["entity_a_id"].(string)
		b, _ := row["entity_b_id"].(string)
		if a != "m-target" && b != "m-target" {
			t.Fatalf("unrelated pair leaked through entity_id: %v", row)
		}
		if a == "m-target" {
			sawA = true
		}
		if b == "m-target" {
			sawB = true
		}
	}
	if !sawA || !sawB {
		t.Fatalf("entity_id must match either side of the pair; sawA=%v sawB=%v", sawA, sawB)
	}
}

func TestListDedupCandidates_NoEmbedStore(t *testing.T) {
	h, _ := newHandler(t, noEmbed)
	w := doReq(t, h.ListDedupCandidates, http.MethodGet, "/api/v1/dedup/candidates", nil, nil)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d want 503; body=%s", w.Code, w.Body.String())
	}
}

func TestExportDedupCandidates_CSV(t *testing.T) {
	h, d := newHandler(t)
	insertCandidate(t, d.es, "book-a", "book-b")
	d.store.EXPECT().GetBookByID(mock.Anything).Return(&database.Book{ID: "x", Title: "T"}, nil).Maybe()
	w := doReq(t, h.ExportDedupCandidates, http.MethodGet, "/api/v1/dedup/candidates/export?format=csv", nil, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d want 200; body=%s", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); ct != "text/csv" {
		t.Fatalf("content-type=%q want text/csv", ct)
	}
}

func TestExportDedupCandidates_BadFormat(t *testing.T) {
	h, _ := newHandler(t)
	w := doReq(t, h.ExportDedupCandidates, http.MethodGet, "/api/v1/dedup/candidates/export?format=xml", nil, nil)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status=%d want 400; body=%s", w.Code, w.Body.String())
	}
}

func TestGetDedupStats(t *testing.T) {
	h, _ := newHandler(t)
	w := doReq(t, h.GetDedupStats, http.MethodGet, "/api/v1/dedup/stats", nil, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d want 200; body=%s", w.Code, w.Body.String())
	}
}

func TestListDedupCandidateSeries(t *testing.T) {
	h, d := newHandler(t)
	insertCandidate(t, d.es, "book-a", "book-b")
	sid := 7
	d.store.EXPECT().GetBookByID(mock.Anything).Return(&database.Book{ID: "x", SeriesID: &sid}, nil).Maybe()
	d.store.EXPECT().GetSeriesByID(mock.Anything).Return(&database.Series{ID: sid, Name: "S"}, nil).Maybe()
	w := doReq(t, h.ListDedupCandidateSeries, http.MethodGet, "/api/v1/dedup/candidates/series-summary", nil, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d want 200; body=%s", w.Code, w.Body.String())
	}
}

func TestLinkDedupCandidateSeries(t *testing.T) {
	h, d := newHandler(t)
	insertCandidate(t, d.es, "book-a", "book-b")
	sid := 7
	d.store.EXPECT().GetBookByID(mock.Anything).Return(&database.Book{ID: "x", SeriesID: &sid}, nil).Maybe()
	d.engine.EXPECT().MergeBooksJournaled(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(&merge.Result{PrimaryID: "book-a"}, []string{"dedup:automerge:k"}, nil).Maybe()
	w := doReq(t, h.LinkDedupCandidateSeries, http.MethodPost, "/api/v1/dedup/candidates/link-series", map[string]int{"series_id": sid}, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d want 200; body=%s", w.Code, w.Body.String())
	}
}

func TestMergeDedupCandidateSeries_BadSeriesID(t *testing.T) {
	h, _ := newHandler(t)
	w := doReq(t, h.LinkDedupCandidateSeries, http.MethodPost, "/api/v1/dedup/candidates/link-series", map[string]int{"series_id": 0}, nil)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status=%d want 400; body=%s", w.Code, w.Body.String())
	}
}

func TestMergeDedupCandidateSeries_NoMergeSvc(t *testing.T) {
	h, _ := newHandler(t, noMerge)
	w := doReq(t, h.LinkDedupCandidateSeries, http.MethodPost, "/api/v1/dedup/candidates/link-series", map[string]int{"series_id": 1}, nil)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d want 503; body=%s", w.Code, w.Body.String())
	}
}

// ───────────────────────── bulk / cluster merges ─────────────────────────

func TestBulkLinkDedupCandidates(t *testing.T) {
	h, d := newHandler(t)
	allowLabelCaptureReads(d)
	insertCandidate(t, d.es, "book-a", "book-b")
	d.engine.EXPECT().MergeJournaled(mock.Anything, mock.Anything, mock.Anything, "", mock.Anything).
		Return(&merge.Result{PrimaryID: "book-a", GroupPrimaryID: "book-c", StateHolderID: "book-c",
			HiddenFromABS: merge.HiddenFromABSNoOrganizedCandidate}, "dedup:automerge:k", nil).Once()
	w := doReq(t, h.BulkLinkDedupCandidates, http.MethodPost, "/api/v1/dedup/candidates/bulk-link", map[string]any{}, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d want 200; body=%s", w.Code, w.Body.String())
	}
	// Each merge reports its survivor, flag/state holder and ABS listing, as
	// the single link endpoint does.
	var env struct {
		Data struct {
			Merges []struct {
				CandidateID    int64  `json:"candidate_id"`
				PrimaryID      string `json:"primary_id"`
				GroupPrimaryID string `json:"group_primary_id"`
				HiddenFromABS  string `json:"hidden_from_abs"`
				StateHolderID  string `json:"state_holder_id"`
			} `json:"merges"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode: %v; body=%s", err, w.Body.String())
	}
	if len(env.Data.Merges) != 1 {
		t.Fatalf("merges=%d want 1; body=%s", len(env.Data.Merges), w.Body.String())
	}
	m := env.Data.Merges[0]
	if m.PrimaryID != "book-a" || m.GroupPrimaryID != "book-c" || m.StateHolderID != "book-c" ||
		m.HiddenFromABS != merge.HiddenFromABSNoOrganizedCandidate || m.CandidateID == 0 {
		t.Fatalf("merge outcome not reported: %+v; body=%s", m, w.Body.String())
	}
}

func TestBulkMergeDedupCandidates_ScopedByBand(t *testing.T) {
	// The UI control is labelled "merge everything matching this filter" and the
	// band bar is the dedup screen's primary filter. Before band was bindable
	// here, narrowing to REVIEW and pressing that button merged every pending
	// book candidate in the library -- and merges are the hardest operation in
	// this system to undo.
	h, d := newHandler(t)
	allowLabelCaptureReads(d)
	revID, _, _ := insertCandidateWithBand(t, d.es, "rev-a", "rev-b", "REVIEW")
	insertCandidateWithBand(t, d.es, "cert-a", "cert-b", "CERTAIN")
	insertCandidateWithBand(t, d.es, "high-a", "high-b", "HIGH")

	// .Once() is the assertion that matters: if band were dropped, the handler
	// would dispatch three merges and the mock would fail on the unexpected
	// second call.
	d.engine.EXPECT().
		MergeJournaled(revID, "rev-a", "rev-b", "", mock.Anything).
		Return(&merge.Result{PrimaryID: "rev-a"}, "dedup:automerge:k", nil).
		Once()

	w := doReq(t, h.BulkLinkDedupCandidates, http.MethodPost,
		"/api/v1/dedup/candidates/bulk-link", map[string]any{"band": "REVIEW"}, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d want 200; body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		Data struct {
			Attempted int `json:"attempted"`
			Merged    int `json:"merged"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v; body=%s", err, w.Body.String())
	}
	if resp.Data.Attempted != 1 {
		t.Fatalf("attempted=%d want 1 -- the band filter must narrow the merge set, not just the list; body=%s",
			resp.Data.Attempted, w.Body.String())
	}
	if resp.Data.Merged != 1 {
		t.Fatalf("merged=%d want 1; body=%s", resp.Data.Merged, w.Body.String())
	}
}

// Two book rows at the same cleaned path (CHAPTER-SUBFOLDER-NN-ROWS,
// 2026-09-25) are review-queue-only by owner decision. BulkLinkDedupCandidates
// is exactly the "bulk-merge without a human-selected band" shape the owner
// worried about (an empty body merges every pending book candidate), so it
// must refuse this pair — not merge it, not silently drop it, report it as a
// failure — while a normal, distinct-path pair in the same batch still merges.
func TestBulkLinkDedupCandidates_SamePathPairRefused(t *testing.T) {
	h, d := newHandler(t)
	path := "/lib/Author/Book/Book - NN/32.m4b"
	samePathID, spA, spB := insertCandidate(t, d.es, "samepath-a", "samepath-b")
	normalID, nA, nB := insertCandidate(t, d.es, "normal-a", "normal-b")

	d.store.EXPECT().GetBookByID(spA).Return(&database.Book{ID: spA, FilePath: path}, nil).Maybe()
	d.store.EXPECT().GetBookByID(spB).Return(&database.Book{ID: spB, FilePath: path}, nil).Maybe()
	d.store.EXPECT().GetBookByID(nA).Return(&database.Book{ID: nA, FilePath: "/lib/A/book.m4b"}, nil).Maybe()
	d.store.EXPECT().GetBookByID(nB).Return(&database.Book{ID: nB, FilePath: "/lib/B/book.m4b"}, nil).Maybe()
	d.store.EXPECT().GetBookFiles(mock.Anything).
		Return([]database.BookFile{{FilePath: "/lib/a.m4b", FileSize: 5 << 20, Duration: database.Secs(3600)}}, nil).Maybe()
	d.engine.EXPECT().ScorePairsForBook(mock.Anything, mock.Anything, mock.Anything).
		Return(nil, nil).Maybe()

	d.engine.EXPECT().MergeJournaled(normalID, nA, nB, mock.Anything, mock.Anything).
		Return(&merge.Result{PrimaryID: nA}, "dedup:automerge:k", nil).Once()

	w := doReq(t, h.BulkLinkDedupCandidates, http.MethodPost, "/api/v1/dedup/candidates/bulk-link", map[string]any{}, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d want 200; body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		Data struct {
			Attempted int `json:"attempted"`
			Merged    int `json:"merged"`
			Failed    int `json:"failed"`
			Failures  []struct {
				CandidateID int64  `json:"candidate_id"`
				Reason      string `json:"reason"`
			} `json:"failures"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v; body=%s", err, w.Body.String())
	}
	if resp.Data.Merged != 1 {
		t.Fatalf("merged=%d want 1 (the normal pair only); body=%s", resp.Data.Merged, w.Body.String())
	}
	if resp.Data.Failed != 1 {
		t.Fatalf("failed=%d want 1 (the same-path pair refused); body=%s", resp.Data.Failed, w.Body.String())
	}
	if len(resp.Data.Failures) != 1 || resp.Data.Failures[0].CandidateID != samePathID ||
		!strings.Contains(resp.Data.Failures[0].Reason, "same_path") {
		t.Fatalf("expected the same-path candidate %d refused with a same_path reason, got %+v", samePathID, resp.Data.Failures)
	}
}

func TestBulkMergeDedupCandidates_NonBookRejected(t *testing.T) {
	h, _ := newHandler(t)
	w := doReq(t, h.BulkLinkDedupCandidates, http.MethodPost, "/api/v1/dedup/candidates/bulk-link", map[string]string{"entity_type": "author"}, nil)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status=%d want 400; body=%s", w.Code, w.Body.String())
	}
}

func TestBulkMergeDedupCandidates_NoMergeSvc(t *testing.T) {
	h, _ := newHandler(t, noMerge)
	w := doReq(t, h.BulkLinkDedupCandidates, http.MethodPost, "/api/v1/dedup/candidates/bulk-link", map[string]any{}, nil)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d want 503; body=%s", w.Code, w.Body.String())
	}
}

func TestLinkDedupCluster(t *testing.T) {
	h, d := newHandler(t)
	d.engine.EXPECT().MergeBooksJournaled(int64(0), []string{"id1", "id2"}, "", mock.Anything).
		Return(&merge.Result{PrimaryID: "id1"}, []string{"dedup:automerge:k"}, nil).Once()
	w := doReq(t, h.LinkDedupCluster, http.MethodPost, "/api/v1/dedup/candidates/link-cluster",
		map[string][]string{"book_ids": {"id1", "id2"}}, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d want 200; body=%s", w.Code, w.Body.String())
	}
}

func TestMergeDedupCluster_TooFew(t *testing.T) {
	h, _ := newHandler(t)
	w := doReq(t, h.LinkDedupCluster, http.MethodPost, "/api/v1/dedup/candidates/link-cluster",
		map[string][]string{"book_ids": {"id1"}}, nil)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status=%d want 400; body=%s", w.Code, w.Body.String())
	}
}

func TestRejectDedupCluster(t *testing.T) {
	h, d := newHandler(t)
	allowLabelCaptureReads(d)
	insertCandidate(t, d.es, "id1", "id2")
	w := doReq(t, h.RejectDedupCluster, http.MethodPost, "/api/v1/dedup/candidates/reject-cluster",
		map[string][]string{"book_ids": {"id1", "id2"}}, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d want 200; body=%s", w.Code, w.Body.String())
	}
	if len(*d.dirtyReasons) != 1 || (*d.dirtyReasons)[0] != "dismiss_cluster" {
		t.Fatalf("markDuplicatesFlaggedDirty not called with dismiss_cluster: %v", *d.dirtyReasons)
	}
}

func TestRemoveFromDedupCluster(t *testing.T) {
	h, d := newHandler(t)
	insertCandidate(t, d.es, "id1", "id2")
	w := doReq(t, h.RemoveFromDedupCluster, http.MethodPost, "/api/v1/dedup/candidates/remove-from-cluster",
		map[string]any{"cluster_book_ids": []string{"id1", "id2"}, "remove_book_id": "id1"}, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d want 200; body=%s", w.Code, w.Body.String())
	}
}

func TestRemoveFromDedupCluster_NoRemoveSet(t *testing.T) {
	h, _ := newHandler(t)
	w := doReq(t, h.RemoveFromDedupCluster, http.MethodPost, "/api/v1/dedup/candidates/remove-from-cluster",
		map[string]any{"cluster_book_ids": []string{"id1", "id2"}}, nil)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status=%d want 400; body=%s", w.Code, w.Body.String())
	}
}

// ───────────────────────── single candidate merge / dismiss ──────────────────

func TestMergeDedupCandidate_NotFound(t *testing.T) {
	h, _ := newHandler(t)
	w := doReq(t, h.LinkDedupCandidate, http.MethodPost, "/api/v1/dedup/candidates/999/link", nil,
		gin.Params{{Key: "id", Value: "999"}})
	if w.Code != http.StatusNotFound {
		t.Fatalf("status=%d want 404; body=%s", w.Code, w.Body.String())
	}
}

func TestMergeDedupCandidate_KeepIDInvalid(t *testing.T) {
	h, d := newHandler(t)
	id, _, _ := insertCandidate(t, d.es, "book-aaa", "book-bbb")
	w := doReq(t, h.LinkDedupCandidate, http.MethodPost,
		"/api/v1/dedup/candidates/"+strconv.FormatInt(id, 10)+"/link",
		map[string]string{"keep_id": "not-in-pair"},
		gin.Params{{Key: "id", Value: strconv.FormatInt(id, 10)}})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status=%d want 400; body=%s", w.Code, w.Body.String())
	}
}

func TestMergeDedupCandidate_MergeSuccess(t *testing.T) {
	h, d := newHandler(t)
	allowLabelCaptureReads(d)
	id, aID, bID := insertCandidate(t, d.es, "book-aaa", "book-bbb")
	d.engine.EXPECT().MergeJournaled(id, aID, bID, "", mock.Anything).
		Return(&merge.Result{PrimaryID: aID}, "dedup:automerge:key", nil).Once()
	d.engine.EXPECT().CleanupCandidatesAfterMerge(mock.Anything).Return(0).Once()
	w := doReq(t, h.LinkDedupCandidate, http.MethodPost,
		"/api/v1/dedup/candidates/"+strconv.FormatInt(id, 10)+"/link", nil,
		gin.Params{{Key: "id", Value: strconv.FormatInt(id, 10)}})
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d want 200; body=%s", w.Code, w.Body.String())
	}
	if *d.publishedN == 0 {
		t.Fatalf("expected publishEvent to be called on merge")
	}
}

// TestMergeDedupCandidate_KeepIDEcho asserts keep_id=A and keep_id=B are each
// accepted and echoed back in the response (parity with the old server-package
// keep_id test). mergeService is wired so the book path runs through MergeBooks.
func TestMergeDedupCandidate_KeepIDEcho(t *testing.T) {
	for _, side := range []string{"A", "B"} {
		t.Run(side, func(t *testing.T) {
			h, d := newHandler(t)
			allowLabelCaptureReads(d)
			id, aID, bID := insertCandidate(t, d.es, "book-aaa", "book-bbb")
			keep := aID
			if side == "B" {
				keep = bID
			}
			d.engine.EXPECT().MergeJournaled(id, aID, bID, keep, mock.Anything).
				Return(&merge.Result{PrimaryID: keep}, "dedup:automerge:key", nil).Once()
			d.engine.EXPECT().CleanupCandidatesAfterMerge(mock.Anything).Return(0).Once()
			w := doReq(t, h.LinkDedupCandidate, http.MethodPost,
				"/api/v1/dedup/candidates/"+strconv.FormatInt(id, 10)+"/link",
				map[string]string{"keep_id": keep},
				gin.Params{{Key: "id", Value: strconv.FormatInt(id, 10)}})
			if w.Code != http.StatusOK {
				t.Fatalf("status=%d want 200; body=%s", w.Code, w.Body.String())
			}
			var resp struct {
				Data struct {
					KeepID string `json:"keep_id"`
				} `json:"data"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode: %v; body=%s", err, w.Body.String())
			}
			if resp.Data.KeepID != keep {
				t.Errorf("keep_id echoed=%q want %q", resp.Data.KeepID, keep)
			}
		})
	}
}

// A stale candidate — one of its books is gone because an earlier merge
// absorbed it — is a 409 already_merged and the candidate is marked merged.
// The engine wraps the merge service's typed error; errors.As must see through
// the wrap.
func TestMergeDedupCandidate_AlreadyMergedConflict(t *testing.T) {
	h, d := newHandler(t)
	allowLabelCaptureReads(d)
	id, aID, bID := insertCandidate(t, d.es, "book-aaa", "book-bbb")
	d.engine.EXPECT().MergeJournaled(id, aID, bID, "", mock.Anything).
		Return(nil, "", fmt.Errorf("merge-journaled: merge books: %w", &merge.BookNotFoundError{BookID: aID})).Once()
	w := doReq(t, h.LinkDedupCandidate, http.MethodPost,
		"/api/v1/dedup/candidates/"+strconv.FormatInt(id, 10)+"/link", nil,
		gin.Params{{Key: "id", Value: strconv.FormatInt(id, 10)}})
	if w.Code != http.StatusConflict {
		t.Fatalf("status=%d want 409; body=%s", w.Code, w.Body.String())
	}
	cand, err := d.es.GetCandidateByID(id)
	if err != nil || cand == nil {
		t.Fatalf("GetCandidateByID: %v %v", cand, err)
	}
	if cand.Status != "merged" {
		t.Fatalf("stale candidate status=%q want merged", cand.Status)
	}
}

// A store failure whose text happens to contain "not found" is NOT a stale
// candidate. Before 2026-09-02 the handler substring-matched the message and
// marked the candidate merged for a pair that was never merged.
func TestMergeDedupCandidate_UntypedNotFoundTextIs500_CandidateUntouched(t *testing.T) {
	h, d := newHandler(t)
	allowLabelCaptureReads(d)
	id, aID, bID := insertCandidate(t, d.es, "book-aaa", "book-bbb")
	d.engine.EXPECT().MergeJournaled(id, aID, bID, "", mock.Anything).
		Return(nil, "", errNotFoundText{}).Once()
	w := doReq(t, h.LinkDedupCandidate, http.MethodPost,
		"/api/v1/dedup/candidates/"+strconv.FormatInt(id, 10)+"/link", nil,
		gin.Params{{Key: "id", Value: strconv.FormatInt(id, 10)}})
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status=%d want 500; body=%s", w.Code, w.Body.String())
	}
	cand, err := d.es.GetCandidateByID(id)
	if err != nil || cand == nil {
		t.Fatalf("GetCandidateByID: %v %v", cand, err)
	}
	if cand.Status != "pending" {
		t.Fatalf("candidate status=%q want pending (a store failure must not mark it merged)", cand.Status)
	}
}

// A typed refusal (file-less keep_id, soft-deleted or unscanned participant)
// is a 409 carrying the reason, and the candidate stays pending so the user
// can pick again.
func TestMergeDedupCandidate_RefusalIs409_CandidateUntouched(t *testing.T) {
	h, d := newHandler(t)
	allowLabelCaptureReads(d)
	id, aID, bID := insertCandidate(t, d.es, "book-aaa", "book-bbb")
	d.engine.EXPECT().MergeJournaled(id, aID, bID, "", mock.Anything).
		Return(nil, "", fmt.Errorf("merge-journaled: merge books: %w",
			&merge.FilelessPrimaryError{PrimaryID: aID, FileBearing: []string{bID}})).Once()
	w := doReq(t, h.LinkDedupCandidate, http.MethodPost,
		"/api/v1/dedup/candidates/"+strconv.FormatInt(id, 10)+"/link", nil,
		gin.Params{{Key: "id", Value: strconv.FormatInt(id, 10)}})
	if w.Code != http.StatusConflict {
		t.Fatalf("status=%d want 409; body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "refusing to keep the file-less book") {
		t.Fatalf("409 must carry the service's reason; body=%s", w.Body.String())
	}
	cand, err := d.es.GetCandidateByID(id)
	if err != nil || cand == nil {
		t.Fatalf("GetCandidateByID: %v %v", cand, err)
	}
	if cand.Status != "pending" {
		t.Fatalf("candidate status=%q want pending (a refusal is not a merge)", cand.Status)
	}
}

// errNotFoundText is an untyped error whose wording mimics the old merge
// service message — the exact shape a pebble "index shard not found" I/O
// failure could also take.
type errNotFoundText struct{}

func (errNotFoundText) Error() string { return "load book book-aaa: sstable block not found" }

func TestRejectDedupCandidate(t *testing.T) {
	h, d := newHandler(t)
	allowLabelCaptureReads(d)
	id, _, _ := insertCandidate(t, d.es, "book-aaa", "book-bbb")
	w := doReq(t, h.RejectDedupCandidate, http.MethodPost,
		"/api/v1/dedup/candidates/"+strconv.FormatInt(id, 10)+"/reject", nil,
		gin.Params{{Key: "id", Value: strconv.FormatInt(id, 10)}})
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d want 200; body=%s", w.Code, w.Body.String())
	}
	if len(*d.dirtyReasons) != 1 || (*d.dirtyReasons)[0] != "dismiss_candidate" {
		t.Fatalf("dirty reasons=%v want [dismiss_candidate]", *d.dirtyReasons)
	}
}

func TestDismissDedupCandidate_BadID(t *testing.T) {
	h, _ := newHandler(t)
	w := doReq(t, h.RejectDedupCandidate, http.MethodPost, "/api/v1/dedup/candidates/abc/reject", nil,
		gin.Params{{Key: "id", Value: "abc"}})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status=%d want 400; body=%s", w.Code, w.Body.String())
	}
}

// ───────────────────────── scan triggers (enqueue 202) ──────────────────────

// A reset without its rescan would leave the library with no fingerprints.
func TestResetAcoustIDFingerprints_RefusedWhereDecodingIsOff(t *testing.T) {
	t.Setenv(serverdecode.EnvVar, "")
	h, d := newHandler(t)
	w := doReq(t, h.ResetAcoustIDFingerprints, http.MethodPost, "/", nil, nil)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d want 503; body=%s", w.Code, w.Body.String())
	}
	if got := d.reg.Lines(); len(got) != 0 {
		t.Fatalf("starts = %q, want none", got)
	}
}

func TestScanTriggers_StartTheirKinds(t *testing.T) {
	t.Setenv(serverdecode.EnvVar, "1")
	for _, tc := range []struct {
		name  string
		fn    func(*deduphandler.Handler) gin.HandlerFunc
		want  []string
		reply string
	}{
		{"scan", func(h *deduphandler.Handler) gin.HandlerFunc { return h.TriggerDedupScan }, []string{"books.dedup.full-scan live"}, `"op_id":"op-123"`},
		{"llm", func(h *deduphandler.Handler) gin.HandlerFunc { return h.TriggerDedupLLM }, []string{"books.dedup.llm-review live"}, `"op_id":"op-123"`},
		{"acoustid", func(h *deduphandler.Handler) gin.HandlerFunc { return h.TriggerDedupAcoustID }, []string{"books.acoustid.scan live"}, `"op_id":"op-123"`},
		{"reset acoustid", func(h *deduphandler.Handler) gin.HandlerFunc { return h.ResetAcoustIDFingerprints },
			[]string{"books.acoustid.reset-all live", `books.acoustid.fingerprint-rescan live {"force":true,"scope":"all"}`}, `"rescan_op_id":"op-123"`},
		{"purge stale", func(h *deduphandler.Handler) gin.HandlerFunc { return h.PurgeStaleCandidates }, []string{"books.dedup.purge-stale live"}, `"op_id":"op-123"`},
		{"embed", func(h *deduphandler.Handler) gin.HandlerFunc { return h.TriggerEmbedScan }, []string{"books.dedup.embed-scan live"}, `"op_id":"op-123"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, d := newHandler(t)
			w := doReq(t, tc.fn(h), http.MethodPost, "/", nil, nil)
			if w.Code != http.StatusAccepted || !strings.Contains(w.Body.String(), tc.reply) {
				t.Fatalf("status=%d want 202 with %s; body=%s", w.Code, tc.reply, w.Body.String())
			}
			if got := d.reg.Lines(); !slices.Equal(got, tc.want) {
				t.Fatalf("starts = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestTriggerDedupScan_NoTaskClient(t *testing.T) {
	h, _ := newHandler(t, noReg)
	w := doReq(t, h.TriggerDedupScan, http.MethodPost, "/api/v1/dedup/scan", nil, nil)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status=%d want 500; body=%s", w.Code, w.Body.String())
	}
}

// ───────────────────────── compare-acoustid ─────────────────────────

func TestHandleCompareAcoustID(t *testing.T) {
	h, d := newHandler(t)
	d.store.EXPECT().GetBookByID("a").Return(&database.Book{ID: "a"}, nil).Once()
	d.store.EXPECT().GetBookByID("b").Return(&database.Book{ID: "b"}, nil).Once()
	d.store.EXPECT().GetBookFiles("a").Return([]database.BookFile{{AcoustIDSeg0: "h"}}, nil).Once()
	d.store.EXPECT().GetBookFiles("b").Return([]database.BookFile{{AcoustIDSeg0: "h"}}, nil).Once()
	w := doReq(t, h.HandleCompareAcoustID, http.MethodPost, "/api/v1/audiobooks/a/compare-acoustid?other=b", nil,
		gin.Params{{Key: "id", Value: "a"}})
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d want 200; body=%s", w.Code, w.Body.String())
	}
}

func TestHandleCompareAcoustID_MissingOther(t *testing.T) {
	h, _ := newHandler(t)
	w := doReq(t, h.HandleCompareAcoustID, http.MethodPost, "/api/v1/audiobooks/a/compare-acoustid", nil,
		gin.Params{{Key: "id", Value: "a"}})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status=%d want 400; body=%s", w.Code, w.Body.String())
	}
}

// ──────────────── T016: band filter, breakdown, rescore ─────────────────────

// insertCandidateWithBand creates a pending book candidate with the given band
// set directly in the store via UpsertCandidate. Uses the same canonicalisation
// logic as insertCandidate.
func insertCandidateWithBand(t *testing.T, es *database.EmbeddingStore, aID, bID, band string) (int64, string, string) {
	t.Helper()
	sim := 0.95
	score := 95.0
	if err := es.UpsertCandidate(database.DedupCandidate{
		EntityType: "book",
		EntityAID:  aID,
		EntityBID:  bID,
		Layer:      "embedding",
		Similarity: &sim,
		Status:     "pending",
		Band:       band,
		ScoreBreakdown: &unifiedpkg.UnifiedDedupScore{
			Score:   score,
			Band:    band,
			Pair:    [2]string{aID, bID},
			Formula: unifiedpkg.FormulaVersion,
			Signals: []unifiedpkg.Signal{
				{Kind: unifiedpkg.SigEmbedHigh, Raw: 0.95, Confidence: 0.90, Evidence: "test"},
			},
		},
		FormulaVersion: unifiedpkg.FormulaVersion,
	}); err != nil {
		t.Fatalf("UpsertCandidate: %v", err)
	}
	cA, cB := aID, bID
	if cA > cB {
		cA, cB = cB, cA
	}
	cands, _, err := es.ListCandidates(database.CandidateFilter{EntityType: "book", Status: "pending", Limit: 100})
	if err != nil {
		t.Fatalf("ListCandidates: %v", err)
	}
	for _, c := range cands {
		if c.EntityAID == cA && c.EntityBID == cB {
			return c.ID, cA, cB
		}
	}
	t.Fatalf("inserted candidate not found")
	return 0, "", ""
}

// TestListDedupCandidates_BandFilter verifies that band=CERTAIN filters correctly:
// a CERTAIN and a HIGH candidate are inserted; only the CERTAIN one is returned.
func TestListDedupCandidates_BandFilter(t *testing.T) {
	h, d := newHandler(t)
	insertCandidateWithBand(t, d.es, "book-c1", "book-c2", "CERTAIN")
	insertCandidateWithBand(t, d.es, "book-h1", "book-h2", "HIGH")

	// Both books must "exist" to pass the dead-book filter.
	d.store.EXPECT().GetBookByID(mock.Anything).Return(&database.Book{ID: "x"}, nil).Maybe()

	w := doReq(t, h.ListDedupCandidates, http.MethodGet, "/api/v1/dedup/candidates?band=CERTAIN", nil, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d want 200; body=%s", w.Code, w.Body.String())
	}

	var resp struct {
		Data struct {
			Total      int              `json:"total"`
			Candidates []map[string]any `json:"candidates"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v; body=%s", err, w.Body.String())
	}
	if resp.Data.Total != 1 {
		t.Errorf("total=%d want 1 (only CERTAIN band)", resp.Data.Total)
	}
	if len(resp.Data.Candidates) != 1 {
		t.Errorf("candidates len=%d want 1", len(resp.Data.Candidates))
		return
	}
	if band, _ := resp.Data.Candidates[0]["band"].(string); band != "CERTAIN" {
		t.Errorf("returned candidate band=%q want CERTAIN", band)
	}
}

// TestListDedupCandidates_BreakdownOmitted verifies that score_breakdown is NOT
// included by default (include_breakdown not set).
func TestListDedupCandidates_BreakdownOmitted(t *testing.T) {
	h, d := newHandler(t)
	insertCandidateWithBand(t, d.es, "book-x1", "book-x2", "HIGH")
	d.store.EXPECT().GetBookByID(mock.Anything).Return(&database.Book{ID: "x"}, nil).Maybe()

	w := doReq(t, h.ListDedupCandidates, http.MethodGet, "/api/v1/dedup/candidates", nil, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d want 200; body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		Data struct {
			Candidates []map[string]any `json:"candidates"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v; body=%s", err, w.Body.String())
	}
	if len(resp.Data.Candidates) == 0 {
		t.Fatal("want at least one candidate")
	}
	if _, hasBreakdown := resp.Data.Candidates[0]["score_breakdown"]; hasBreakdown {
		t.Error("score_breakdown should be omitted without include_breakdown=true")
	}
}

// TestListDedupCandidates_BreakdownIncluded verifies that score_breakdown is
// present when include_breakdown=true.
func TestListDedupCandidates_BreakdownIncluded(t *testing.T) {
	h, d := newHandler(t)
	insertCandidateWithBand(t, d.es, "book-y1", "book-y2", "HIGH")
	d.store.EXPECT().GetBookByID(mock.Anything).Return(&database.Book{ID: "x"}, nil).Maybe()

	w := doReq(t, h.ListDedupCandidates, http.MethodGet, "/api/v1/dedup/candidates?include_breakdown=true", nil, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d want 200; body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		Data struct {
			Candidates []map[string]any `json:"candidates"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v; body=%s", err, w.Body.String())
	}
	if len(resp.Data.Candidates) == 0 {
		t.Fatal("want at least one candidate")
	}
	if _, hasBreakdown := resp.Data.Candidates[0]["score_breakdown"]; !hasBreakdown {
		t.Error("score_breakdown should be present with include_breakdown=true")
	}
}

// TestGetDedupCandidateBreakdown_OK verifies the breakdown endpoint returns
// candidate + both books.
func TestGetDedupCandidateBreakdown_OK(t *testing.T) {
	h, d := newHandler(t)
	id, aID, bID := insertCandidateWithBand(t, d.es, "book-ba", "book-bb", "HIGH")
	d.store.EXPECT().GetBookByID(aID).Return(&database.Book{ID: aID, Title: "Book A"}, nil).Once()
	d.store.EXPECT().GetBookByID(bID).Return(&database.Book{ID: bID, Title: "Book B"}, nil).Once()
	d.store.EXPECT().GetBookFiles(aID).Return([]database.BookFile{}, nil).Once()
	d.store.EXPECT().GetBookFiles(bID).Return([]database.BookFile{}, nil).Once()

	w := doReq(t, h.GetDedupCandidateBreakdown, http.MethodGet,
		"/api/v1/dedup/candidates/"+strconv.FormatInt(id, 10)+"/breakdown",
		nil, gin.Params{{Key: "id", Value: strconv.FormatInt(id, 10)}})
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d want 200; body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		Data struct {
			Candidate map[string]any `json:"candidate"`
			BookA     map[string]any `json:"book_a"`
			BookB     map[string]any `json:"book_b"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v; body=%s", err, w.Body.String())
	}
	if resp.Data.Candidate == nil {
		t.Error("candidate should be present in breakdown response")
	}
	if resp.Data.BookA == nil || resp.Data.BookB == nil {
		t.Error("book_a and book_b should be present in breakdown response")
	}
}

// TestGetDedupCandidateBreakdown_NotFound verifies 404 for unknown candidate IDs.
func TestGetDedupCandidateBreakdown_NotFound(t *testing.T) {
	h, _ := newHandler(t)
	w := doReq(t, h.GetDedupCandidateBreakdown, http.MethodGet, "/api/v1/dedup/candidates/99999/breakdown",
		nil, gin.Params{{Key: "id", Value: "99999"}})
	if w.Code != http.StatusNotFound {
		t.Fatalf("status=%d want 404; body=%s", w.Code, w.Body.String())
	}
}

// TestGetDedupCandidateBreakdown_NoEmbedStore verifies 503 when the embedding
// store is unavailable.
func TestGetDedupCandidateBreakdown_NoEmbedStore(t *testing.T) {
	h, _ := newHandler(t, noEmbed)
	w := doReq(t, h.GetDedupCandidateBreakdown, http.MethodGet, "/api/v1/dedup/candidates/1/breakdown",
		nil, gin.Params{{Key: "id", Value: "1"}})
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d want 503; body=%s", w.Code, w.Body.String())
	}
}

// TestRescoreDedupCandidates_DryRun verifies that a dry-run rescore returns 200
// with the result summary and does not persist any changes.
func TestRescoreDedupCandidates_DryRun(t *testing.T) {
	h, d := newHandler(t)
	expected := dedupengine.RescoreResult{Inspected: 5, Skipped: 1, Changed: 2, Applied: false,
		BandDeltas: map[string]int{"HIGH→CERTAIN": 2}}
	d.engine.EXPECT().Rescore(mock.Anything, false).Return(expected, nil).Once()

	w := doReq(t, h.RescoreDedupCandidates, http.MethodPost, "/api/v1/dedup/rescore", nil, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d want 200; body=%s", w.Code, w.Body.String())
	}
}

// TestRescoreDedupCandidates_Apply verifies that apply=true is forwarded to
// the engine.
func TestRescoreDedupCandidates_Apply(t *testing.T) {
	h, d := newHandler(t)
	expected := dedupengine.RescoreResult{Inspected: 10, Changed: 3, Applied: true,
		BandDeltas: map[string]int{"MEDIUM→HIGH": 3}}
	d.engine.EXPECT().Rescore(mock.Anything, true).Return(expected, nil).Once()

	w := doReq(t, h.RescoreDedupCandidates, http.MethodPost, "/api/v1/dedup/rescore",
		map[string]bool{"apply": true}, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d want 200; body=%s", w.Code, w.Body.String())
	}
}

// TestRescoreDedupCandidates_NoEngine verifies 503 when the dedup engine is
// unavailable.
func TestRescoreDedupCandidates_NoEngine(t *testing.T) {
	h, _ := newHandler(t, noEngine)
	w := doReq(t, h.RescoreDedupCandidates, http.MethodPost, "/api/v1/dedup/rescore", nil, nil)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d want 503; body=%s", w.Code, w.Body.String())
	}
}

// A merge that cannot be journalled must not happen.
//
// Merging through MergeService.MergeBooks writes no journal entry, so
// Engine.UnmergeAuto would have nothing to revert to. Merges dispatched by
// keystroke from the review lane are the fastest and least deliberated in the
// system, which makes silently making them irreversible the worst option
// available. Refusing is the deliberate choice, and 503 matches how every other
// engine-dependent endpoint on this handler behaves.
func TestMergeDedupCandidateRefusesWhenTheUndoJournalCannotBeWritten(t *testing.T) {
	h, d := newHandler(t, noEngine)
	allowLabelCaptureReads(d)
	id, _, _ := insertCandidate(t, d.es, "book-aaa", "book-bbb")

	w := doReq(t, h.LinkDedupCandidate, http.MethodPost,
		"/api/v1/dedup/candidates/"+strconv.FormatInt(id, 10)+"/link", nil,
		gin.Params{{Key: "id", Value: strconv.FormatInt(id, 10)}})

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d want 503; body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "undo journal") {
		t.Fatalf("the refusal must say why it refused; body=%s", w.Body.String())
	}
}

// The merge must go through the journaled path, not the raw merge service.
// Asserting no MergeBooks expectation is set on d.merge is what makes this a
// real guard: mockery fails the test if an unexpected call is made.
func TestMergeDedupCandidateUsesTheJournaledMergePath(t *testing.T) {
	h, d := newHandler(t)
	allowLabelCaptureReads(d)
	id, aID, bID := insertCandidate(t, d.es, "book-aaa", "book-bbb")

	d.engine.EXPECT().MergeJournaled(id, aID, bID, "", mock.Anything).
		Return(&merge.Result{PrimaryID: aID}, "dedup:automerge:0000", nil).Once()
	d.engine.EXPECT().CleanupCandidatesAfterMerge(mock.Anything).Return(0).Once()

	w := doReq(t, h.LinkDedupCandidate, http.MethodPost,
		"/api/v1/dedup/candidates/"+strconv.FormatInt(id, 10)+"/link", nil,
		gin.Params{{Key: "id", Value: strconv.FormatInt(id, 10)}})
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d want 200; body=%s", w.Code, w.Body.String())
	}
}

// TestExportDedupCandidates_MatchesListFilters pins that the export applies
// every filter the lane sends, by comparing it with the list endpoint for the
// same query. The export once parsed only status, layer and min_similarity, so
// band, q and entity_id were silently dropped and the file held more rows than
// the lane showed.
func TestExportDedupCandidates_MatchesListFilters(t *testing.T) {
	h, d := newHandler(t)
	insertCandidateWithBand(t, d.es, "e-1", "e-2", "HIGH")
	insertCandidateWithBand(t, d.es, "e-3", "e-4", "LOW") // e-3 carries an ASIN: matched
	insertCandidateWithBand(t, d.es, "e-5", "e-6", "HIGH")
	insertCandidateWithBand(t, d.es, "e-2", "e-7", "LOW")
	// A pair whose second book no longer exists: neither endpoint may show it.
	deadID, _, _ := insertCandidateWithBand(t, d.es, "e-8", "e-gone", "HIGH")
	// A hand-enqueued pair, for the source case.
	if _, err := d.es.EnqueueManualCandidate("book", "e-9", "e-10", "note"); err != nil {
		t.Fatalf("EnqueueManualCandidate: %v", err)
	}
	// An author pair that the book-only lane must be able to exclude.
	sim := 0.9
	if err := d.es.UpsertCandidate(database.DedupCandidate{
		EntityType: "author", EntityAID: "au-1", EntityBID: "au-2",
		Layer: "embedding", Similarity: &sim, Status: "pending", Band: "HIGH",
	}); err != nil {
		t.Fatalf("UpsertCandidate: %v", err)
	}
	asin := "B000TEST01"
	d.store.EXPECT().GetBookByID(mock.Anything).RunAndReturn(func(id string) (*database.Book, error) {
		if id == "e-gone" {
			return nil, nil
		}
		b := &database.Book{ID: id, Title: "Book " + id}
		if id == "e-3" {
			b.ASIN = &asin
		}
		return b, nil
	}).Maybe()
	d.store.EXPECT().ListBookSearchRows().Return([]database.BookSearchRow{
		{ID: "e-1", Title: "Needle Tale"}, {ID: "e-2", Title: "Other"},
		{ID: "e-3", Title: "Other"}, {ID: "e-4", Title: "Other"},
		{ID: "e-5", Title: "Other"}, {ID: "e-6", Title: "Other"}, {ID: "e-7", Title: "Other"},
	}, nil).Maybe()

	// Series 7 is e-1, e-2 and e-3: pairs e-1/e-2 and e-2/e-7 have one book
	// outside it (e-7), and e-3/e-4 has e-4 outside, so only e-1/e-2 qualifies.
	d.seriesBooks.EXPECT().GetBooksBySeriesIDAllVersions(7).
		Return([]database.BookCore{{ID: "e-1"}, {ID: "e-2"}, {ID: "e-3"}}, nil).Maybe()

	cases := []struct {
		name  string
		query string
		want  int
	}{
		{"unfiltered", "", 6},
		{"series_id", "series_id=7", 1},
		{"band", "band=LOW", 2},
		{"entity_id", "entity_id=e-2", 2},
		{"q", "q=needle", 1},
		{"entity_type", "entity_type=book", 5},
		{"band and entity_id", "band=LOW&entity_id=e-2", 1},
		{"both_unmatched", "both_unmatched=true", 4},
		{"source", "source=manual", 1},
		{"min_similarity", "min_similarity=0.95", 4},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sep := ""
			if tc.query != "" {
				sep = "&"
			}
			lw := doReq(t, h.ListDedupCandidates, http.MethodGet,
				"/api/v1/dedup/candidates?limit=100"+sep+tc.query, nil, nil)
			if lw.Code != http.StatusOK {
				t.Fatalf("list status=%d body=%s", lw.Code, lw.Body.String())
			}
			var list struct {
				Data struct {
					Candidates []struct {
						ID int64 `json:"id"`
					} `json:"candidates"`
				} `json:"data"`
			}
			if err := json.Unmarshal(lw.Body.Bytes(), &list); err != nil {
				t.Fatalf("decode list: %v", err)
			}
			ew := doReq(t, h.ExportDedupCandidates, http.MethodGet,
				"/api/v1/dedup/candidates/export?format=json"+sep+tc.query, nil, nil)
			if ew.Code != http.StatusOK {
				t.Fatalf("export status=%d body=%s", ew.Code, ew.Body.String())
			}
			var exp struct {
				Candidates []struct {
					CandidateID int64 `json:"candidate_id"`
				} `json:"candidates"`
			}
			if err := json.Unmarshal(ew.Body.Bytes(), &exp); err != nil {
				t.Fatalf("decode export: %v", err)
			}
			listIDs, expIDs := map[int64]bool{}, map[int64]bool{}
			for _, c := range list.Data.Candidates {
				listIDs[c.ID] = true
			}
			for _, c := range exp.Candidates {
				expIDs[c.CandidateID] = true
			}
			if len(listIDs) != tc.want {
				t.Fatalf("list returned %d rows, want %d (fixture check)", len(listIDs), tc.want)
			}
			if listIDs[deadID] || expIDs[deadID] {
				t.Fatalf("pair with a missing book %d leaked: list=%v export=%v", deadID, listIDs[deadID], expIDs[deadID])
			}
			if len(expIDs) != len(listIDs) {
				t.Fatalf("export has %d rows, list has %d", len(expIDs), len(listIDs))
			}
			for id := range listIDs {
				if !expIDs[id] {
					t.Fatalf("list row %d missing from export", id)
				}
			}
		})
	}
}

// TestExportDedupCandidates_TruncationHeaders pins that a file cut at the row
// cap says so: X-Total-Count carries the full match count and
// X-Export-Truncated marks the cut, so a partial file is never mistaken for the
// whole set.
func TestExportDedupCandidates_TruncationHeaders(t *testing.T) {
	h, d := newHandler(t)
	insertCandidate(t, d.es, "t-1", "t-2")
	insertCandidate(t, d.es, "t-3", "t-4")
	insertCandidate(t, d.es, "t-5", "t-6")
	d.store.EXPECT().GetBookByID(mock.Anything).RunAndReturn(func(id string) (*database.Book, error) {
		return &database.Book{ID: id, Title: "Book " + id}, nil
	}).Maybe()

	w := doReq(t, h.ExportDedupCandidates, http.MethodGet, "/api/v1/dedup/candidates/export?format=json", nil, nil)
	if got := w.Header().Get("X-Total-Count"); got != "3" {
		t.Fatalf("X-Total-Count=%q want 3", got)
	}
	if got := w.Header().Get("X-Export-Truncated"); got != "" {
		t.Fatalf("X-Export-Truncated=%q on an untruncated export", got)
	}

	restore := deduphandler.SetExportRowCapForTest(2)
	defer restore()
	w = doReq(t, h.ExportDedupCandidates, http.MethodGet, "/api/v1/dedup/candidates/export?format=json", nil, nil)
	if got := w.Header().Get("X-Total-Count"); got != "3" {
		t.Fatalf("X-Total-Count=%q want 3 (the full match count)", got)
	}
	if got := w.Header().Get("X-Export-Truncated"); got != "true" {
		t.Fatalf("X-Export-Truncated=%q want true", got)
	}
	var exp struct {
		Count int `json:"count"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &exp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if exp.Count != 2 {
		t.Fatalf("count=%d want 2 (the cap)", exp.Count)
	}
}

func seriesBooks(ids ...string) []database.BookCore {
	out := make([]database.BookCore, 0, len(ids))
	for _, id := range ids {
		out = append(out, database.BookCore{ID: id})
	}
	return out
}

type seriesListResp struct {
	Data struct {
		Candidates []map[string]any `json:"candidates"`
		Total      int              `json:"total"`
	} `json:"data"`
}

func TestListDedupCandidates_SeriesID(t *testing.T) {
	// The By-series view's counts open these rows: pairs whose BOTH books are in
	// the series (the series summary's rule). Scan-level, so total is the whole
	// series even when the page holds one row.
	h, d := newHandler(t)
	insertCandidate(t, d.es, "s-1", "s-2")
	insertCandidate(t, d.es, "s-2", "s-3")
	// One in-series book on EACH side of the pair, the other outside the series.
	// "a-out" sorts before "s-1" (in-series book lands on side B) and "z-out"
	// after it (side A): a predicate that checked only one side would pass one
	// of these two.
	insertCandidate(t, d.es, "a-out", "s-1")
	insertCandidate(t, d.es, "s-1", "z-out")
	insertCandidate(t, d.es, "n-1", "n-2") // no series at all
	d.seriesBooks.EXPECT().GetBooksBySeriesIDAllVersions(7).
		Return(seriesBooks("s-1", "s-2", "s-3"), nil)
	d.store.EXPECT().GetBookByID(mock.Anything).
		Return(&database.Book{ID: "x", Title: "T"}, nil).Maybe()

	w := doReq(t, h.ListDedupCandidates, http.MethodGet,
		"/api/v1/dedup/candidates?series_id=7&limit=1", nil, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d want 200; body=%s", w.Code, w.Body.String())
	}
	var resp seriesListResp
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Data.Total != 2 || len(resp.Data.Candidates) != 1 {
		t.Fatalf("total=%d len=%d want total 2 (whole series) and a page of 1; body=%s",
			resp.Data.Total, len(resp.Data.Candidates), w.Body.String())
	}
	for _, row := range resp.Data.Candidates {
		a, _ := row["entity_a_id"].(string)
		b, _ := row["entity_b_id"].(string)
		if !strings.HasPrefix(a, "s-") || !strings.HasPrefix(b, "s-") {
			t.Fatalf("pair outside the series leaked: %v", row)
		}
	}
}

func TestListDedupCandidates_SeriesIDWithNoBooksMatchesNothing(t *testing.T) {
	h, d := newHandler(t)
	insertCandidate(t, d.es, "s-1", "s-2")
	d.seriesBooks.EXPECT().GetBooksBySeriesIDAllVersions(99).Return(nil, nil)

	w := doReq(t, h.ListDedupCandidates, http.MethodGet,
		"/api/v1/dedup/candidates?series_id=99", nil, nil)
	var resp seriesListResp
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if w.Code != http.StatusOK || resp.Data.Total != 0 || len(resp.Data.Candidates) != 0 {
		t.Fatalf("an empty series must list nothing, not everything; status=%d body=%s", w.Code, w.Body.String())
	}
}

func TestListDedupCandidates_SeriesIDReadFailureIs500(t *testing.T) {
	// A failed series read must not degrade to "the series has no pairs" (a 200
	// with an empty list reads as a correct answer).
	h, d := newHandler(t)
	insertCandidate(t, d.es, "s-1", "s-2")
	d.seriesBooks.EXPECT().GetBooksBySeriesIDAllVersions(7).Return(nil, fmt.Errorf("store down"))

	w := doReq(t, h.ListDedupCandidates, http.MethodGet,
		"/api/v1/dedup/candidates?series_id=7", nil, nil)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status=%d want 500; body=%s", w.Code, w.Body.String())
	}
}

func TestListDedupCandidates_SeriesIDExcludesDeadBookRows(t *testing.T) {
	// The summary counts a pair only if both books resolve; the list drops a
	// dead-book row. Same rule, so the number on the row equals the rows listed.
	h, d := newHandler(t)
	insertCandidate(t, d.es, "s-1", "s-2")
	insertCandidate(t, d.es, "s-2", "s-3")
	d.seriesBooks.EXPECT().GetBooksBySeriesIDAllVersions(7).
		Return(seriesBooks("s-1", "s-2", "s-3"), nil)
	d.store.EXPECT().GetBookByID("s-3").Return(nil, nil)
	d.store.EXPECT().GetBookByID(mock.Anything).
		Return(&database.Book{ID: "x", Title: "T"}, nil).Maybe()

	w := doReq(t, h.ListDedupCandidates, http.MethodGet,
		"/api/v1/dedup/candidates?series_id=7", nil, nil)
	var resp seriesListResp
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Data.Candidates) != 1 || resp.Data.Total != 1 {
		t.Fatalf("dead-book row listed or total not reduced; body=%s", w.Body.String())
	}
}

func TestListDedupCandidates_SeriesIDInvalid(t *testing.T) {
	h, _ := newHandler(t)
	for _, v := range []string{"abc", "0", "-3"} {
		w := doReq(t, h.ListDedupCandidates, http.MethodGet,
			"/api/v1/dedup/candidates?series_id="+v, nil, nil)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("series_id=%s: status=%d want 400", v, w.Code)
		}
	}
}

// mergedCounter is the handler's books publisher in tests: it counts
// dedup.merged announcements. The embedded nil Publisher panics on any other
// topic, which this handler never publishes.
type mergedCounter struct {
	topics.Publisher
	n *int
}

func (m mergedCounter) DedupMerged(context.Context, topics.DedupMergedV1) { *m.n++ }

// allowKeepReads lets the list's keep choice (keep_choice.go) read each book's
// files: none, so every pair is decided on metadata and the tie-break.
func allowKeepReads(d testDeps) {
	d.store.EXPECT().GetBookFiles(mock.Anything).Return(nil, nil).Maybe()
}
