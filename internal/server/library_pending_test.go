// file: internal/server/library_pending_test.go
// guid: d7cc9b3c-b552-40f4-a2a1-213767bb7a00

package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type retryClient struct {
	tasks.Client
	kind    tasks.Kind
	request tasks.StartRequest
}

func (c *retryClient) Start(_ context.Context, k tasks.Kind, r tasks.StartRequest) (tasks.RunRef, error) {
	c.kind = k
	c.request = r
	return tasks.RunRef{}, nil
}

func TestPendingLibraryHandlers(t *testing.T) {
	db, err := database.NewPebbleStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	client := &retryClient{}
	s := &Server{store: db, taskClient: func() tasks.Client { return client }}
	root := t.TempDir()
	for _, title := range []string{"First", "Second"} {
		folder := filepath.Join(root, "Writer", title)
		require.NoError(t, db.UpsertScanPending(t.Context(), database.ScanPending{Folder: folder, Root: root, Files: []database.ScanPendingFile{{Path: filepath.Join(folder, "chapter.mp3")}}}))
	}
	router := gin.New()
	router.GET("/pending", s.listPendingFolders)
	router.POST("/pending/:id/retry", s.retryPendingFolder)
	call := func(method, path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
		return rec
	}
	var page struct {
		Items []struct{ ID, Author string }
		Next  string
		Total int
	}
	rec := call(http.MethodGet, "/pending?limit=1")
	require.Equal(t, 200, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &page))
	require.Len(t, page.Items, 1)
	require.Equal(t, "Writer", page.Items[0].Author)
	require.Equal(t, 2, page.Total)
	id := page.Next
	require.NotEmpty(t, id)
	require.NoError(t, json.Unmarshal(call(http.MethodGet, "/pending?after="+id).Body.Bytes(), &page))
	require.Len(t, page.Items, 1)
	require.NotEqual(t, id, page.Items[0].ID)
	retry := "/pending/" + id + "/retry"
	require.Equal(t, 409, call(http.MethodPost, retry).Code)
	_, err = db.ClaimScanPending(t.Context(), []string{id}, "run")
	require.NoError(t, err)
	require.NoError(t, db.ReleaseScanPending(t.Context(), id, errors.New("read failed")))
	require.Equal(t, 202, call(http.MethodPost, retry).Code)
	row, err := db.GetScanPending(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, "pending", row.State)
	require.Zero(t, row.Attempts)
	require.Empty(t, row.LastError)
	require.Equal(t, scanProcessKind, client.kind)
	var p processParams
	require.NoError(t, json.Unmarshal(client.request.Params, &p))
	require.Equal(t, processParams{IDs: []string{id}, MaxFolders: 1}, p, "a retry processes its folder, not the whole queue")
}
