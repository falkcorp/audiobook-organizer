// file: internal/server/edit_actor_test.go
// guid: 76ee6efc-fba8-4c3a-8896-dcae6c3b132e

package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
)

// A book's history names the person behind an edit, a bulk edit, an applied
// match and an undo, and only people who may edit books read the names.
func TestEditHistoryNamesThePerson(t *testing.T) {
	f := newMCPFixture(t)
	editor, viewer := f.as(t, "edna", auth.SeedRoleEditor), f.as(t, "vic", auth.SeedRoleViewer)
	edna, err := f.store.GetUserByUsername("edna")
	require.NoError(t, err)
	_, err = f.store.CreateBook(&database.Book{ID: "hist", Title: "Old Title"})
	require.NoError(t, err)

	do := func(token, method, path, body string) []byte {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		f.srv.router.ServeHTTP(w, req)
		raw, _ := io.ReadAll(w.Body)
		require.Equal(t, http.StatusOK, w.Code, "%s %s: %s", method, path, raw)
		return raw
	}
	do(editor, http.MethodPut, "/api/v1/audiobooks/hist", `{"title":"New Title"}`)
	do(editor, http.MethodPost, "/api/v1/audiobooks/batch", `{"ids":["hist"],"updates":{"publisher":"Press"}}`)
	do(editor, http.MethodPost, "/api/v1/audiobooks/hist/metadata-history/title/undo", "")

	rows, err := f.store.GetBookChangeHistory("hist", 100)
	require.NoError(t, err)
	want := &database.ChangeActor{UserID: edna.ID, Name: "edna"}
	seen := map[string]bool{}
	for _, r := range rows {
		require.Equal(t, want, r.By, "%s %s", r.Field, r.ChangeType)
		seen[r.Field+" "+r.ChangeType] = true
	}
	require.True(t, seen["publisher manual"] && seen["title undo"], "%v", seen)

	history := func(token, path string) (named int) {
		var out struct {
			Data struct {
				Items []database.MetadataChangeRecord
			}
		}
		require.NoError(t, json.Unmarshal(do(token, http.MethodGet, path, ""), &out))
		require.NotEmpty(t, out.Data.Items)
		for _, r := range out.Data.Items {
			if r.By != nil {
				named++
			}
		}
		return named
	}
	require.Equal(t, len(rows), history(editor, "/api/v1/audiobooks/hist/metadata-history"))
	require.Zero(t, history(viewer, "/api/v1/audiobooks/hist/metadata-history"))
	require.Zero(t, history(viewer, "/api/v1/audiobooks/hist/metadata-history/publisher"))

	// An applied match and its undo, and a job's change, which names nobody.
	svc := metafetch.NewService(f.store)
	by := &database.ChangeActor{UserID: edna.ID, Name: "edna", Via: "key:helper"}
	_, err = svc.ApplyMetadataCandidateWithOptions("hist", metafetch.MetadataCandidate{Title: "Match Title", Source: "Audible"}, nil,
		metafetch.ApplyOptions{By: by})
	require.NoError(t, err)
	_, err = svc.UndoLastApply("hist", by)
	require.NoError(t, err)
	after, err := f.store.GetBookByID("hist")
	require.NoError(t, err)
	job := *after
	job.Title = "Job Title"
	_, err = database.RecordBookEditHistory(f.store, after, &job, database.ChangeTypeScan, "scan", time.Now(), nil, nil)
	require.NoError(t, err)
	rows, err = f.store.GetBookChangeHistory("hist", 100)
	require.NoError(t, err)
	byKey := 0
	for _, r := range rows {
		switch {
		case r.ChangeType == database.ChangeTypeScan:
			require.Nil(t, r.By)
		case r.By != nil && r.By.Via == "key:helper":
			byKey++
		}
	}
	require.GreaterOrEqual(t, byKey, 2)
}

// A hand edit can be taken back, although it locked the field: the book and
// its credits read as before, and the lock holds the value put back.
func TestUndoHandEdit(t *testing.T) {
	f := newMCPFixture(t)
	editor := f.as(t, "edna", auth.SeedRoleEditor)
	do := func(method, path string, body any) (int, string) {
		t.Helper()
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		req := httptest.NewRequestWithContext(t.Context(), method, "/api/v1/audiobooks/undo"+path, strings.NewReader(string(raw)))
		req.Header.Set("Authorization", "Bearer "+editor)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		f.srv.router.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}
	edit := func(body map[string]any) {
		t.Helper()
		code, raw := do(http.MethodPut, "", body)
		require.Equal(t, http.StatusOK, code, raw)
	}
	undo := func(field string) int {
		code, _ := do(http.MethodPost, "/metadata-history/"+field+"/undo", nil)
		return code
	}
	names := func() (authors, narrators []string) {
		as, err := f.store.GetBookAuthors("undo")
		require.NoError(t, err)
		for _, a := range as {
			row, err := f.store.GetAuthorByID(a.AuthorID)
			require.NoError(t, err)
			authors = append(authors, row.Name)
		}
		ns, err := f.store.GetBookNarrators("undo")
		require.NoError(t, err)
		for _, n := range ns {
			row, err := f.store.GetNarratorByID(n.NarratorID)
			require.NoError(t, err)
			narrators = append(narrators, row.Name)
		}
		return authors, narrators
	}
	_, err := f.store.CreateBook(&database.Book{ID: "undo", Title: "First Title"})
	require.NoError(t, err)
	edit(map[string]any{"author_name": "Ann Archer & Bob Baker", "narrator": "Nina North", "audiobook_release_year": 2001, "series_name": "First Series", "series_position": "2.5"})
	edit(map[string]any{"title": "Second Title", "author_name": "Cy Cooper", "narrator": "Omar Oak", "audiobook_release_year": 2002,
		"description": "Words", "series_name": "Second Series", "series_position": "3"})

	for _, field := range []string{"title", "author_name", "narrator", "audiobook_release_year", "description", "series", "series_position"} {
		require.Equal(t, http.StatusOK, undo(field), field)
		require.Equal(t, http.StatusConflict, undo(field), "%s twice", field)
	}
	b, err := f.store.GetBookByID("undo")
	require.NoError(t, err)
	require.Equal(t, "First Title", b.Title)
	require.Equal(t, 2001, *b.AudiobookReleaseYear)
	require.True(t, b.Description == nil || *b.Description == "")
	series, err := f.store.GetSeriesByID(*b.SeriesID)
	require.NoError(t, err)
	require.Equal(t, "First Series", series.Name)
	require.Equal(t, 2, *b.SeriesSequence)
	require.Equal(t, "2.5", *b.SeriesPositionRaw)
	_, shown := do(http.MethodGet, "", nil)
	require.Contains(t, shown, `"author_name":"Ann Archer"`)
	require.NotContains(t, shown, "Cy Cooper")
	authors, narrators := names()
	require.Equal(t, []string{"Ann Archer", "Bob Baker"}, authors)
	require.Equal(t, []string{"Nina North"}, narrators)

	locks, err := database.LoadFieldLocks(f.store, "undo")
	require.NoError(t, err)
	require.True(t, locks.Locked(database.FieldKeyTitle))
	require.False(t, locks.Locked(database.FieldKeyDescription), "an empty field is free to be filled")
	states, err := f.store.GetMetadataFieldStates("undo")
	require.NoError(t, err)
	for _, s := range states {
		if s.OverrideValue != nil {
			require.NotContains(t, *s.OverrideValue, "Second", s.Field)
			require.NotEqual(t, "2002", *s.OverrideValue, s.Field)
		}
	}

	// A co-author dropped while the first author stays is an edit too.
	edit(map[string]any{"author_id": *b.AuthorID})
	authors, _ = names()
	require.Equal(t, []string{"Ann Archer"}, authors)
	require.Equal(t, http.StatusOK, undo("author_name"))
	authors, _ = names()
	require.Equal(t, []string{"Ann Archer", "Bob Baker"}, authors)

	// Only the typed part of the number changes.
	edit(map[string]any{"series_position": "2.7"})
	require.Equal(t, http.StatusOK, undo("series_position"))
	b, err = f.store.GetBookByID("undo")
	require.NoError(t, err)
	require.Equal(t, "2.5", *b.SeriesPositionRaw)

	// A field changed since is left alone.
	edit(map[string]any{"title": "Third Title"})
	_, err = f.store.ModifyBook("undo", func(b *database.Book) error { b.Title = "Elsewhere"; return nil })
	require.NoError(t, err)
	require.Equal(t, http.StatusConflict, undo("title"))

	// An old row that does not know the value before it is refused, not read as "it was empty".
	newVal := `"Elsewhere"`
	require.NoError(t, f.store.RecordMetadataChange(&database.MetadataChangeRecord{BookID: "undo", Field: "title", NewValue: &newVal,
		ChangeType: "override", Source: "user_edit", ChangedAt: time.Now()}))
	require.Equal(t, http.StatusConflict, undo("title"))
	b, err = f.store.GetBookByID("undo")
	require.NoError(t, err)
	require.Equal(t, "Elsewhere", b.Title)
}
