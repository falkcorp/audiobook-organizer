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
	"github.com/falkcorp/audiobook-organizer/internal/fileops"
	audiobookshandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/audiobooks"
	audiobooksmocks "github.com/falkcorp/audiobook-organizer/internal/server/handlers/audiobooks/mocks"
)

// Correcting only the path of a book with two authors must not touch the audio
// file: nothing that belongs in a tag was edited. An edit of a tagged field
// still writes the joined authors.
func TestUpdateAudiobook_PathOnlyEditWritesNoTags(t *testing.T) {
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
	var links []database.BookAuthor
	for i, name := range []string{"Rachael Sommers", "Someone Else"} {
		a, err := store.CreateAuthor(name)
		if err != nil {
			t.Fatal(err)
		}
		links = append(links, database.BookAuthor{BookID: book.ID, AuthorID: a.ID, Position: i})
	}
	if err := store.SetBookAuthors(book.ID, links); err != nil {
		t.Fatal(err)
	}

	var writes []map[string]any
	defer audiobookshandler.SwapWriteMetadataBack(func(_ context.Context, _ string, md map[string]any, _ fileops.OperationConfig) error {
		writes = append(writes, md)
		return nil
	})()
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

	writes = nil
	put(map[string]any{"title": "Perfect Match", "file_path": file})
	if len(writes) != 1 || writes[0]["artist"] != "Rachael Sommers, Someone Else" {
		t.Errorf("a title edit must still write the authors: %v", writes)
	}
}
