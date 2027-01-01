// file: internal/server/library_held_test.go
// guid: 07c86714-0d85-4793-ad96-5b069b70a6d2

package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/stretchr/testify/require"
)

func TestHeldImports_ListDismissAndCount(t *testing.T) {
	f := newHiddenSweep(t)
	ask := func(method, path string) (int, map[string]any) {
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Authorization", "Bearer "+f.admin)
		w := httptest.NewRecorder()
		f.srv.router.ServeHTTP(w, req)
		var body map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		return w.Code, body
	}
	now := time.Now().UTC()
	put := func(h database.HeldImport) {
		h.LastTried = now
		require.NoError(t, f.store.PutHeldImport(t.Context(), h))
	}
	book, err := f.store.CreateBook(&database.Book{Title: "Held Tale", FilePath: "/lib/in/held.m4b"})
	require.NoError(t, err)
	put(database.HeldImport{BookID: book.ID, Notes: []database.HeldNote{{Kind: database.HeldAudioCheck, Reason: "no duration is known", Books: []string{book.ID}}}})
	put(database.HeldImport{BookID: sweepOpen, Notes: []database.HeldNote{{Kind: database.HeldAudioCheck, Reason: "placed since"}}})
	put(database.HeldImport{Folder: "/lib/in/coming", Notes: []database.HeldNote{{Kind: database.HeldDownloading}}})

	matched, err := f.store.CreateBook(&database.Book{Title: "Matched Since", FilePath: "/lib/in/matched.m4b", MetadataReviewStatus: new("matched")})
	require.NoError(t, err)
	put(database.HeldImport{BookID: matched.ID, Notes: []database.HeldNote{{Kind: database.HeldNeedsMetadata, Books: []string{matched.ID}}}})

	code, body := ask(http.MethodGet, "/api/v1/library/held?limit=1")
	require.Equal(t, http.StatusOK, code)
	require.EqualValues(t, 4, body["total"], "three seeded folders and the book; not the placed book, not the download")
	require.EqualValues(t, 1, body["waiting"])
	first := body["items"].([]any)[0].(map[string]any)
	require.Len(t, body["items"], 1)
	require.Equal(t, "Held Tale", first["title"])
	require.Equal(t, 4, f.srv.countQueueHeld(t.Context()).Actionable)

	id := first["id"].(string)
	code, _ = ask(http.MethodPost, "/api/v1/library/held/"+id+"/dismiss")
	require.Equal(t, http.StatusNoContent, code)
	require.Equal(t, 3, f.srv.countQueueHeld(t.Context()).Actionable)
	code, _ = ask(http.MethodPost, "/api/v1/library/held/book:none/dismiss")
	require.Equal(t, http.StatusNotFound, code)

	// The same again stays dismissed, another reason brings it back.
	now = now.Add(time.Hour)
	put(database.HeldImport{BookID: book.ID, Notes: []database.HeldNote{{Kind: database.HeldAudioCheck, Reason: "no duration is known", Books: []string{book.ID}}}})
	require.Equal(t, 3, f.srv.countQueueHeld(t.Context()).Actionable)
	put(database.HeldImport{BookID: book.ID, Notes: []database.HeldNote{{Kind: database.HeldAudioCheck, Reason: "part of the audio is missing", Books: []string{book.ID}}}})
	require.Equal(t, 4, f.srv.countQueueHeld(t.Context()).Actionable)

	code, body = ask(http.MethodGet, "/api/v1/library/held?show=waiting")
	require.Equal(t, http.StatusOK, code)
	require.Len(t, body["items"], 1)
	code, _ = ask(http.MethodGet, "/api/v1/library/held?show=all")
	require.Equal(t, http.StatusBadRequest, code)
}
