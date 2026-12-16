// file: internal/server/audience_middleware_test.go
// guid: d260e067-0de4-4b68-9ff7-3566fff861d6

package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/audience"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
)

type fakeBookReader map[string]*database.Book

func (f fakeBookReader) GetBookByID(id string) (*database.Book, error) { return f[id], nil }

// TestAudienceMiddleware_HidesSingleBookRoutes: every route under a book id
// answers 404 for a book the caller's audience may not see, the owner sees
// every book, and the audience reaches the handler through the context.
func TestAudienceMiddleware_HidesSingleBookRoutes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	yes := true
	books := fakeBookReader{
		"plain":    {ID: "plain"},
		"hidden":   {ID: "hidden", HiddenFromOthers: true},
		"explicit": {ID: "explicit", Explicit: &yes},
	}
	cases := []struct {
		aud  audience.Audience
		id   string
		want int
	}{
		{audience.Clean, "plain", http.StatusOK},
		{audience.Clean, "hidden", http.StatusNotFound},
		{audience.Clean, "explicit", http.StatusNotFound},
		{audience.Explicit, "explicit", http.StatusOK},
		{audience.Explicit, "hidden", http.StatusNotFound},
		{audience.Everything, "hidden", http.StatusOK},
		{audience.Everything, "explicit", http.StatusOK},
		{audience.Clean, "missing", http.StatusOK}, // the handler answers a missing book itself
	}
	for _, tc := range cases {
		r := gin.New()
		aud := tc.aud
		r.Use(newAudienceMiddleware(func(*gin.Context) audience.Audience { return aud }, books))
		var seen audience.Audience
		h := func(c *gin.Context) { seen = audience.FromContext(c.Request.Context()); c.Status(http.StatusOK) }
		r.GET("/api/v1/audiobooks/:id", h)
		r.GET("/api/v1/audiobooks/:id/files", h)
		r.GET("/api/v1/books/:id/state", h)
		for _, path := range []string{"/api/v1/audiobooks/" + tc.id, "/api/v1/audiobooks/" + tc.id + "/files", "/api/v1/books/" + tc.id + "/state"} {
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
			assert.Equal(t, tc.want, w.Code, "%s as %s", path, aud)
			if w.Code == http.StatusOK {
				assert.Equal(t, aud, seen, "%s: audience on the context", path)
			}
		}
	}
}

func TestAudienceMiddleware_NonBookRoutesPass(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(newAudienceMiddleware(func(*gin.Context) audience.Audience { return audience.Clean }, nil))
	r.GET("/api/v1/authors/:id", func(c *gin.Context) { c.Status(http.StatusOK) })
	r.GET("/api/v1/audiobooks/:id", func(c *gin.Context) { c.Status(http.StatusOK) })
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/authors/7", nil))
	assert.Equal(t, http.StatusOK, w.Code, "an author id is not a book id")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/audiobooks/any", nil))
	assert.Equal(t, http.StatusNotFound, w.Code, "no book reader: fail closed for non-owners")
}
