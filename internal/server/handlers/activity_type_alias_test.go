// file: internal/server/handlers/activity_type_alias_test.go
// guid: 2c7e9b53-8a14-4f6d-b3e0-5d91a7c4e826

package handlers_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"

	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
	handlersmocks "github.com/falkcorp/audiobook-organizer/internal/server/handlers/mocks"
)

// filterCapture records the filter ListActivity hands the store.
type filterCapture struct {
	*handlersmocks.MockActivityService
	got database.ActivityFilter
}

func (f *filterCapture) QueryWithPartial(_ context.Context, filter database.ActivityFilter) (database.ActivityQueryResult, error) {
	f.got = filter
	return database.ActivityQueryResult{}, nil
}

// TestListActivity_TypeFilterIsAliasAware: a job's activity rows carry the name it
// ran under, so a job's history is split across its kind and the def IDs it had
// before jobs moved to core. ?type= by any spelling must ask the store for all of
// them; a type that names no job is passed through literally.
func TestListActivity_TypeFilterIsAliasAware(t *testing.T) {
	gin.SetMode(gin.TestMode)

	former := []string{"library.optimize", "maintenance.library-optimize"}
	cases := []struct {
		name, query string
		wantType    string
		wantAliases []string
	}{
		{"former ID", "library.optimize", "books.maintenance.library-optimize", former},
		{"canonical ID", "books.maintenance.library-optimize", "books.maintenance.library-optimize", former},
		{"not an op", "daily_digest", "daily_digest", nil},
		{"absent", "", "", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := &filterCapture{MockActivityService: handlersmocks.NewMockActivityService(t)}
			h := handlers.NewActivityHandler(svc, nil)
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/activity?type="+tc.query, nil)
			h.ListActivity(c)

			require.Equal(t, http.StatusOK, w.Code)
			assert.Equal(t, tc.wantType, svc.got.Type)
			assert.Equal(t, tc.wantAliases, svc.got.TypeAliases)
		})
	}

}

// TestListActivity_DefTagFilterIsAliasAware: ?tags=def:<name> by any spelling of a
// job must ask the store for one AND term that every spelling satisfies. Other
// tags and unknown names stay literal.
func TestListActivity_DefTagFilterIsAliasAware(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const canonical = "def:books.maintenance.library-optimize"
	aliased := map[string][]string{canonical: {"def:library.optimize", "def:maintenance.library-optimize"}}

	cases := []struct {
		name, tags  string
		wantTags    []string
		wantAliases map[string][]string
	}{
		{"former ID", "def:library.optimize", []string{canonical}, aliased},
		{"canonical ID", canonical, []string{canonical}, aliased},
		{"with another tag", "failed, def:books.maintenance.library-optimize", []string{"failed", canonical}, aliased},
		{"both spellings", "def:library.optimize,def:books.maintenance.library-optimize", []string{canonical}, aliased},
		{"unknown def", "def:nope", []string{"def:nope"}, nil},
		{"empty def", "def:", []string{"def:"}, nil},
		{"not a def tag", "library.optimize", []string{"library.optimize"}, nil},
		{"absent", "", nil, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := &filterCapture{MockActivityService: handlersmocks.NewMockActivityService(t)}
			h := handlers.NewActivityHandler(svc, nil)
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/activity?tags="+url.QueryEscape(tc.tags), nil)
			h.ListActivity(c)

			require.Equal(t, http.StatusOK, w.Code)
			assert.Equal(t, tc.wantTags, svc.got.Tags)
			assert.Equal(t, tc.wantAliases, svc.got.TagAliases)
		})
	}

}

// TestListActivity_DefExcludeTagFilterIsAliasAware: ?exclude_tags=def:<id> by
// EITHER spelling hides the op's rows under both, resolved exactly as ?tags=
// is; other excluded tags stay literal.
func TestListActivity_DefExcludeTagFilterIsAliasAware(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const canonical = "def:books.maintenance.library-optimize"
	aliased := map[string][]string{canonical: {"def:library.optimize", "def:maintenance.library-optimize"}}

	cases := []struct {
		name, exclude string
		wantTags      []string
		wantAliases   map[string][]string
	}{
		{"former ID", "def:library.optimize", []string{canonical}, aliased},
		{"canonical ID", canonical, []string{canonical}, aliased},
		{"with another tag", "noisy, def:books.maintenance.library-optimize", []string{"noisy", canonical}, aliased},
		{"both spellings", "def:library.optimize,def:books.maintenance.library-optimize", []string{canonical}, aliased},
		{"unknown def", "def:nope", []string{"def:nope"}, nil},
		{"not a def tag", "library.optimize", []string{"library.optimize"}, nil},
		{"absent", "", nil, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := &filterCapture{MockActivityService: handlersmocks.NewMockActivityService(t)}
			h := handlers.NewActivityHandler(svc, nil)
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/activity?exclude_tags="+url.QueryEscape(tc.exclude), nil)
			h.ListActivity(c)

			require.Equal(t, http.StatusOK, w.Code)
			assert.Equal(t, tc.wantTags, svc.got.ExcludeTags)
			assert.Equal(t, tc.wantAliases, svc.got.ExcludeTagAliases)
			assert.Nil(t, svc.got.Tags, "exclude_tags must not leak into the required tags")
		})
	}

}
