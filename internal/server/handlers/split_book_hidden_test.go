// file: internal/server/handlers/split_book_hidden_test.go
// guid: d13c0c58-c514-41f9-9ba4-6a19fecb46a0

package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	dbtest "github.com/falkcorp/audiobook-organizer/internal/books/store/storetest"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart/taskstarttest"
	"github.com/falkcorp/audiobook-organizer/internal/dedup"
)

// A candidate holding a hidden book is not in the caller's list, so its id
// answers 404 and joins nothing.
func TestMergeSplitBookCandidate_HiddenBookIsNotFound(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := dbtest.NewStore(t)
	ids := []string{"split-open", "split-hidden"}
	for _, id := range ids {
		_, err := store.CreateBook(&database.Book{ID: id, Title: "Sample Work", FilePath: "/lib/sample/" + id + ".mp3", HiddenFromOthers: id == "split-hidden"})
		require.NoError(t, err)
	}
	cands := &splitBookBulkStore{candidates: map[string]*dedup.SplitBookCandidate{"c": {ID: "c", BookIDs: ids}}}
	w := postSplitMerge(NewSplitBookHandler(taskstart.Starter{}, cands, store), "c", ids[0])
	require.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
	for _, id := range ids {
		b, err := store.GetBookByID(id)
		require.NoError(t, err)
		require.False(t, b.IsSoftDeleted(), id)
	}
}

// The bulk route takes the same ids, so it refuses the same candidate.
func TestBulkMergeSplitBookCandidates_HiddenBookIsNotFound(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := dbtest.NewStore(t)
	for _, id := range []string{"bulk-open", "bulk-hidden"} {
		_, err := store.CreateBook(&database.Book{ID: id, Title: "Sample Work", FilePath: "/lib/sample/" + id + ".mp3", HiddenFromOthers: id == "bulk-hidden"})
		require.NoError(t, err)
	}
	cands := &splitBookBulkStore{candidates: map[string]*dedup.SplitBookCandidate{"c": {ID: "c", BookIDs: []string{"bulk-open", "bulk-hidden"}}}}
	client := &taskstarttest.Client{}
	router := gin.New()
	router.POST("/bulk", NewSplitBookHandler(taskstart.New(client.Provider()), cands, store).BulkMergeSplitBookCandidates)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/bulk", strings.NewReader(`{"candidate_ids":["c"]}`))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(w, req)
	require.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
	require.Empty(t, client.Starts())
}
