// file: internal/server/mcp_edits_test.go
// guid: e6b885e4-8129-4ffd-ba8b-681c5be87dc7

package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
)

// allowEdits turns the "Edit book details" switch on, which nobody starts with.
func (f *mcpFixture) allowEdits(t *testing.T, token string) {
	t.Helper()
	code, _ := f.access(t, token, http.MethodPut, "/api/v1/me/ai-access", `{"groups":{"edits":true}}`)
	require.Equal(t, http.StatusOK, code)
}

type mcpChange struct{ Field, Old, New string }

type mcpPreview struct {
	ID      string `json:"preview_id"`
	Title   string
	Changes []mcpChange
	Creates []string
	Locked  []string
	Skipped []string `json:"skipped_locked"`
}

type mcpDone struct {
	Title   string
	Changes []mcpChange
	Note    string
}

func newField(cs []mcpChange, field string) string {
	for _, c := range cs {
		if c.Field == field {
			return c.New
		}
	}
	return "(not changed)"
}

func editArgs(id string, changes map[string]any) map[string]any {
	return map[string]any{"book": map[string]any{"id": id}, "changes": changes}
}

func editFixture(t *testing.T) (f *mcpFixture, edna string) {
	t.Helper()
	f = newMCPFixture(t)
	edna = f.as(t, "edna", auth.SeedRoleEditor)
	f.allowEdits(t, edna)
	_, err := f.store.CreateBook(&database.Book{ID: "ed", Title: "First Title"})
	require.NoError(t, err)
	return f, edna
}

func (f *mcpFixture) put(t *testing.T, token, id string, body map[string]any) {
	t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/api/v1/audiobooks/"+id, strings.NewReader(string(raw)))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	f.srv.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
}

// What is saved is what the preview showed, field by field, and undo takes it
// back to what was there.
func TestMCP_EditIsWhatThePreviewSaid(t *testing.T) {
	f, edna := editFixture(t)
	steps := []struct {
		name    string
		changes map[string]any
		creates []string
	}{
		{"everything", map[string]any{"title": "Second Title", "authors": []string{"Ann Archer", "Bob Baker"}, "narrators": []string{"Nina North", "Omar Oak"},
			"series": "First Series", "number_in_series": "2.5", "year": 2001, "language": "en", "genre": "Fantasy", "publisher": "Press",
			"description": strings.Repeat("Words. ", 500), "isbn": "978-0-306-40615-7", "asin": "b00abcdefg"}, []string{"author Ann Archer", "author Bob Baker", "series First Series"}},
		{"title only", map[string]any{"title": "Third Title"}, nil},
		{"drop the co-author", map[string]any{"authors": []string{"ann archer"}}, nil},
		{"swap authors", map[string]any{"authors": []string{"Bob Baker", "Ann Archer"}}, nil},
		{"one narrator", map[string]any{"narrators": []string{"Omar Oak"}}, nil},
		{"number", map[string]any{"number_in_series": "3"}, nil},
		{"other series", map[string]any{"series": "Second Series"}, []string{"series Second Series"}},
		{"back with a number", map[string]any{"series": "First Series", "number_in_series": "4"}, []string{"series First Series"}}, // that one was Ann's
		{"clear", map[string]any{"series": "", "year": 0, "genre": "", "publisher": "", "description": "", "isbn": "", "asin": "", "narrators": []string{}}, nil},
	}
	for _, s := range steps {
		p := toolAnswer[mcpPreview](t, f, edna, "preview_book_edit", editArgs("ed", s.changes))
		require.Equal(t, s.creates, p.Creates, s.name)
		done := toolAnswer[mcpDone](t, f, edna, "apply_book_edit", map[string]any{"preview_id": p.ID})
		require.Equal(t, p.Changes, done.Changes, s.name)
		require.NotContains(t, done.Note, "differently", s.name)
	}
	b, err := f.store.GetBookByID("ed")
	require.NoError(t, err)
	require.Equal(t, "Third Title", b.Title)
	authors, err := f.store.GetBookAuthors("ed")
	require.NoError(t, err)
	require.Len(t, authors, 2, "a cleared field leaves the authors alone")

	undone := toolAnswer[mcpDone](t, f, edna, "undo_book_edit", map[string]any{"book": map[string]any{"id": "ed"},
		"fields": []string{"number_in_series", "series", "year", "genre", "narrators", "asin", "title"}})
	require.Equal(t, "Second Title", undone.Title, undone.Note)
	for field, want := range map[string]string{"series": "First Series", "number_in_series": "4", "year": "2001", "genre": "Fantasy", "narrators": "Omar Oak", "asin": "B00ABCDEFG"} {
		require.Equal(t, want, newField(undone.Changes, field), "%s: %s", field, undone.Note)
	}
	text, refused := f.tool(t, edna, "undo_book_edit", map[string]any{"book": map[string]any{"id": "ed"}, "fields": []string{"title"}})
	require.True(t, refused, text)

	// Every row names the person and the app's session.
	rows, err := f.store.GetBookChangeHistory("ed", 1000)
	require.NoError(t, err)
	require.NotEmpty(t, rows)
	for _, r := range rows {
		require.NotNil(t, r.By, r.Field)
		require.Equal(t, "edna", r.By.Name)
		require.NotEmpty(t, r.By.Via, r.Field)
	}
	history, _ := f.tool(t, edna, "book_history", map[string]any{"book": map[string]any{"id": "ed"}, "limit": 100})
	require.Contains(t, history, `"by":"edna"`)
	require.Contains(t, history, `"kind":"undo"`)
	require.Contains(t, history, `"new":"3","old":"2.5"`)

	// The profile page lists them, for this person only.
	list := func(token string) string {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/me/ai-edits", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		f.srv.router.ServeHTTP(w, req)
		raw, _ := io.ReadAll(w.Body)
		require.Equal(t, http.StatusOK, w.Code, string(raw))
		return string(raw)
	}
	mine := list(edna)
	require.Equal(t, len(steps)+1, strings.Count(mine, `"book_id":"ed"`), mine)
	require.Contains(t, mine, "Took back a change of title")
	require.NotContains(t, list(f.member), `"book_id"`)
}

func TestMCP_EditRefusals(t *testing.T) {
	f, edna := editFixture(t)
	f.put(t, edna, "ed", map[string]any{"author_name": "Ann Archer & Bob Baker"})
	for name, changes := range map[string]map[string]any{
		"a path": {"file_path": "/etc/passwd"}, "a cover": {"cover_url": "x"}, "nothing": {}, "the same": {"title": "First Title"}, "no title": {"title": " "},
		"no author": {"authors": []string{}}, "two in one": {"authors": []string{"Ann Archer & Bob Baker"}}, "no name": {"authors": []string{"12345"}},
		"a number without a series": {"number_in_series": "2"}, "a word for a number": {"series": "S", "number_in_series": "two"},
		"an odd year": {"year": 12}, "a short isbn": {"isbn": "123"}, "a short asin": {"asin": "B0"},
	} {
		text, refused := f.tool(t, edna, "preview_book_edit", editArgs("ed", changes))
		require.True(t, refused, "%s: %s", name, text)
	}

	preview := func(title string) string {
		return toolAnswer[mcpPreview](t, f, edna, "preview_book_edit", editArgs("ed", map[string]any{"title": title})).ID
	}
	apply := func(token, id string) (string, bool) {
		return f.tool(t, token, "apply_book_edit", map[string]any{"preview_id": id})
	}

	// Another person cannot use it, and it works once.
	other := f.as(t, "ollie", auth.SeedRoleEditor)
	f.allowEdits(t, other)
	id := preview("Second Title")
	text, refused := apply(other, id)
	require.True(t, refused, text)
	text, refused = apply(edna, id)
	require.False(t, refused, text)
	text, refused = apply(edna, id)
	require.True(t, refused, text)

	// A book someone changed since is left alone, and the answer says what changed.
	id = preview("Third Title")
	f.put(t, other, "ed", map[string]any{"publisher": "Other Press"})
	text, refused = apply(edna, id)
	require.True(t, refused, text)
	require.Contains(t, text, "Other Press")
	b, err := f.store.GetBookByID("ed")
	require.NoError(t, err)
	require.Equal(t, "Second Title", b.Title)

	// The switch counts at the moment of saving.
	id = preview("Third Title")
	code, _ := f.access(t, edna, http.MethodPut, "/api/v1/me/ai-access", `{"groups":{"edits":false}}`)
	require.Equal(t, http.StatusOK, code)
	text, refused = apply(edna, id)
	require.True(t, refused, text)
}

func TestMCP_MetadataMatch(t *testing.T) {
	f, edna := editFixture(t)
	f.srv.metadataFetchService.SetOverrideSources([]metadata.MetadataSource{&mockMetadataSource{name: "TestSource",
		searchByTitleFunc: func(string) ([]metadata.BookMetadata, error) {
			return []metadata.BookMetadata{{Title: "First Title", Author: "Ann Archer", Narrator: "Nina North", Publisher: "Match Press", Language: "english",
				Description: "From the record", CoverURL: "https://covers.example.com/1.jpg"}}, nil
		}}})
	f.put(t, edna, "ed", map[string]any{"publisher": "By Hand"})

	var found struct {
		Matches []struct {
			ID     string `json:"match_id"`
			Title  string
			Cannot string `json:"cannot_be_applied"`
		}
	}
	text, refused := f.tool(t, edna, "find_metadata", map[string]any{"book": map[string]any{"id": "ed"}})
	require.False(t, refused, text)
	require.NoError(t, json.Unmarshal([]byte(text), &found))
	require.NotEmpty(t, found.Matches, text)
	require.Empty(t, found.Matches[0].Cannot)

	p := toolAnswer[mcpPreview](t, f, edna, "preview_metadata_match", map[string]any{"match_id": found.Matches[0].ID})
	require.Equal(t, "Ann Archer", newField(p.Changes, "authors"))
	require.Contains(t, p.Skipped, "publisher")
	done := toolAnswer[mcpDone](t, f, edna, "apply_book_edit", map[string]any{"preview_id": p.ID})
	require.Equal(t, p.Changes, done.Changes)
	b, err := f.store.GetBookByID("ed")
	require.NoError(t, err)
	require.Equal(t, "By Hand", *b.Publisher)
	require.Nil(t, b.CoverURL)

	back := toolAnswer[mcpDone](t, f, edna, "undo_book_edit", map[string]any{"book": map[string]any{"id": "ed"}, "last_match": true})
	require.Len(t, back.Changes, len(done.Changes), back.Note)
	text, refused = f.tool(t, edna, "undo_book_edit", map[string]any{"book": map[string]any{"id": "ed"}, "last_match": true})
	require.True(t, refused, text)

	// Another person cannot use what this one found.
	other := f.as(t, "ollie", auth.SeedRoleEditor)
	f.allowEdits(t, other)
	text, refused = f.tool(t, other, "preview_metadata_match", map[string]any{"match_id": found.Matches[0].ID})
	require.True(t, refused, text)
	for range 9 {
		_, _ = f.tool(t, edna, "find_metadata", map[string]any{"book": map[string]any{"id": "ed"}})
	}
	text, refused = f.tool(t, edna, "find_metadata", map[string]any{"book": map[string]any{"id": "ed"}})
	require.True(t, refused, text)
	require.Contains(t, text, "10 searches")
}
