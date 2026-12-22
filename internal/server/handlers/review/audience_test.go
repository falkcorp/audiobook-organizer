// file: internal/server/handlers/review/audience_test.go
// guid: 91eb62c2-4c16-46c5-bebe-f8aa4100f8b4

package reviewhandler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/audience"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

func TestReviewItems_LeaveOutHiddenBooks(t *testing.T) {
	store, err := database.NewPebbleStoreInMemory(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	store.WaitForWarmup()
	for _, b := range []database.Book{{ID: "b-open"}, {ID: "b-hidden", HiddenFromOthers: true}} {
		b.Title, b.FilePath = b.ID, "/lib/"+b.ID
		_, err := store.CreateBook(&b)
		require.NoError(t, err)
	}
	for key, payload := range map[string]string{
		"open":       `{"memberBookIDs":["b-open"]}`,
		"hidden":     `{"memberBookIDs":["b-open","b-hidden"]}`,
		"unreadable": `{"memberBookIDs":`,
	} {
		_, err := store.UpsertReviewItem(database.ReviewItem{Kind: "regroup.multidisc", DedupKey: key, Summary: key, Payload: payload})
		require.NoError(t, err)
	}
	h := New(store, func() bool { return false }, nil)
	get := func(a audience.Audience, fn gin.HandlerFunc) map[string]any {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		req := httptest.NewRequest(http.MethodGet, "/x", nil)
		c.Request = req.WithContext(audience.WithResolver(req.Context(), func() audience.Audience { return a }))
		fn(c)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var body map[string]any
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
		if d, ok := body["data"].(map[string]any); ok {
			return d
		}
		return body
	}
	require.EqualValues(t, 3, get(audience.Everything, h.GetReviewCount)["count"])
	require.Len(t, get(audience.Everything, h.ListReviewItems)["items"], 3)

	count := get(audience.Clean, h.GetReviewCount)
	require.EqualValues(t, 1, count["count"])
	require.EqualValues(t, 1, count["by_kind"].(map[string]any)["regroup.multidisc"])
	list := get(audience.Clean, h.ListReviewItems)
	require.Len(t, list["items"], 1)
	require.Equal(t, "open", list["items"].([]any)[0].(map[string]any)["summary"])
}
