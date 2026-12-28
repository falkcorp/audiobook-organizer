// file: internal/server/handlers/metadata_cache_audience_test.go
// guid: 5948b0de-b11d-485a-bf65-8935f705c30d

package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/audience"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart"
)

// TestMetadataReview_LeavesOutHiddenBooks: every shape of the match list, its
// counts and its id lists leave out a book the caller may not see, and the
// owner's lists, served from their own cache, keep it.
func TestMetadataReview_LeavesOutHiddenBooks(t *testing.T) {
	store, svc := goldenReviewStore(t)
	h := NewMetadataCacheHandler(store, svc, nil, taskstart.Starter{}, nil)
	hidden, isHidden := goldenBookID(0), false

	get := func(a audience.Audience, fn gin.HandlerFunc, method, query, body string) map[string]any {
		t.Helper()
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = asAudience(httptest.NewRequest(method, "/x?"+query, strings.NewReader(body)), a)
		fn(c)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		if isHidden && a != audience.Everything && method == http.MethodGet {
			require.NotContains(t, w.Body.String(), hidden, query)
		}
		var out struct {
			Data map[string]any `json:"data"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		return out.Data
	}
	review := func(a audience.Audience, query string) map[string]any {
		return get(a, h.GetCacheReviewResults, http.MethodGet, query, "")
	}

	before := review(audience.Everything, "view=page&limit=500")
	require.Equal(t, before["total_count"], review(audience.Clean, "view=page&limit=500")["total_count"], "nothing is hidden yet")

	_, err := store.ModifyBook(hidden, func(b *database.Book) error { b.HiddenFromOthers = true; return nil })
	require.NoError(t, err)

	isHidden = true
	page := review(audience.Clean, "view=page&limit=500")
	require.EqualValues(t, before["total_count"].(float64)-1, page["total_count"])
	require.EqualValues(t, before["facets"].(map[string]any)["total"].(float64)-1, page["facets"].(map[string]any)["total"])
	require.EqualValues(t, page["total_count"], review(audience.Clean, "view=page&ids=all&pins=true")["total"])
	review(audience.Clean, "all=true")
	require.Empty(t, review(audience.Clean, "ids="+hidden)["results"])

	sel := get(audience.Clean, h.ReviewSelectionCheck, http.MethodPost, "", `{"ids":["`+hidden+`"]}`)
	require.Empty(t, sel["matching"])
	require.Equal(t, []any{hidden}, sel["unknown"], "answered as a book that is not in the list at all")

	cached := get(audience.Clean, h.ListCachedCandidates, http.MethodGet, "", "")
	require.EqualValues(t, get(audience.Everything, h.ListCachedCandidates, http.MethodGet, "", "")["total"].(float64)-1, cached["total"])

	require.Equal(t, before["total_count"], review(audience.Everything, "view=page&limit=500")["total_count"])
	n, err := h.CountActionable(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, review(audience.Everything, "view=page&preset=actionable")["total_count"], n, "the owner's queue counts every book")
}
