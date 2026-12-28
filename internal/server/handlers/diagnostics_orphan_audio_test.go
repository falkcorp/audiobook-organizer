// file: internal/server/handlers/diagnostics_orphan_audio_test.go
// guid: 1c9cbfee-0b97-4b0f-aff2-527c5aacfa5b

package handlers_test

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
	"github.com/falkcorp/audiobook-organizer/internal/versionprimary/vptest"
)

// "Orphan" is an AI's guess from titles and paths. A whole book, or a book whose
// audio no file record names, is not trashed on it.
func TestDiagnosticsHandler_ApplySuggestions_DeleteOrphanKeepsRealAudio(t *testing.T) {
	apply := func(t *testing.T, f *vptest.Fixture, id string) string {
		store := diagOpStore{PebbleStore: f.S, op: diagSuggestionOp(`{"id":"s1","action":"delete_orphan","book_ids":["` + id + `"]}`)}
		h := handlers.NewDiagnosticsHandler(store, nil, nil, nil, taskstart.Starter{})
		c, w := newDiagCtx(http.MethodPost, "/diagnostics/apply-suggestions",
			`{"operation_id":"op-1","approved_suggestion_ids":["s1"]}`, nil)
		h.ApplySuggestions(c)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		b, err := f.S.GetBookByID(id)
		require.NoError(t, err)
		require.False(t, b.IsSoftDeleted(), "a book with real audio was trashed as an orphan")
		return w.Body.String()
	}
	t.Run("whole book", func(t *testing.T) {
		f := vptest.New(t)
		id := f.Book(t, vptest.Spec{ID: "novel", NoFile: true})
		require.NoError(t, f.S.CreateBookFile(&database.BookFile{BookID: id, FilePath: filepath.Join(f.Root, "novel.m4b"),
			Duration: database.Secs(32400), FileSize: 500 << 20}))
		require.Contains(t, apply(t, f, id), `"failed":1`)
	})
	t.Run("audio on no record", func(t *testing.T) {
		f := vptest.New(t)
		id := f.Book(t, vptest.Spec{ID: "lost", NoFile: true})
		p := filepath.Join(t.TempDir(), "real.m4b")
		require.NoError(t, os.WriteFile(p, []byte("audio"), 0o644))
		_, err := f.S.ModifyBook(id, func(b *database.Book) error { b.FilePath = p; return nil })
		require.NoError(t, err)
		require.Contains(t, apply(t, f, id), `"failed":1`)
	})
}
