// file: internal/server/handlers/operations/hidden_books_test.go
// guid: 67e00f8e-65b3-47f8-91fe-f1d64d2dd2ff

package operations_test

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

	"github.com/falkcorp/audiobook-organizer/internal/audience"
	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	dbtest "github.com/falkcorp/audiobook-organizer/internal/books/store/storetest"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers/operations"
	operationsmocks "github.com/falkcorp/audiobook-organizer/internal/server/handlers/operations/mocks"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
)

// TestOperationReads_LeaveOutHiddenBooks: what an operation stored about a book
// the owner hid is not served to a caller who may not see it.
func TestOperationReads_LeaveOutHiddenBooks(t *testing.T) {
	gin.SetMode(gin.TestMode)
	books, err := database.NewPebbleStoreInMemory(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = books.Close() })
	books.WaitForWarmup()
	for _, b := range []database.Book{
		{ID: "open-1", Title: "Open Book", FilePath: "/lib/open/open.m4b"},
		{ID: "hidden-1", Title: "Zebra Diary", FilePath: "/lib/zd/zd-one.m4b", HiddenFromOthers: true},
	} {
		_, err := books.CreateBook(&b)
		require.NoError(t, err)
	}

	mock := operationsmocks.NewMockOperationsStore(t)
	rows := dbtest.NewMemOpRows()
	sum, err := database.SaveClassLists(rows, "op-1", map[string][]string{"filled": {"hidden-1", "open-1"}})
	require.NoError(t, err)
	stored, err := json.Marshal(map[string]any{"class_lists": sum, "books": []any{
		map[string]any{"book_id": "hidden-1", "was": "x"}, map[string]any{"title": "Zebra Diary"}, map[string]any{"title": "Open Book"}}})
	require.NoError(t, err)
	rd := string(stored)
	mock.EXPECT().GetOperationV2("op-1").Return(&database.OperationV2Row{ID: "op-1", DefID: "library.organize", ResultData: &rd}, nil)
	mock.EXPECT().GetOperationChanges("op-1").Return([]*database.OperationChange{
		{ID: "c1", OperationID: "op-1", BookID: "open-1", ChangeType: "metadata_update", NewValue: "Open Book"},
		{ID: "c2", OperationID: "op-1", BookID: "hidden-1", ChangeType: "metadata_update", NewValue: "changed"},
		{ID: "c3", OperationID: "op-1", ChangeType: "file_move", OldValue: "/lib/zd/zd-one.m4b", NewValue: "/lib/x"},
	}, nil)

	path := "/lib/zd/zd-one.m4b"
	h := operations.New(storeWithRows{mock, rows}, nil, nil, nil, nil,
		func(time.Duration) ([]database.Operation, error) {
			return []database.Operation{{ID: "stale-1", Message: "reading Zebra Diary", FolderPath: &path}}, nil
		}, nil,
		func([]*database.OperationChange) (*undo.UndoConflictReport, error) {
			return &undo.UndoConflictReport{TotalChanges: 3, BookDeleted: []undo.UndoConflictItem{{BookID: "hidden-1"}, {BookID: "open-1"}}}, nil
		}, nil).
		WithHiddenBooks(func(ctx context.Context) (*audiobooks.HiddenNames, error) {
			return audiobooks.HiddenNamesFrom(ctx, books)
		})
	r := gin.New()
	r.GET("/operations/stale", h.ListStaleOperations)
	r.GET("/operations/:id/result", h.GetOperationResult)
	r.GET("/operations/:id/changes", h.GetOperationChanges)
	r.GET("/operations/:id/undo/preflight", h.UndoPreflightHandler)
	r.GET("/operations/:id/class-lists/:class", h.GetOperationClassList)
	get := func(a audience.Audience, path string) string {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req.WithContext(audience.WithResolver(req.Context(), func() audience.Audience { return a })))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		return w.Body.String()
	}
	hiddenSays := []string{"hidden-1", "Zebra Diary", "zd"}
	for path, shown := range map[string]string{
		"/operations/stale":                   "stale-1",
		"/operations/op-1/result":             "Open Book",
		"/operations/op-1/changes":            "open-1",
		"/operations/op-1/undo/preflight":     "open-1",
		"/operations/op-1/class-lists/filled": "open-1",
	} {
		theirs, owners := get(audience.Clean, path), get(audience.Everything, path)
		require.Contains(t, theirs, shown, path)
		require.Contains(t, owners, shown, path)
		says := false
		for _, s := range hiddenSays {
			require.NotContains(t, theirs, s, path)
			says = says || strings.Contains(owners, s)
		}
		require.True(t, says, "the owner's %s names the hidden book", path)
	}
}
