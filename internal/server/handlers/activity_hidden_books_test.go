// file: internal/server/handlers/activity_hidden_books_test.go
// guid: f3bf2aec-6f6b-4c30-8755-879b3c74ba6f

package handlers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/audience"
	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// hiddenBookStore holds one book the owner hid ("Zebra Diary") and one anyone
// may see.
func hiddenBookStore(t *testing.T) *database.PebbleStore {
	t.Helper()
	store, err := database.NewPebbleStoreInMemory(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	store.WaitForWarmup()
	for _, b := range []database.Book{
		{ID: "open-1", Title: "Open Book", FilePath: "/lib/open/open.m4b"},
		{ID: "hidden-1", Title: "Zebra Diary", FilePath: "/lib/zd/zd-one.m4b", HiddenFromOthers: true},
	} {
		_, err := store.CreateBook(&b)
		require.NoError(t, err)
	}
	return store
}

func hiddenNamesOf(store any) func(context.Context) (*audiobooks.HiddenNames, error) {
	return func(ctx context.Context) (*audiobooks.HiddenNames, error) {
		return audiobooks.HiddenNamesFrom(ctx, store)
	}
}

type opLogRows []database.OpLogV2Row

func (r opLogRows) GetOpLogsV2(string, int) ([]database.OpLogV2Row, error) { return r, nil }

// TestActivity_LeavesOutHiddenBooks: no activity read names a book hidden from
// the caller, whichever part of the row says it, and the owner's reads are
// whole.
func TestActivity_LeavesOutHiddenBooks(t *testing.T) {
	gin.SetMode(gin.TestMode)
	log := &fakeActivityLog{entries: []database.ActivityEntry{
		{Summary: "row-open", BookID: "open-1", OperationID: "op", Source: "a"},
		{Summary: "row-id", BookID: "hidden-1", OperationID: "op", Source: "b"},
		{Summary: "row-title renamed Zebra Diary", OperationID: "op", Source: "b"},
		{Summary: "row-file wrote zd-one.m4b", OperationID: "op", Source: "b"},
		{Summary: "row-tag", Tags: []string{"book:hidden-1"}, OperationID: "op", Source: "b"},
		{Summary: "row-details", OperationID: "op", Source: "a", Details: map[string]any{
			"n": 1, "books": []any{map[string]any{"title": "Zebra Diary"}, map[string]any{"title": "Open Book"}}}},
		{Summary: "row-digest", Tier: database.DigestTier, Type: database.DailyDigestType, Source: "a", Details: map[string]any{
			"date": "2026-12-01", "items": []any{
				map[string]any{"type": "x", "summary": "item-open"},
				map[string]any{"type": "x", "summary": "item-hidden", "book_id": "hidden-1"},
				map[string]any{"type": "x", "summary": "item-title", "book": "Zebra Diary"},
			}}},
	}}
	opLogs := opLogRows{
		{OperationID: "logged", Message: "line-open", Attrs: `{"book_id":"open-1"}`},
		{OperationID: "logged", Message: "line-title Zebra Diary", Attrs: "{}"},
		{OperationID: "logged", Message: "line-attrs", Attrs: `{"path":"/lib/zd/zd-one.m4b"}`},
	}
	h := NewActivityHandler(log, opLogs, WithActivityHiddenBooks(hiddenNamesOf(hiddenBookStore(t))))
	r := gin.New()
	r.GET("/activity", h.ListActivity)
	r.GET("/activity/sources", h.ListActivitySources)
	r.GET("/operations/:id/activity", h.ListOperationActivity)
	r.POST("/operations/activity/merged", h.ListMergedOperationActivity)
	do := func(a audience.Audience, method, path, body string) string {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, asAudience(httptest.NewRequest(method, path, strings.NewReader(body)), a))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		return w.Body.String()
	}
	for _, tc := range []struct {
		method, path, body string
		shown, hidden      []string
	}{
		{http.MethodGet, "/activity", "",
			[]string{"row-open", "row-details", "Daily digest", "item-open", "Open Book", `"total":3`},
			[]string{"row-id", "row-title", "row-file", "row-tag", "item-hidden", "item-title"}},
		{http.MethodGet, "/activity/sources", "", []string{`"source":"a","count":3`}, []string{`"source":"b"`}},
		{http.MethodGet, "/operations/op/activity", "", []string{"row-open", "row-details"}, []string{"row-id", "row-title", "row-file", "row-tag"}},
		{http.MethodPost, "/operations/activity/merged", `{"ids":["op"]}`, []string{"row-open", "row-details"}, []string{"row-id", "row-title", "row-file", "row-tag"}},
		{http.MethodGet, "/operations/logged/activity", "", []string{"line-open", "line-attrs"}, []string{"line-title"}},
	} {
		if tc.path == "/operations/logged/activity" {
			log.entries = nil
		}
		theirs, owners := do(audience.Clean, tc.method, tc.path, tc.body), do(audience.Everything, tc.method, tc.path, tc.body)
		for _, s := range tc.shown {
			require.Contains(t, theirs, s, tc.path)
		}
		for _, s := range append(tc.hidden, "Zebra Diary", "hidden-1", "zd-one") {
			require.NotContains(t, theirs, s, tc.path)
		}
		for _, s := range tc.hidden {
			require.Contains(t, owners, s, tc.path)
		}
	}
}

// A visibility read that fails answers 500: the owner's rows are never served
// in its place.
func TestActivity_HiddenBooksUnreadableFailsClosed(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := NewActivityHandler(&fakeActivityLog{entries: []database.ActivityEntry{{Summary: "row-open"}}}, nil,
		WithActivityHiddenBooks(func(context.Context) (*audiobooks.HiddenNames, error) { return nil, errors.New("down") }))
	r := gin.New()
	r.GET("/activity", h.ListActivity)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, asAudience(httptest.NewRequest(http.MethodGet, "/activity", nil), audience.Clean))
	require.Equal(t, http.StatusInternalServerError, w.Code)
	require.NotContains(t, w.Body.String(), "row-open")
}
