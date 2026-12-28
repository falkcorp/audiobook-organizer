// file: internal/books/writer/metafetchgate/chapters_test.go
// guid: 562b58fc-f616-46cb-b3e7-4a8b626479e7

package metafetchgate_test

import (
	"testing"

	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/writer"
	"github.com/falkcorp/audiobook-organizer/internal/books/writer/metafetchgate"
	"github.com/falkcorp/audiobook-organizer/internal/books/writer/writertest"
	"github.com/falkcorp/audiobook-organizer/internal/chaptersource"
)

// The organizer copies a book's chapters onto the library copy a gated run
// makes: the save goes through the gate, and a run that did not declare chapters
// is refused it.
func TestSaveChaptersForBook_IsGated(t *testing.T) {
	db, err := database.NewPebbleStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	b, err := db.CreateBook(&database.Book{Title: "Copy", FilePath: "/library/copy.m4b"})
	require.NoError(t, err)
	rows, err := metafetchgate.Rows()
	require.NoError(t, err)
	books := []entity.Ref{tasks.Res(writer.Module, string(bookres.Books))}
	chapters := []database.Chapter{{Title: "One", EndSec: 10, Source: chaptersource.Embedded}, {Title: "Two", StartSec: 10, EndSec: 20, Source: chaptersource.Embedded}}

	refused := metafetchgate.Wrap(t.Context(), db, writer.New(writertest.ForSet("books.none", nil, tasks.ModeLive), rows))
	require.ErrorIs(t, refused.SaveChaptersForBook(b.ID, chapters), tasks.ErrOutsideEffects)
	got, err := refused.GetChaptersForBook(b.ID)
	require.NoError(t, err)
	require.Empty(t, got)

	allowed := metafetchgate.Wrap(t.Context(), db, writer.New(writertest.ForSet("books.copy", books, tasks.ModeLive), rows))
	require.NoError(t, allowed.SaveChaptersForBook(b.ID, chapters))
	got, err = allowed.GetChaptersForBook(b.ID)
	require.NoError(t, err)
	require.Len(t, got, 2)
	require.Equal(t, "Two", got[1].Title)
}
