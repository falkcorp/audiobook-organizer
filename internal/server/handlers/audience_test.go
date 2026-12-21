// file: internal/server/handlers/audience_test.go
// guid: f9aff3fb-5bfa-4d92-9a59-d508ce81a221

package handlers_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/audience"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// audienceStore is the field-scoped modifier plus the per-user preferences.
type audienceStore struct {
	mu    sync.Mutex
	books map[string]*database.Book
	prefs map[string]string
}

func (s *audienceStore) ModifyBookPreservingUpdatedAt(id string, fn func(*database.Book) error) (*database.Book, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.books[id]
	if !ok {
		return nil, nil
	}
	cp := *b
	if err := fn(&cp); err != nil {
		return nil, err
	}
	s.books[id] = &cp
	out := cp
	return &out, nil
}

func (s *audienceStore) GetUserPreferenceForUser(userID, key string) (*database.UserPreferenceKV, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.prefs[userID+"/"+key]
	if !ok {
		return nil, nil
	}
	return &database.UserPreferenceKV{UserID: userID, Key: key, Value: v}, nil
}

func (s *audienceStore) SetUserPreferenceForUser(userID, key, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prefs[userID+"/"+key] = value
	return nil
}

func audienceRouter(t *testing.T, s *audienceStore) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	h := handlers.NewAudienceHandler(s)
	require.NotNil(t, h)
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("auth_user", &database.User{ID: "u1"}) })
	r.POST("/audiobooks/audience", h.SetBookAudience)
	r.GET("/content-preferences", h.GetContentPreferences)
	r.PUT("/content-preferences", h.PutContentPreferences)
	r.GET("/content-permissions", h.GetContentPermissions)
	r.PUT("/content-permissions/:user_id", h.PutContentPermissions)
	return r
}

func doJSON(t *testing.T, r http.Handler, method, path string, body any) (int, map[string]any) {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		require.NoError(t, json.NewEncoder(&buf).Encode(body))
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	out := map[string]any{}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	// Success bodies are wrapped: {"data": ...}.
	if data, ok := out["data"].(map[string]any); ok {
		return w.Code, data
	}
	return w.Code, out
}

func TestSetBookAudience_HidesMarksAndResets(t *testing.T) {
	s := &audienceStore{books: map[string]*database.Book{
		"b1": {ID: "b1"}, "b2": {ID: "b2"},
	}, prefs: map[string]string{}}
	r := audienceRouter(t, s)

	code, body := doJSON(t, r, http.MethodPost, "/audiobooks/audience", map[string]any{
		"book_ids": []string{"b1", "b2", "b1", "nope"}, "hidden_from_others": true, "explicit": true,
	})
	require.Equal(t, http.StatusOK, code, body)
	for _, id := range []string{"b1", "b2"} {
		b := s.books[id]
		require.True(t, b.HiddenFromOthers, id)
		require.NotNil(t, b.Explicit, id)
		require.True(t, *b.Explicit, id)
		require.Equal(t, database.ExplicitSetByOwner, b.ExplicitSetBy, "an owner's choice must be marked so a fetch leaves it")
	}
	require.Len(t, body["updated"], 2, "the duplicate id is written once")
	require.Equal(t, []any{"nope"}, body["not_found"])

	// Only the fields present change: un-hiding leaves the explicit flag.
	code, _ = doJSON(t, r, http.MethodPost, "/audiobooks/audience", map[string]any{
		"book_ids": []string{"b1"}, "hidden_from_others": false,
	})
	require.Equal(t, http.StatusOK, code)
	require.False(t, s.books["b1"].HiddenFromOthers)
	require.True(t, *s.books["b1"].Explicit)

	// Reset hands the flag back to the metadata provider.
	code, _ = doJSON(t, r, http.MethodPost, "/audiobooks/audience", map[string]any{
		"book_ids": []string{"b1"}, "reset_explicit": true,
	})
	require.Equal(t, http.StatusOK, code)
	require.Nil(t, s.books["b1"].Explicit)
	require.Empty(t, s.books["b1"].ExplicitSetBy)
}

func TestSetBookAudience_RejectsEmptyAndContradictoryBodies(t *testing.T) {
	s := &audienceStore{books: map[string]*database.Book{"b1": {ID: "b1"}}, prefs: map[string]string{}}
	r := audienceRouter(t, s)
	for name, body := range map[string]any{
		"no change":       map[string]any{"book_ids": []string{"b1"}},
		"no books":        map[string]any{"book_ids": []string{}, "hidden_from_others": true},
		"set and reset":   map[string]any{"book_ids": []string{"b1"}, "explicit": true, "reset_explicit": true},
		"not json object": "x",
	} {
		code, _ := doJSON(t, r, http.MethodPost, "/audiobooks/audience", body)
		require.Equal(t, http.StatusBadRequest, code, name)
	}
	require.False(t, s.books["b1"].HiddenFromOthers)
}

func TestContentPreferences_RoundTrip(t *testing.T) {
	s := &audienceStore{books: map[string]*database.Book{}, prefs: map[string]string{}}
	r := audienceRouter(t, s)

	code, body := doJSON(t, r, http.MethodGet, "/content-preferences", nil)
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, false, body["explicit_allowed"])

	// Owner's rule (2026-12-21): a user cannot allow themselves.
	code, _ = doJSON(t, r, http.MethodPut, "/content-preferences", map[string]any{"show_explicit": true})
	require.Equal(t, http.StatusForbidden, code)
	sees, err := audience.SeesExplicit(s, "u1")
	require.NoError(t, err)
	require.False(t, sees)

	// Once the owner allows it, the user sees explicit books by default...
	code, _ = doJSON(t, r, http.MethodPut, "/content-permissions/u1", map[string]any{"explicit_allowed": true})
	require.Equal(t, http.StatusOK, code)
	sees, err = audience.SeesExplicit(s, "u1")
	require.NoError(t, err)
	require.True(t, sees)
	code, body = doJSON(t, r, http.MethodGet, "/content-permissions?user_ids=u1,u2", nil)
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, map[string]any{"u1": true, "u2": false}, body["explicit_allowed"])

	// ...and can turn them off for themselves, and back on.
	code, _ = doJSON(t, r, http.MethodPut, "/content-preferences", map[string]any{"show_explicit": false})
	require.Equal(t, http.StatusOK, code)
	sees, _ = audience.SeesExplicit(s, "u1")
	require.False(t, sees)
	code, body = doJSON(t, r, http.MethodPut, "/content-preferences", map[string]any{"show_explicit": true})
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, true, body["show_explicit"])
	require.Equal(t, true, body["explicit_allowed"])

	// The owner taking the allow back wins over the user's switch.
	code, _ = doJSON(t, r, http.MethodPut, "/content-permissions/u1", map[string]any{"explicit_allowed": false})
	require.Equal(t, http.StatusOK, code)
	sees, _ = audience.SeesExplicit(s, "u1")
	require.False(t, sees)

	code, _ = doJSON(t, r, http.MethodPut, "/content-preferences", map[string]any{})
	require.Equal(t, http.StatusBadRequest, code, "a body without show_explicit must not be read as false")
}

func TestSetBookAudience_SharesAndUnshares(t *testing.T) {
	s := &audienceStore{books: map[string]*database.Book{
		"b1": {ID: "b1", HiddenFromOthers: true}, "b2": {ID: "b2", SharedWith: []string{"u3"}},
	}, prefs: map[string]string{}}
	r := audienceRouter(t, s)

	code, body := doJSON(t, r, http.MethodPost, "/audiobooks/audience", map[string]any{
		"book_ids": []string{"b1", "b2"}, "share_with": []string{" u2 ", "u1", "u2", ""},
	})
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, []string{"u1", "u2"}, s.books["b1"].SharedWith, "trimmed, de-duplicated and sorted")
	require.Equal(t, []string{"u1", "u2", "u3"}, s.books["b2"].SharedWith, "an existing share is kept")
	require.True(t, s.books["b1"].HiddenFromOthers, "sharing leaves the hidden flag alone")

	code, _ = doJSON(t, r, http.MethodPost, "/audiobooks/audience", map[string]any{
		"book_ids": []string{"b1", "b2"}, "unshare_with": []string{"u1", "u2"},
	})
	require.Equal(t, http.StatusOK, code)
	require.Nil(t, s.books["b1"].SharedWith, "an emptied list is stored as none")
	require.Equal(t, []string{"u3"}, s.books["b2"].SharedWith)

	code, _ = doJSON(t, r, http.MethodPost, "/audiobooks/audience", map[string]any{
		"book_ids": []string{"b1"}, "share_with": []string{"u1"}, "unshare_with": []string{"u1"},
	})
	require.Equal(t, http.StatusBadRequest, code, "a user in both lists is refused")
}
