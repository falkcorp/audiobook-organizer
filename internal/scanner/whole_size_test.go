// file: internal/scanner/whole_size_test.go
// guid: 5c91ef01-d5be-4d6f-bec1-4c8d6cceb87c

package scanner

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
)

// chapterBookOverTheFloor stores a live book of three chapter files, each under
// the MinBookSizeBytes floor it sets and together over it.
func chapterBookOverTheFloor(t *testing.T, f scanLockFixture, state string) (*database.Book, []string) {
	t.Helper()
	body := strings.Repeat("a", 500)
	var paths []string
	for _, name := range []string{"01.mp3", "02.mp3", "03.mp3"} {
		paths = append(paths, f.file(t, "gotham/court-of-owls/"+name, body+name))
	}
	row, err := f.store.CreateBook(&database.Book{
		Title: "The Court of Owls", FilePath: paths[0], Format: "mp3", LibraryState: new(state),
	})
	require.NoError(t, err)
	for i, p := range paths {
		require.NoError(t, f.store.CreateBookFile(&database.BookFile{BookID: row.ID, FilePath: p, TrackNumber: i + 1}))
	}
	config.SetForTest(func(c *config.Config) { c.MinBookSizeBytes = suspiciousFloor })
	return row, paths
}

func stateAfterScan(t *testing.T, f scanLockFixture, id string, book Book) string {
	t.Helper()
	scanOne(t, book)
	got, err := f.store.GetBookByID(id)
	require.NoError(t, err)
	require.NotNil(t, got)
	return derefString(got.LibraryState)
}

// A scan that was handed one chapter of a book must judge the book, not the
// chapter: Audiobookshelf lists only "organized" books, so marking a whole
// organized book suspicious takes it away from the listeners.
func TestRescan_OneSmallChapterDoesNotMarkTheWholeBookSuspicious(t *testing.T) {
	f := newScanLockFixture(t, "")
	row, paths := chapterBookOverTheFloor(t, f, "organized")

	got := stateAfterScan(t, f, row.ID, Book{FilePath: paths[0], Title: row.Title, Format: ".mp3"})

	require.Equal(t, "organized", got)
}

// A book first seen while only one chapter had arrived is marked suspicious.
// Once its files are over the floor the mark is stale, and nothing else in the
// app would ever take it off.
func TestRescan_BookGrownOverTheFloorLosesTheSuspiciousMark(t *testing.T) {
	f := newScanLockFixture(t, "")
	row, paths := chapterBookOverTheFloor(t, f, "suspicious")

	got := stateAfterScan(t, f, row.ID, Book{FilePath: paths[0], Title: row.Title, Format: ".mp3", SegmentFiles: paths})

	require.Equal(t, LibraryStateImported, got)
}

// A trashed book keeps its label even when the mark would be stale.
func TestRescan_TrashedSuspiciousBookKeepsItsMark(t *testing.T) {
	f := newScanLockFixture(t, "")
	row, paths := chapterBookOverTheFloor(t, f, "suspicious")
	_, err := f.store.ModifyBook(row.ID, func(b *database.Book) error {
		b.MarkedForDeletion = new(true)
		return nil
	})
	require.NoError(t, err)

	got := stateAfterScan(t, f, row.ID, Book{FilePath: paths[0], Title: row.Title, Format: ".mp3", SegmentFiles: paths})

	require.Equal(t, "suspicious", got)
}
