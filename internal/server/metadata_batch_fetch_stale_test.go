// file: internal/server/metadata_batch_fetch_stale_test.go
// guid: 94517ca9-634c-4760-83e5-5b98eecf127a

package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart/taskstarttest"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
	"github.com/falkcorp/mediacore/tasks"
)

// TestBatchFetchCandidates_StaleStartsWithoutResolving pins the 2026-12-17
// prod failure: the route resolved the stale set inside the request (a
// whole-library cache read), took over two minutes, the browser dropped the
// connection and the route answered 500 with nothing queued. {stale:true} now
// queues a forced run whose params carry stale=true and no ids; the run
// selects the set (candidateFetchCore's Stale branch, the predicate the summary
// count uses), so the request returns at once.
func TestBatchFetchCandidates_StaleStartsWithoutResolving(t *testing.T) {
	s, cleanup := setupTestServer(t)
	defer cleanup()
	store := s.storeForWiring()

	s.metadataFetchService = metafetch.NewService(store)
	client := &taskstarttest.Client{Ref: tasks.RunRef{ID: "run-1"}}
	s.taskClient = client.Provider()

	old := time.Now().Add(-2 * database.MetadataCacheTTL)
	b, err := store.CreateBook(&database.Book{Title: "Stale", FilePath: "/lib/Stale/b.m4b"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PutMetadataCache(&database.MetadataCandidateCache{
		BookID: b.ID, FetchedAt: old, SourceHash: "h", SearchFingerprint: "f",
	}); err != nil {
		t.Fatal(err)
	}

	w := postStaleFetch(t, s, `{"stale":true}`)
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, body %s", w.Code, w.Body.String())
	}
	var resp struct {
		Data struct {
			OperationID string `json:"operation_id"`
			BookCount   int    `json:"book_count"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Data.OperationID != "run-1" || resp.Data.BookCount != 0 {
		t.Fatalf("response = %+v, want the run's id and no count (the run selects)", resp.Data)
	}
	got := client.Starts()
	if len(got) != 1 || got[0].Kind != candidateFetchKind || got[0].Req.Route != "metadata-batch-fetch-candidates" {
		t.Fatalf("starts = %q, want one candidate fetch through the route's arm", client.Lines())
	}
	var params metadataCandidateFetchOpParams
	if err := json.Unmarshal(got[0].Req.Params, &params); err != nil {
		t.Fatalf("decode params: %v", err)
	}
	if !params.Stale || !params.Force || len(params.BookIDs) != 0 {
		t.Fatalf("params = %+v, want stale+force and no ids", params)
	}
}

// The run does not apply the matched filter, so the route refuses the pair.
func TestBatchFetchCandidates_StaleWithOnlyUnmatchedIsRefused(t *testing.T) {
	s, cleanup := setupTestServer(t)
	defer cleanup()
	s.metadataFetchService = metafetch.NewService(s.storeForWiring())
	w := postStaleFetch(t, s, `{"stale":true,"only_unmatched":true}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, body %s", w.Code, w.Body.String())
	}
}

// The stale selection the run uses is still the summary's set, reviewable or
// not: a known-empty stale row is in it, a fresh or rejected row is not.
func TestStaleCachedBookIDs_MatchesSummarySet(t *testing.T) {
	s, cleanup := setupTestServer(t)
	defer cleanup()
	store := s.storeForWiring()
	mfs := metafetch.NewService(store)
	old := time.Now().Add(-2 * database.MetadataCacheTTL)
	cand, err := json.Marshal(map[string]any{"title": "T", "score": 0.9})
	if err != nil {
		t.Fatal(err)
	}
	noMatch := "no_match"
	mk := func(title string, reviewStatus *string, candidates []json.RawMessage, fetchedAt time.Time) string {
		t.Helper()
		b, err := store.CreateBook(&database.Book{Title: title, FilePath: "/lib/" + title + "/b.m4b", MetadataReviewStatus: reviewStatus})
		if err != nil {
			t.Fatalf("CreateBook %s: %v", title, err)
		}
		if err := store.PutMetadataCache(&database.MetadataCandidateCache{
			BookID: b.ID, Candidates: candidates, FetchedAt: fetchedAt, SourceHash: "h", SearchFingerprint: "f",
		}); err != nil {
			t.Fatalf("PutMetadataCache %s: %v", title, err)
		}
		return b.ID
	}
	reviewableStale := mk("ReviewableStale", nil, []json.RawMessage{cand}, old)
	emptyStale := mk("EmptyStale", nil, nil, old)
	mk("Fresh", nil, []json.RawMessage{cand}, time.Now())
	mk("Rejected", &noMatch, []json.RawMessage{cand}, old)

	got, err := handlers.StaleCachedBookIDs(t.Context(), store, mfs)
	if err != nil {
		t.Fatalf("StaleCachedBookIDs: %v", err)
	}
	want := map[string]bool{reviewableStale: true, emptyStale: true}
	if len(got) != 2 || !want[got[0]] || !want[got[1]] {
		t.Fatalf("stale set = %v, want exactly %s and %s", got, reviewableStale, emptyStale)
	}
}

func postStaleFetch(t *testing.T, s *Server, body string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/metadata/batch-fetch-candidates", bytes.NewBufferString(body))
	c.Request.Header.Set("Content-Type", "application/json")
	s.handleBatchFetchCandidates(c)
	return w
}
