// file: internal/server/publisher_dupes_test.go
// guid: 0c017ef6-e49a-4d15-9a01-169bd25fd56f

package server

import (
	"context"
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

func TestPublisherMergeParams_Check(t *testing.T) {
	require.Error(t, publisherMergeParams{}.check())
	require.Error(t, publisherMergeParams{KeepID: 1, MergeIDs: []int{0}}.check())
	require.Error(t, publisherMergeParams{KeepID: 1, Name: "Unknown"}.check())
	require.NoError(t, publisherMergeParams{KeepID: 1}.check(), "respelling one publisher's books")
	require.NoError(t, publisherMergeParams{KeepID: 1, MergeIDs: []int{2}, Name: "Tantor"}.check())
}

func TestPublisherDuplicatesAndMergeRoutes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	st := dbtest.NewStore(t)
	for title, pub := range map[string]string{"a": "Tantor Audio", "b": "Tantor Media", "c": "Podium"} {
		_, err := st.CreateBook(&database.Book{Title: title, FilePath: "/lib/" + title + ".m4b", Publisher: &pub})
		require.NoError(t, err)
	}
	s := &Server{store: st, dedupCache: cache.NewWithLimit[gin.H]("dedup-test", time.Hour, 10)}
	get := func() map[string]any {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/publishers/duplicates", nil)
		s.listPublisherDuplicates(c)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var body map[string]any
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
		if d, ok := body["data"].(map[string]any); ok {
			return d
		}
		return body
	}
	require.EqualValues(t, 0, get()["total_publishers"], "before the boot reconcile")
	_, err := st.ReconcilePublishers(context.Background())
	require.NoError(t, err)
	got := get()
	require.EqualValues(t, 3, got["total_publishers"], "the empty answer was not cached")
	require.EqualValues(t, 1, got["count"])

	_, ok := s.dedupCache.Get(publisherDupesCacheKey)
	require.True(t, ok)
	s.afterPublisherMerge()
	_, ok = s.dedupCache.Get(publisherDupesCacheKey)
	require.False(t, ok)

	post := func(body string) int {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/publishers/merge", strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		s.mergePublishers(c)
		return w.Code
	}
	tantor, err := st.FindPublisher("Tantor Audio")
	require.NoError(t, err)
	require.Equal(t, http.StatusNotFound, post(`{"keep_id":9999}`))
	require.Equal(t, http.StatusBadRequest, post(`{"keep_id":`+itoa(tantor.ID)+`,"name":"Podium"}`), "another publisher's name")
	require.Equal(t, http.StatusServiceUnavailable, post(`{"keep_id":`+itoa(tantor.ID)+`}`), "valid, but no runner in this test")
}
