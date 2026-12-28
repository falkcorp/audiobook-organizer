// file: internal/server/handlers/metadata_cache_author_test.go
// guid: f3df0dd3-0538-4ce0-ad82-c958b5932c76

package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart"
)

// TestMetadataReview_ShowsTheBooksAuthor: a book row holds its author by id, so
// every list shape must look the name up. A blank one made the card say an apply
// "fills" an author the book already had.
func TestMetadataReview_ShowsTheBooksAuthor(t *testing.T) {
	store, svc := goldenReviewStore(t)
	h := NewMetadataCacheHandler(store, svc, nil, taskstart.Starter{}, nil)
	author, err := store.CreateAuthor("Real Author")
	require.NoError(t, err)
	// Book 3 is applied, so it stays listed; book 0's match was fetched for a
	// book with no author, so giving it one makes the match identity_stale.
	reviewable, unreviewable := goldenBookID(3), goldenBookID(0)
	for _, id := range []string{reviewable, unreviewable} {
		_, err = store.ModifyBook(id, func(b *database.Book) error { b.AuthorID = &author.ID; return nil })
		require.NoError(t, err)
	}
	for query, id := range map[string]string{
		"view=page&limit=500":          reviewable,
		"all=true":                     reviewable,
		"ids=" + reviewable:            reviewable,
		"bucket=unreviewable&all=true": unreviewable,
	} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = asOwner(httptest.NewRequest(http.MethodGet, "/x?"+query, nil))
		h.GetCacheReviewResults(c)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var out struct {
			Data struct {
				Results []struct {
					Book struct {
						ID     string `json:"id"`
						Author string `json:"author"`
						Unread bool   `json:"author_unread"`
					} `json:"book"`
				} `json:"results"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		got := map[string]string{}
		for _, r := range out.Data.Results {
			require.False(t, r.Book.Unread, query)
			got[r.Book.ID] = r.Book.Author
		}
		require.Equal(t, "Real Author", got[id], query)
	}
}
