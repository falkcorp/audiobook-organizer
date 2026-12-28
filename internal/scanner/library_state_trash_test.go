// file: internal/scanner/library_state_trash_test.go
// guid: 267da50d-ed73-4d0d-856a-d8144270fd81

package scanner

import (
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
)

// suspiciousFloor is a MinBookSizeBytes every fixture file here sits under.
const suspiciousFloor = 1024

// rescanTinyFile rescans the one file of an already-stored book whose size is
// under the MinBookSizeBytes floor, so the scan derives LibraryState
// "suspicious" for it, and returns the stored row afterwards.
func rescanTinyFile(t *testing.T, f scanLockFixture, row *database.Book) *database.Book {
	t.Helper()
	config.SetForTest(func(c *config.Config) { c.MinBookSizeBytes = suspiciousFloor })
	scanOne(t, Book{FilePath: row.FilePath, Title: row.Title, Format: ".m4b"})
	got, err := f.store.GetBookByID(row.ID)
	require.NoError(t, err)
	require.NotNil(t, got)
	return got
}

// A book in the trash by its "deleted" label alone (no deletion flag: the batch
// library_state:"deleted" path makes these) must stay there when a rescan finds
// its file under the size floor.
func TestRescan_LabelOnlyTrashedBookIsNotMarkedSuspicious(t *testing.T) {
	f := newScanLockFixture(t, "")
	p := f.file(t, "gotham/the-long-halloween.m4b", "tiny")
	row, err := f.store.CreateBook(&database.Book{
		Title: "The Long Halloween", FilePath: p, Format: "m4b", LibraryState: new("deleted"),
	})
	require.NoError(t, err)
	require.True(t, database.IsInTrash(row), "fixture: the label alone must put the row in the trash")

	got := rescanTinyFile(t, f, row)

	require.NotNil(t, got.LibraryState)
	require.Equal(t, "deleted", *got.LibraryState, "the scan relabelled a trashed book")
	require.True(t, database.IsInTrash(got), "the scan took a label-only trashed book out of the trash")
}

// A flag-trashed book likewise keeps its state label: a restore reads the
// state back from it.
func TestRescan_FlagTrashedBookKeepsItsLibraryState(t *testing.T) {
	f := newScanLockFixture(t, "")
	p := f.file(t, "gotham/year-one.m4b", "tiny")
	row, err := f.store.CreateBook(&database.Book{
		Title: "Batman Year One", FilePath: p, Format: "m4b",
		LibraryState: new("organized"), MarkedForDeletion: new(true),
	})
	require.NoError(t, err)
	require.True(t, database.IsInTrash(row))

	got := rescanTinyFile(t, f, row)

	require.NotNil(t, got.LibraryState)
	require.Equal(t, "organized", *got.LibraryState, "the scan relabelled a flag-trashed book")
	require.True(t, database.IsInTrash(got))
}

// A book the library has keeps its state when a rescan finds its file under the
// floor: the mark takes it out of Audiobookshelf. A file that is new gets it.
func TestRescan_UnderFloorMarksOnlyANewBook(t *testing.T) {
	for _, state := range []string{"organized", "imported", "needs_review", ""} {
		t.Run("existing "+state, func(t *testing.T) {
			f := newScanLockFixture(t, "")
			book := &database.Book{Title: "Batman Hush", FilePath: f.file(t, "gotham/hush.m4b", "tiny"), Format: "m4b"}
			if state != "" {
				book.LibraryState = &state
			}
			want := derefState(book.LibraryState)
			row, err := f.store.CreateBook(book)
			require.NoError(t, err)

			got := rescanTinyFile(t, f, row)

			require.Equal(t, want, derefState(got.LibraryState))
		})
	}
	t.Run("new", func(t *testing.T) {
		f := newScanLockFixture(t, "")
		config.SetForTest(func(c *config.Config) { c.MinBookSizeBytes = suspiciousFloor })
		p := f.file(t, "gotham/hush.m4b", "tiny")
		scanOne(t, Book{FilePath: p, Title: "Batman Hush", Format: ".m4b"})

		got, err := f.store.GetBookByFilePath(p)
		require.NoError(t, err)
		require.NotNil(t, got)
		require.Equal(t, "suspicious", derefState(got.LibraryState))
	})
}

// A scan writes nothing at all to a trashed row, not even its file columns.
func TestRescan_TrashedBookIsNotWritten(t *testing.T) {
	f := newScanLockFixture(t, "")
	p := f.file(t, "gotham/knightfall.m4b", "tiny")
	row, err := f.store.CreateBook(&database.Book{
		Title: "Knightfall", FilePath: p, Format: "m4b", LibraryState: new("deleted"),
	})
	require.NoError(t, err)
	row, err = f.store.GetBookByID(row.ID)
	require.NoError(t, err)

	got := rescanTinyFile(t, f, row)

	require.Equal(t, row, got, "the scan wrote to a trashed book")
}

// applyScannerFields in isolation: the creation default fills a live row without
// a state, never a trashed one, whatever the trash shape; the size mark lands on
// no row that exists.
func TestApplyScannerFields_LibraryStateHonoursTheTrash(t *testing.T) {
	for _, dst := range []*database.Book{{}, {LibraryState: new("organized")}, {MarkedForDeletion: new(true)}} {
		before := derefState(dst.LibraryState)
		applyScannerFields(dst, &database.Book{LibraryState: new(LibraryStateSuspicious)}, nil)
		require.Equal(t, before, derefState(dst.LibraryState))
	}
	for _, tc := range []struct {
		name      string
		dst       *database.Book
		wantState string
		wantHeld  bool
	}{
		{"label-only trash", &database.Book{LibraryState: new("deleted")}, "deleted", false},
		{"label in another case", &database.Book{LibraryState: new(" Deleted ")}, " Deleted ", false},
		{"flag-only trash", &database.Book{LibraryState: new("organized"), MarkedForDeletion: new(true)}, "organized", false},
		{"flag with no state", &database.Book{MarkedForDeletion: new(true)}, "", true},
		{"live organized", &database.Book{LibraryState: new("organized")}, "organized", false},
		{"live with no state", &database.Book{}, LibraryStateImported, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scanned := &database.Book{LibraryState: new(LibraryStateImported)}
			require.Equal(t, tc.wantHeld, libraryStateHeldForTrash(tc.dst, scanned))
			applyScannerFields(tc.dst, scanned, nil)
			if tc.wantState == "" {
				require.Nil(t, tc.dst.LibraryState)
				return
			}
			require.NotNil(t, tc.dst.LibraryState)
			require.Equal(t, tc.wantState, *tc.dst.LibraryState)
		})
	}

	t.Run("nothing derived, nothing withheld", func(t *testing.T) {
		dst := &database.Book{LibraryState: new("deleted")}
		require.False(t, libraryStateHeldForTrash(dst, &database.Book{}))
		def := LibraryStateImported
		require.False(t, libraryStateHeldForTrash(dst, &database.Book{LibraryState: &def}),
			"the bare creation default is never an overlay, so nothing was held back")
	})
	t.Run("the size mark is not withheld", func(t *testing.T) {
		dst := &database.Book{LibraryState: new("organized"), MarkedForDeletion: new(true)}
		require.False(t, libraryStateHeldForTrash(dst, &database.Book{LibraryState: new(LibraryStateSuspicious)}))
	})
}
