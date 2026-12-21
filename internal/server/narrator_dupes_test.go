// file: internal/server/narrator_dupes_test.go
// guid: beb341c7-dbbf-4d19-8780-19e090f3dd20

package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	dbtest "github.com/falkcorp/audiobook-organizer/internal/books/store/storetest"
	"github.com/falkcorp/audiobook-organizer/internal/cache"
)

func TestNarratorMergeParams_Check(t *testing.T) {
	require.Error(t, narratorMergeParams{}.check())
	require.Error(t, narratorMergeParams{KeepID: 1}.check())
	require.Error(t, narratorMergeParams{KeepID: 1, MergeIDs: []int{1}}.check(), "only the keeper")
	require.Error(t, narratorMergeParams{KeepID: 1, MergeIDs: []int{0}}.check())
	require.NoError(t, narratorMergeParams{KeepID: 1, MergeIDs: []int{1, 2}}.check())
}

// GET /narrators/duplicates answers from the store on the first call, caches it,
// and a merge's invalidation makes the next call recompute.
func TestListNarratorDuplicates(t *testing.T) {
	gin.SetMode(gin.TestMode)
	st := dbtest.NewStore(t)
	a, err := st.CreateNarrator("R.C. Bray")
	require.NoError(t, err)
	b, err := st.CreateNarrator("R. C. Bray")
	require.NoError(t, err)
	_, err = st.CreateNarrator("Kate Reading")
	require.NoError(t, err)
	book, err := st.CreateBook(&database.Book{Title: "X", FilePath: "/lib/x.m4b"})
	require.NoError(t, err)
	require.NoError(t, st.SetBookNarrators(book.ID, []database.BookNarrator{{BookID: book.ID, NarratorID: b.ID, Role: "narrator"}}))

	s := &Server{store: st, dedupCache: cache.NewWithLimit[gin.H]("dedup-test", time.Hour, 10)}
	get := func() map[string]any {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/narrators/duplicates", nil)
		s.listNarratorDuplicates(c)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var body map[string]any
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
		if d, ok := body["data"].(map[string]any); ok {
			return d
		}
		return body
	}
	got := get()
	require.EqualValues(t, 1, got["count"])
	require.EqualValues(t, 3, got["total_narrators"])
	raw, _ := json.Marshal(got["groups"])
	require.True(t, strings.Contains(string(raw), `"id":`+itoa(b.ID)), "the narrator with books is the keeper: %s", raw)
	require.True(t, strings.Contains(string(raw), `"id":`+itoa(a.ID)))

	_, ok := s.dedupCache.Get(narratorDupesCacheKey)
	require.True(t, ok, "the answer is cached")
	s.afterNarratorMerge()
	_, ok = s.dedupCache.Get(narratorDupesCacheKey)
	require.False(t, ok, "a merge drops it")
}

