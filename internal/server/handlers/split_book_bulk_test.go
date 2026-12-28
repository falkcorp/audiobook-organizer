// file: internal/server/handlers/split_book_bulk_test.go
// guid: 2a04b4ca-b833-41e1-99da-0c198846a34b

package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart/taskstarttest"
	"github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/gin-gonic/gin"
)

type splitBookBulkStore struct {
	candidates map[string]*dedup.SplitBookCandidate
}

func (s *splitBookBulkStore) List() ([]dedup.SplitBookCandidate, error) { return nil, nil }
func (s *splitBookBulkStore) Get(id string) (*dedup.SplitBookCandidate, error) {
	return s.candidates[id], nil
}
func (s *splitBookBulkStore) Delete(string) error { return nil }

func TestBulkMergeSplitBookCandidatesRejectsOverlapBeforeEnqueue(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := &splitBookBulkStore{candidates: map[string]*dedup.SplitBookCandidate{
		"first":  {ID: "first", BookIDs: []string{"a", "b"}},
		"second": {ID: "second", BookIDs: []string{"b", "c"}},
	}}
	client := &taskstarttest.Client{Ref: tasks.RunRef{ID: "op-bulk"}}
	h := NewSplitBookHandler(taskstart.New(client.Provider()), store, nil)
	router := gin.New()
	router.POST("/bulk", h.BulkMergeSplitBookCandidates)

	request := httptest.NewRequest(http.MethodPost, "/bulk", strings.NewReader(`{"candidate_ids":["first","second"]}`))
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, asOwner(request))

	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status: want %d, got %d: %s", http.StatusBadRequest, recorder.Code, recorder.Body.String())
	}
	if len(client.Starts()) != 0 {
		t.Fatal("overlapping candidates must not enqueue a mutation operation")
	}
}

func TestBulkMergeSplitBookCandidatesSnapshotsResolvedCandidate(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := &splitBookBulkStore{candidates: map[string]*dedup.SplitBookCandidate{
		"candidate": {ID: "candidate", BookIDs: []string{"keep", "source"}, SuggestedTitle: "Recovered title"},
	}}
	client := &taskstarttest.Client{Ref: tasks.RunRef{ID: "op-bulk"}}
	h := NewSplitBookHandler(taskstart.New(client.Provider()), store, nil)
	router := gin.New()
	router.POST("/bulk", h.BulkMergeSplitBookCandidates)

	request := httptest.NewRequest(http.MethodPost, "/bulk", strings.NewReader(`{"candidate_ids":["candidate"],"dry_run":true}`))
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, asOwner(request))

	if recorder.Code != http.StatusAccepted {
		t.Fatalf("status: want %d, got %d: %s", http.StatusAccepted, recorder.Code, recorder.Body.String())
	}
	want := `books.dedup.split-book-bulk-merge preview {"items":[{"candidate_id":"candidate","book_ids":["keep","source"],"keep_id":"keep","suggested_title":"Recovered title"}]}`
	if got := client.Lines(); len(got) != 1 || got[0] != want {
		t.Fatalf("starts = %q, want %q", got, want)
	}
}

// Only an explicit dry_run=false merges.
func TestBulkMergeSplitBookCandidatesModes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for body, preview := range map[string]bool{
		`{"candidate_ids":["c"]}`:                 true,
		`{"candidate_ids":["c"],"dry_run":null}`:  true,
		`{"candidate_ids":["c"],"dry_run":false}`: false,
	} {
		store := &splitBookBulkStore{candidates: map[string]*dedup.SplitBookCandidate{"c": {ID: "c", BookIDs: []string{"a", "b"}}}}
		client := &taskstarttest.Client{}
		router := gin.New()
		router.POST("/bulk", NewSplitBookHandler(taskstart.New(client.Provider()), store, nil).BulkMergeSplitBookCandidates)
		request := httptest.NewRequest(http.MethodPost, "/bulk", strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, asOwner(request))
		got := client.Starts()
		if len(got) != 1 || (got[0].Req.Mode == tasks.ModeRequestPreview) != preview {
			t.Fatalf("%s: status %d, starts %q, want preview=%v", body, recorder.Code, client.Lines(), preview)
		}
	}
}
