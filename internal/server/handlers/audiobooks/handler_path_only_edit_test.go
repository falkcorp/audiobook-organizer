// file: internal/server/handlers/audiobooks/handler_path_only_edit_test.go
// guid: da1b7b5c-5415-4f10-abda-f5d0c91b92b9

package audiobookshandler_test

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"

	audiobookspkg "github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/cache"
	audiobookshandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/audiobooks"
	audiobooksmocks "github.com/falkcorp/audiobook-organizer/internal/server/handlers/audiobooks/mocks"
)

// Correcting only the path of a book must not touch its audio files: nothing
// that belongs in a tag was edited. Nor does a save that changes nothing. An
// edit of any field a tag holds writes them, once, whichever field it is.
func TestUpdateAudiobook_WritesFilesOnlyWhenATagChanged(t *testing.T) {
	store, err := database.NewPebbleStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	roots.AddImportRootForTest(t, dir, "Import")
	file := filepath.Join(dir, "A Perfect Match.mp3")
	if err := os.WriteFile(file, []byte("audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	book, err := store.CreateBook(&database.Book{Title: "A Perfect Match", FilePath: dir})
	if err != nil {
		t.Fatal(err)
	}
	var writes []string
	svc := audiobooksmocks.NewMockAudiobookService(t)
	svc.EXPECT().InvalidateListCache().Return()
	h := audiobookshandler.New(
		store, svc, audiobookspkg.NewAudiobookUpdateService(store),
		nil, nil, nil, nil,
		cache.New[gin.H]("l", 0), cache.New[gin.H]("f", 0),
		cache.New[*audiobookspkg.AuthorWithCountListResponse]("a", 0),
		cache.New[*audiobookspkg.SeriesWithCountsResponse]("s", 0),
		nil, nil,
		func(string) bool { return false },
		func(b *database.Book) any { return b },
		nil, nil,
		nil,
	)
	h.SetEditWriteBack(func(_ context.Context, id string) error {
		writes = append(writes, id)
		return nil
	})
	put := func(payload map[string]any) {
		t.Helper()
		c, w := newCtx("PUT", "/audiobooks/"+book.ID, payload, p("id", book.ID))
		h.UpdateAudiobook(c)
		if w.Code != http.StatusOK {
			t.Fatalf("want 200, got %d (%s)", w.Code, w.Body.String())
		}
	}

	put(map[string]any{"file_path": file})
	if len(writes) != 0 {
		t.Errorf("a path-only edit wrote tags: %v", writes)
	}
	row, err := store.GetBookByID(book.ID)
	if err != nil {
		t.Fatal(err)
	}
	if row.FilePath != file {
		t.Errorf("path = %q, want %q", row.FilePath, file)
	}

	for _, tc := range []struct {
		name    string
		payload map[string]any
		want    int
	}{
		{"title", map[string]any{"title": "Perfect Match", "file_path": file}, 1},
		{"the same title again", map[string]any{"title": "Perfect Match"}, 0},
		{"description", map[string]any{"description": "Two rivals."}, 1},
		{"language", map[string]any{"language": "en"}, 1},
		{"series", map[string]any{"series_name": "Perfect Match"}, 1},
		{"publisher", map[string]any{"publisher": "Bold Strokes"}, 1},
		{"narrator", map[string]any{"narrator": "Some Reader"}, 1},
		{"author", map[string]any{"author_name": "Some Author"}, 1},
	} {
		writes = nil
		put(tc.payload)
		if len(writes) != tc.want {
			t.Errorf("%s: %d file write-backs, want %d", tc.name, len(writes), tc.want)
		}
	}
}
