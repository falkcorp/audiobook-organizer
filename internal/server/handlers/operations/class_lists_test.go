// file: internal/server/handlers/operations/class_lists_test.go
// guid: 4f1c7a92-0b3e-4d68-8a15-d27e6c9b30f1

package operations_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	dbtest "github.com/falkcorp/audiobook-organizer/internal/books/store/storetest"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers/operations"
	operationsmocks "github.com/falkcorp/audiobook-organizer/internal/server/handlers/operations/mocks"
)

// classListFixture stores two classes under op-1 the way the credits backfill
// does and returns the handler, the rows and the ids it stored.
func classListFixture(t *testing.T) (*operations.Handler, *dbtest.MemOpRows, []string) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rows := dbtest.NewMemOpRows()
	ids := make([]string, 2500)
	for i := range ids {
		ids[i] = fmt.Sprintf("book-%05d", i)
	}
	sum, err := database.SaveClassLists(rows, "op-1", map[string][]string{
		"narrator_fill_from_column": ids,
		"held_itunes":               nil,
	})
	require.NoError(t, err)
	result, err := json.Marshal(map[string]any{"class_lists": sum, "counts": sum.Counts})
	require.NoError(t, err)
	h := operations.New(operationsmocks.NewMockOperationsStore(t), nil, nil, nil).
		WithCoreRuns(fakeCoreRuns{results: map[string]json.RawMessage{"op-1": result}, rows: rows})
	return h, rows, ids
}

func getClassList(t *testing.T, h *operations.Handler, id, class, query string) *httptest.ResponseRecorder {
	t.Helper()
	path := "/operations/" + id + "/class-lists/" + class
	if query != "" {
		path += "?" + query
	}
	return run(http.MethodGet, "/operations/:id/class-lists/:class", path, nil, func(r *gin.Engine) {
		r.GET("/operations/:id/class-lists/:class", h.GetOperationClassList)
	})
}

func decodeClassListPage(t *testing.T, w *httptest.ResponseRecorder) operations.ClassListPage {
	t.Helper()
	var resp struct {
		Data operations.ClassListPage `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp), w.Body.String())
	return resp.Data
}

// A class's ids are served a page at a time from the rows stored beside the
// operation, so every count in the (small) stored result still clicks through.
func TestGetOperationClassList_PagesAClassFromTheStoredRows(t *testing.T) {
	h, _, ids := classListFixture(t)

	w := getClassList(t, h, "op-1", "narrator_fill_from_column", "offset=995&limit=10")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	page := decodeClassListPage(t, w)
	assert.Equal(t, "op-1", page.OperationID)
	assert.Equal(t, "narrator_fill_from_column", page.Class)
	assert.Equal(t, len(ids), page.Total)
	assert.Equal(t, 995, page.Offset)
	assert.Equal(t, 10, page.Limit)
	assert.Equal(t, ids[995:1005], page.IDs, "a page that crosses a stored row boundary")

	// The defaults and the cap.
	page = decodeClassListPage(t, getClassList(t, h, "op-1", "narrator_fill_from_column", ""))
	assert.Equal(t, operations.ClassListDefaultLimit, page.Limit)
	assert.Equal(t, ids[:operations.ClassListDefaultLimit], page.IDs)
	page = decodeClassListPage(t, getClassList(t, h, "op-1", "narrator_fill_from_column", "limit=999999"))
	assert.Equal(t, operations.ClassListMaxLimit, page.Limit)
	assert.True(t, slices.Equal(ids[:operations.ClassListMaxLimit], page.IDs))

	// A class with no ids is an empty page with a total of 0, not a 404.
	w = getClassList(t, h, "op-1", "held_itunes", "")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	page = decodeClassListPage(t, w)
	assert.Equal(t, 0, page.Total)
	assert.Empty(t, page.IDs)
	assert.Contains(t, w.Body.String(), `"ids":[]`)
}

func TestGetOperationClassList_RefusesWhatItCannotServe(t *testing.T) {
	h, rows, _ := classListFixture(t)

	for name, tc := range map[string]struct {
		id, class, query string
		want             int
	}{
		"unknown class":  {"op-1", "no_such_class", "", http.StatusNotFound},
		"negative offs":  {"op-1", "held_itunes", "offset=-1", http.StatusBadRequest},
		"offset text":    {"op-1", "held_itunes", "offset=abc", http.StatusBadRequest},
		"zero limit":     {"op-1", "held_itunes", "limit=0", http.StatusBadRequest},
		"limit text":     {"op-1", "held_itunes", "limit=many", http.StatusBadRequest},
		"unknown op row": {"nope", "held_itunes", "", http.StatusNotFound},
	} {
		w := getClassList(t, h, tc.id, tc.class, tc.query)
		assert.Equal(t, tc.want, w.Code, "%s: %s", name, w.Body.String())
	}

	// The rows were deleted (or only part of them written): 409 with the code
	// that says to run the operation again, never a short page.
	require.NoError(t, database.ClearClassLists(rows, "op-1"))
	w := getClassList(t, h, "op-1", "narrator_fill_from_column", "")
	assert.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), operations.ClassListsNeedRerunCode)
}

// A run that died after writing its rows and before storing its summary leaves
// the rows of a newer attempt under the stored summary of an older one; the
// counts can match. The route answers 409 (run it again), never ids that belong
// to another attempt.
func TestGetOperationClassList_RowsOfAnotherAttemptAreA409(t *testing.T) {
	h, rows, ids := classListFixture(t)
	_, err := database.SaveClassLists(rows, "op-1", map[string][]string{
		"narrator_fill_from_column": slices.Concat([]string{"dick-grayson"}, ids[1:]),
		"held_itunes":               nil,
	})
	require.NoError(t, err)

	w := getClassList(t, h, "op-1", "narrator_fill_from_column", "offset=0&limit=5")
	assert.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), operations.ClassListsNeedRerunCode)
	assert.NotContains(t, w.Body.String(), "dick-grayson")
}

// A result that carries no class_lists summary (the census, which keeps its
// lists inline, or any other operation) has nothing to page.
func TestGetOperationClassList_ResultWithoutASummaryIsNotFound(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := operations.New(operationsmocks.NewMockOperationsStore(t), nil, nil, nil).WithCoreRuns(fakeCoreRuns{results: map[string]json.RawMessage{
		"op-census":  json.RawMessage(`{"classes":[{"key":"x","book_ids":["b1"]}]}`),
		"op-running": nil,
	}})

	assert.Equal(t, http.StatusNotFound, getClassList(t, h, "op-census", "x", "").Code)
	assert.Equal(t, http.StatusNotFound, getClassList(t, h, "op-running", "x", "").Code)
}

// A run on core has no operation row: its summary comes from the run's result
// and its lists from the run's own rows, for a caller who may view the run.
func TestGetOperationClassList_PagesACoreRun(t *testing.T) {
	h, _ := newTestHandler(t)
	rows := dbtest.NewMemOpRows()
	sum, err := database.SaveClassLists(rows, "run-1", map[string][]string{"filled": {"book-a", "book-b", "book-c"}})
	require.NoError(t, err)
	result, err := json.Marshal(map[string]any{"class_lists": sum})
	require.NoError(t, err)
	h.WithCoreRuns(fakeCoreRuns{
		results: map[string]json.RawMessage{"run-1": result},
		refused: map[string]bool{"run-2": true},
		rows:    rows,
	})

	page := decodeClassListPage(t, getClassList(t, h, "run-1", "filled", "offset=1&limit=2"))
	assert.Equal(t, 3, page.Total)
	assert.Equal(t, []string{"book-b", "book-c"}, page.IDs)
	assert.Equal(t, http.StatusForbidden, getClassList(t, h, "run-2", "filled", "").Code)
	assert.Equal(t, http.StatusNotFound, getClassList(t, h, "run-none", "filled", "").Code)
}
