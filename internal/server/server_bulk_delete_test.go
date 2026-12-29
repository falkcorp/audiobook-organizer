// file: internal/server/server_bulk_delete_test.go
// guid: a1b2c3d4-e5f6-7890-abcd-ef1234567890

package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// bulkDeleteResponse is the common response shape for bulk-delete endpoints.
type bulkDeleteResponse struct {
	Deleted int      `json:"deleted"`
	Skipped int      `json:"skipped"`
	Errors  []string `json:"errors"`
	Total   int      `json:"total"`
}

func postJSON(server *Server, path string, body any) *httptest.ResponseRecorder {
	data, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(data))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.router.ServeHTTP(w, req)
	return w
}

// ---------- Authors bulk-delete ----------

func TestBulkDeleteAuthors_AllEmpty(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	store := database.GetGlobalStore()

	// Create authors with no books
	a1, err := store.CreateAuthor("Author One")
	require.NoError(t, err)
	a2, err := store.CreateAuthor("Author Two")
	require.NoError(t, err)

	w := postJSON(server, "/api/v1/authors/bulk-delete", map[string]any{
		"ids": []int{a1.ID, a2.ID},
	})

	assert.Equal(t, http.StatusOK, w.Code)

	var envelope struct {
		Data bulkDeleteResponse `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &envelope))

	resp := envelope.Data
	assert.Equal(t, 2, resp.Deleted)
	assert.Equal(t, 0, resp.Skipped)
	assert.Empty(t, resp.Errors)
	assert.Equal(t, 2, resp.Total)

	// Verify authors are actually gone (GetAuthorByID returns nil, nil for missing)
	a, err := store.GetAuthorByID(a1.ID)
	assert.NoError(t, err)
	assert.Nil(t, a)
	a, err = store.GetAuthorByID(a2.ID)
	assert.NoError(t, err)
	assert.Nil(t, a)
}

func TestBulkDeleteAuthors_SkipsAuthorsWithBooks(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	store := database.GetGlobalStore()

	// Create two authors
	authorWithBooks, err := store.CreateAuthor("Has Books")
	require.NoError(t, err)
	authorEmpty, err := store.CreateAuthor("No Books")
	require.NoError(t, err)

	// Create a book linked to the first author
	_, err = store.CreateBook(&database.Book{
		Title:    "Test Book",
		AuthorID: &authorWithBooks.ID,
		FilePath: "/tmp/test.m4b",
	})
	require.NoError(t, err)

	w := postJSON(server, "/api/v1/authors/bulk-delete", map[string]any{
		"ids": []int{authorWithBooks.ID, authorEmpty.ID},
	})

	assert.Equal(t, http.StatusOK, w.Code)

	var wrapper struct {
		Data bulkDeleteResponse `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &wrapper))
	resp := wrapper.Data

	assert.Equal(t, 1, resp.Deleted)
	assert.Equal(t, 1, resp.Skipped)
	assert.Empty(t, resp.Errors)
	assert.Equal(t, 2, resp.Total)

	// Author with books should still exist
	a, err := store.GetAuthorByID(authorWithBooks.ID)
	assert.NoError(t, err)
	assert.Equal(t, "Has Books", a.Name)
}

func TestBulkDeleteAuthors_InvalidBody(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	req := httptest.NewRequest(http.MethodPost, "/api/v1/authors/bulk-delete",
		bytes.NewReader([]byte(`{"bad": true}`)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code)
}

func TestBulkDeleteAuthors_EmptyIDs(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	w := postJSON(server, "/api/v1/authors/bulk-delete", map[string]any{
		"ids": []int{},
	})

	// Gin binding:"required" accepts empty slices — returns 200 with zero results
	assert.Equal(t, http.StatusOK, w.Code)

	var wrapper struct {
		Data bulkDeleteResponse `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &wrapper))
	resp := wrapper.Data
	assert.Equal(t, 0, resp.Deleted)
	assert.Equal(t, 0, resp.Total)
}

func TestBulkDeleteAuthors_NonexistentIDs(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	// IDs that don't exist — GetBooksByAuthorIDCore returns empty, DeleteAuthor may error or succeed
	w := postJSON(server, "/api/v1/authors/bulk-delete", map[string]any{
		"ids": []int{99999, 99998},
	})

	assert.Equal(t, http.StatusOK, w.Code)

	var wrapper struct {
		Data bulkDeleteResponse `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &wrapper))
	resp := wrapper.Data

	// Either deleted (no books to block) or errored — total should match
	assert.Equal(t, 2, resp.Total)
	assert.Equal(t, 0, resp.Skipped)
}

func TestBulkDeleteAuthors_MixedResults(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	store := database.GetGlobalStore()

	// Create three authors
	a1, err := store.CreateAuthor("Empty Author 1")
	require.NoError(t, err)
	a2, err := store.CreateAuthor("Author With Book")
	require.NoError(t, err)
	a3, err := store.CreateAuthor("Empty Author 2")
	require.NoError(t, err)

	// Link a book to a2
	_, err = store.CreateBook(&database.Book{
		Title:    "A Book",
		AuthorID: &a2.ID,
		FilePath: "/tmp/book.m4b",
	})
	require.NoError(t, err)

	w := postJSON(server, "/api/v1/authors/bulk-delete", map[string]any{
		"ids": []int{a1.ID, a2.ID, a3.ID},
	})

	assert.Equal(t, http.StatusOK, w.Code)

	var wrapper struct {
		Data bulkDeleteResponse `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &wrapper))
	resp := wrapper.Data

	assert.Equal(t, 2, resp.Deleted)
	assert.Equal(t, 1, resp.Skipped)
	assert.Equal(t, 3, resp.Total)
}

// ---------- Authors bulk-delete with mock store ----------

// TestBulkDeleteAuthors_StoreError asserts the fail-closed contract.
//
// This test previously described the opposite behaviour: a per-author read
// error produced one soft entry in "errors" while the other IDs deleted anyway.
// That shape came from asking GetBooksByAuthorIDCore once per ID, and that
// getter is the display listing — it skips trashed and non-primary books that
// still hold the author_id, and misses junction-only co-author credits
// entirely. The handler now asks for UNFILTERED reference counts once for the
// whole request, so a failure to obtain them is not a per-ID inconvenience: it
// means the "is anything still pointing at this?" question is unanswerable, and
// deleting anyway is precisely the bug. Nothing is deleted, and the request
// fails loudly.
func TestBulkDeleteAuthors_StoreError(t *testing.T) {
	deleteCalls := 0
	mock := &database.MockStore{
		GetAllAuthorBookRefCountsFunc: func() (map[int]int, error) {
			return nil, fmt.Errorf("db connection lost")
		},
		DeleteAuthorFunc: func(id int) error {
			deleteCalls++
			return nil
		},
	}
	server, cleanup := setupTestServerWithStore(t, mock)
	defer cleanup()

	w := postJSON(server, "/api/v1/authors/bulk-delete", map[string]any{
		"ids": []int{1, 2},
	})

	assert.Equal(t, http.StatusInternalServerError, w.Code,
		"an unanswerable reference count must fail the request, not delete on a guess")
	assert.Zero(t, deleteCalls,
		"no author may be deleted when the reference count could not be read")
}

func TestBulkDeleteAuthors_DeleteError(t *testing.T) {
	mock := &database.MockStore{
		GetBooksByAuthorIDCoreFunc: func(authorID int) ([]database.BookCore, error) {
			return nil, nil // no books
		},
		DeleteAuthorFunc: func(id int) error {
			return fmt.Errorf("delete failed for %d", id)
		},
	}
	server, cleanup := setupTestServerWithStore(t, mock)
	defer cleanup()

	w := postJSON(server, "/api/v1/authors/bulk-delete", map[string]any{
		"ids": []int{1},
	})

	assert.Equal(t, http.StatusOK, w.Code)

	var wrapper struct {
		Data bulkDeleteResponse `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &wrapper))
	resp := wrapper.Data

	assert.Equal(t, 0, resp.Deleted)
	assert.Equal(t, 0, resp.Skipped)
	assert.Len(t, resp.Errors, 1)
	assert.Contains(t, resp.Errors[0], "delete failed")
}

// ---------- Series bulk-delete ----------

func TestBulkDeleteSeries_AllEmpty(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	store := database.GetGlobalStore()

	s1, err := store.CreateSeries("Series One", nil)
	require.NoError(t, err)
	s2, err := store.CreateSeries("Series Two", nil)
	require.NoError(t, err)

	w := postJSON(server, "/api/v1/series/bulk-delete", map[string]any{
		"ids": []int{s1.ID, s2.ID},
	})

	assert.Equal(t, http.StatusOK, w.Code)

	var envelope struct {
		Data bulkDeleteResponse `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &envelope))

	resp := envelope.Data
	assert.Equal(t, 2, resp.Deleted)
	assert.Equal(t, 0, resp.Skipped)
	assert.Empty(t, resp.Errors)
	assert.Equal(t, 2, resp.Total)

	// Verify series are gone (GetSeriesByID returns nil, nil for missing)
	s, err := store.GetSeriesByID(s1.ID)
	assert.NoError(t, err)
	assert.Nil(t, s)
	s, err = store.GetSeriesByID(s2.ID)
	assert.NoError(t, err)
	assert.Nil(t, s)
}

func TestBulkDeleteSeries_SkipsSeriesWithBooks(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	store := database.GetGlobalStore()

	seriesWithBooks, err := store.CreateSeries("Has Books", nil)
	require.NoError(t, err)
	seriesEmpty, err := store.CreateSeries("No Books", nil)
	require.NoError(t, err)

	_, err = store.CreateBook(&database.Book{
		Title:    "Book In Series",
		SeriesID: &seriesWithBooks.ID,
		FilePath: "/tmp/series-book.m4b",
	})
	require.NoError(t, err)

	w := postJSON(server, "/api/v1/series/bulk-delete", map[string]any{
		"ids": []int{seriesWithBooks.ID, seriesEmpty.ID},
	})

	assert.Equal(t, http.StatusOK, w.Code)

	var wrapper struct {
		Data bulkDeleteResponse `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &wrapper))
	resp := wrapper.Data

	assert.Equal(t, 1, resp.Deleted)
	assert.Equal(t, 1, resp.Skipped)
	assert.Empty(t, resp.Errors)
	assert.Equal(t, 2, resp.Total)

	// Series with books should still exist
	s, err := store.GetSeriesByID(seriesWithBooks.ID)
	assert.NoError(t, err)
	assert.Equal(t, "Has Books", s.Name)
}

func TestBulkDeleteSeries_InvalidBody(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	req := httptest.NewRequest(http.MethodPost, "/api/v1/series/bulk-delete",
		bytes.NewReader([]byte(`not json`)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code)
}

func TestBulkDeleteSeries_EmptyIDs(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	w := postJSON(server, "/api/v1/series/bulk-delete", map[string]any{
		"ids": []int{},
	})

	// Gin binding:"required" accepts empty slices — returns 200 with zero results
	assert.Equal(t, http.StatusOK, w.Code)

	var wrapper struct {
		Data bulkDeleteResponse `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &wrapper))
	resp := wrapper.Data
	assert.Equal(t, 0, resp.Deleted)
	assert.Equal(t, 0, resp.Total)
}

func TestBulkDeleteSeries_MixedResults(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	store := database.GetGlobalStore()

	s1, err := store.CreateSeries("Empty 1", nil)
	require.NoError(t, err)
	s2, err := store.CreateSeries("With Book", nil)
	require.NoError(t, err)
	s3, err := store.CreateSeries("Empty 2", nil)
	require.NoError(t, err)

	_, err = store.CreateBook(&database.Book{
		Title:    "Linked Book",
		SeriesID: &s2.ID,
		FilePath: "/tmp/linked.m4b",
	})
	require.NoError(t, err)

	w := postJSON(server, "/api/v1/series/bulk-delete", map[string]any{
		"ids": []int{s1.ID, s2.ID, s3.ID},
	})

	assert.Equal(t, http.StatusOK, w.Code)

	var wrapper struct {
		Data bulkDeleteResponse `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &wrapper))
	resp := wrapper.Data

	assert.Equal(t, 2, resp.Deleted)
	assert.Equal(t, 1, resp.Skipped)
	assert.Equal(t, 3, resp.Total)
}

// ---------- Series bulk-delete with mock store ----------

// TestBulkDeleteSeries_StoreError asserts the fail-closed contract.
//
// This test previously described the opposite behaviour: a per-series read
// error produced one soft entry in "errors" while the other IDs deleted
// anyway. That shape came from asking GetBooksBySeriesIDCore once per ID, and
// that counter is the display counter — it skips trashed and non-primary books
// that still hold the series_id, which is what stranded 13,322 books behind
// deleted series. The handler now asks for UNFILTERED reference counts once for
// the whole request, so a failure to obtain them is not a per-ID inconvenience:
// it means the "is anything still pointing at this?" question is unanswerable,
// and deleting anyway is precisely the bug. Nothing is deleted, and the request
// fails loudly.
func TestBulkDeleteSeries_StoreError(t *testing.T) {
	deleteCalls := 0
	mock := &database.MockStore{
		GetAllSeriesBookRefCountsFunc: func() (map[int]int, error) {
			return nil, fmt.Errorf("db read error")
		},
		DeleteSeriesFunc: func(id int) error {
			deleteCalls++
			return nil
		},
	}
	server, cleanup := setupTestServerWithStore(t, mock)
	defer cleanup()

	w := postJSON(server, "/api/v1/series/bulk-delete", map[string]any{
		"ids": []int{1, 2},
	})

	assert.Equal(t, http.StatusInternalServerError, w.Code,
		"an unanswerable reference count must fail the request, not delete on a guess")
	assert.Zero(t, deleteCalls,
		"no series may be deleted when the reference count could not be read")
}

func TestBulkDeleteSeries_DeleteError(t *testing.T) {
	mock := &database.MockStore{
		GetBooksBySeriesIDCoreFunc: func(seriesID int) ([]database.BookCore, error) {
			return nil, nil
		},
		DeleteSeriesFunc: func(id int) error {
			return fmt.Errorf("cannot delete series %d", id)
		},
	}
	server, cleanup := setupTestServerWithStore(t, mock)
	defer cleanup()

	w := postJSON(server, "/api/v1/series/bulk-delete", map[string]any{
		"ids": []int{5},
	})

	assert.Equal(t, http.StatusOK, w.Code)

	var wrapper struct {
		Data bulkDeleteResponse `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &wrapper))
	resp := wrapper.Data

	assert.Equal(t, 0, resp.Deleted)
	assert.Equal(t, 0, resp.Skipped)
	assert.Len(t, resp.Errors, 1)
	assert.Contains(t, resp.Errors[0], "cannot delete series")
}

// A book that joins a series between the handlers' count and the delete: the
// store keeps the series, and the answer is the one for a series with books, not
// a server error.
func TestDeleteSeries_ABookThatJoinedAfterTheCountIsNotAnError(t *testing.T) {
	mock := &database.MockStore{
		DeleteSeriesFunc: func(id int) error {
			return fmt.Errorf("delete series %d: %w (1)", id, database.ErrSeriesReferenced)
		},
	}
	server, cleanup := setupTestServerWithStore(t, mock)
	defer cleanup()

	w := postJSON(server, "/api/v1/series/bulk-delete", map[string]any{"ids": []int{5}})
	require.Equal(t, http.StatusOK, w.Code)
	var wrapper struct {
		Data bulkDeleteResponse `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &wrapper))
	assert.Equal(t, 0, wrapper.Data.Deleted)
	assert.Equal(t, 1, wrapper.Data.Skipped)
	assert.Empty(t, wrapper.Data.Errors)

	req := httptest.NewRequest(http.MethodDelete, "/api/v1/series/5", nil)
	rec := httptest.NewRecorder()
	server.router.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusConflict, rec.Code)
}
