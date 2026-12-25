// file: internal/scanner/trashed_owner_test.go
// guid: 2742cba8-399a-4e89-91dd-44c84328dc44

package scanner

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/stretchr/testify/require"
)

// trashedOwnerFixture is a folder scanned the way a library scan does it (walk,
// grouping, workers), with the skips kept for inspection.
type trashedOwnerFixture struct{ *splitFolderFixture }

func newTrashedOwnerFixture(t *testing.T) trashedOwnerFixture {
	return trashedOwnerFixture{newSplitFolderFixture(t)}
}

func (f trashedOwnerFixture) file(t *testing.T, name string) string {
	t.Helper()
	return f.write(t, name, "Hush", "Gotham Press", time.Now().Add(-48*time.Hour))
}

// book stores a book at path with one row per file, as large as the file is.
func (f trashedOwnerFixture) book(t *testing.T, b database.Book, files ...string) string {
	t.Helper()
	got, err := f.store.CreateBook(&b)
	require.NoError(t, err)
	for i, p := range files {
		info, err := os.Stat(p)
		require.NoError(t, err)
		require.NoError(t, f.store.CreateBookFile(&database.BookFile{BookID: got.ID, FilePath: p, TrackNumber: i + 1, FileSize: info.Size()}))
	}
	return got.ID
}

func (f trashedOwnerFixture) run(t *testing.T) *OwnershipSkips {
	t.Helper()
	cache, err := f.store.GetScanCacheMap()
	require.NoError(t, err)
	defer AcquireScanCache(cache)()
	skips := &OwnershipSkips{}
	ctx := withOwnershipSkips(context.Background(), skips)
	require.NoError(t, ProcessBooksParallel(ctx, groupFilesIntoBooks(ctx, f.paths(t)), 2, nil, logger.New("test")))
	return skips
}

func (f trashedOwnerFixture) ids(t *testing.T) []string {
	t.Helper()
	all, err := f.store.GetAllBooksCore(0, 0)
	require.NoError(t, err)
	var ids []string
	for _, b := range all {
		ids = append(ids, b.ID)
	}
	return ids
}

// snapshot is everything of a book a scan could change.
func (f trashedOwnerFixture) snapshot(t *testing.T, id string) (database.Book, []database.BookFile) {
	t.Helper()
	b, err := f.store.GetBookByID(id)
	require.NoError(t, err)
	require.NotNil(t, b)
	rows, err := f.store.GetBookFiles(id)
	require.NoError(t, err)
	return *b, rows
}

// A scan used to mint a live book, without a single file row, for files whose
// only records are a trashed book's, whenever that book's own path was not the
// scanned one.
func TestScan_FilesOfATrashedBookMintNoBook(t *testing.T) {
	names := []string{"Hush 1.mp3", "Hush 2.mp3", "Hush 3.mp3"}
	for _, tc := range []struct {
		name  string
		files int
		own   func(files []string) string
	}{
		{"one file, own path elsewhere", 1, func(p []string) string { return filepath.Join(filepath.Dir(p[0]), "gone", "x.mp3") }},
		{"one file, own path is the folder", 1, func(p []string) string { return filepath.Dir(p[0]) }},
		{"one file, own path is the file", 1, func(p []string) string { return p[0] }},
		{"three files, own path elsewhere", 3, func(p []string) string { return filepath.Join(filepath.Dir(p[0]), "gone", "x.mp3") }},
		{"three files, own path is the folder", 3, func(p []string) string { return filepath.Dir(p[0]) }},
		{"three files, own path is the first file", 3, func(p []string) string { return p[0] }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTrashedOwnerFixture(t)
			var files []string
			for _, n := range names[:tc.files] {
				files = append(files, f.file(t, n))
			}
			id := f.book(t, database.Book{Title: "Hush", FilePath: tc.own(files), MarkedForDeletion: new(true)}, files...)
			book, rows := f.snapshot(t, id)
			before := f.ids(t)

			skips := f.run(t)

			require.ElementsMatch(t, before, f.ids(t), "the scan minted a book over a trashed book's files")
			gotBook, gotRows := f.snapshot(t, id)
			require.Equal(t, book, gotBook, "the scan changed the trashed book")
			require.Equal(t, rows, gotRows, "the scan changed the trashed book's file rows")
			require.Equal(t, tc.files, skips.trash.Files, "files left alone are not counted")
			require.Zero(t, skips.trash.NewHeld)
			require.Zero(t, skips.trash.ChangedHeld)
		})
	}
}

// New audio beside a trashed book's files is not imported with them, and the
// scan says so by number.
func TestScan_NewFileBesideATrashedBooksFilesIsReported(t *testing.T) {
	f := newTrashedOwnerFixture(t)
	old1, old2 := f.file(t, "Hush 1.mp3"), f.file(t, "Hush 2.mp3")
	f.file(t, "Hush 3.mp3")
	id := f.book(t, database.Book{Title: "Hush", FilePath: f.dir, MarkedForDeletion: new(true)}, old1, old2)
	before := f.ids(t)

	skips := f.run(t)

	require.ElementsMatch(t, before, f.ids(t))
	_, rows := f.snapshot(t, id)
	require.Len(t, rows, 2, "a trashed book was grown")
	require.Equal(t, 2, skips.trash.Files)
	require.Equal(t, 1, skips.trash.NewHeld)
	require.Len(t, skips.samples, 1)
	require.Contains(t, skips.samples[0].Reason, "1 new file(s)")
	require.Contains(t, skips.samples[0].Reason, "Hush 3.mp3", "the log does not name the file")
	require.Equal(t, []string{filepath.Join(f.dir, "Hush 3.mp3")}, skips.Trash().Held)
}

// Separate books in one flat folder: only the trashed one is left alone.
func TestScan_FlatFolderOneTrashedBookBlocksNoOther(t *testing.T) {
	for name, albums := range map[string][3]string{
		"each its own album": {"Hush", "Knightfall", "Year One"},
		"no album":           {},
	} {
		t.Run(name, func(t *testing.T) {
			f := newTrashedOwnerFixture(t)
			var files []string
			for i, n := range []string{"Hush.mp3", "Knightfall.mp3", "Year One.mp3"} {
				files = append(files, f.write(t, n, albums[i], "Gotham Press", time.Now().Add(-48*time.Hour)))
			}
			f.book(t, database.Book{Title: "Hush", FilePath: filepath.Join(f.dir, "gone.mp3"), MarkedForDeletion: new(true)}, files[0])

			skips := f.run(t)

			require.Equal(t, 1, skips.trash.Files)
			require.Zero(t, skips.trash.NewHeld, "another book of the folder was held back")
			require.Len(t, f.ids(t), 2)
			for _, p := range files[1:] {
				b, err := f.store.GetBookByFilePath(p)
				require.NoError(t, err)
				require.NotNil(t, b, "%s was not imported", filepath.Base(p))
				rows, err := f.store.GetBookFiles(b.ID)
				require.NoError(t, err)
				require.Len(t, rows, 1)
			}
		})
	}
}

// A file that does not fit the trashed book's record may be other audio put at
// the same path, or the same audio after a tag write. It is left alone and named.
func TestScan_ChangedFileAtATrashedBooksPathIsReported(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name                string
		size                int64
		trashedAt, modified time.Time
		want                int
	}{
		{"other size", 1, now, now.Add(-48 * time.Hour), 1},
		{"no size, written after the book was trashed", 0, now.Add(-24 * time.Hour), now.Add(-time.Hour), 1},
		{"no size, older than the trashing", 0, now.Add(-24 * time.Hour), now.Add(-48 * time.Hour), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTrashedOwnerFixture(t)
			p := f.write(t, "Hush 1.mp3", "Hush", "Gotham Press", tc.modified)
			id := f.book(t, database.Book{Title: "Hush", FilePath: f.dir, MarkedForDeletion: new(true), MarkedForDeletionAt: &tc.trashedAt})
			require.NoError(t, f.store.CreateBookFile(&database.BookFile{BookID: id, FilePath: p, TrackNumber: 1, FileSize: tc.size}))
			before := f.ids(t)

			skips := f.run(t)

			require.ElementsMatch(t, before, f.ids(t))
			require.Equal(t, 1, skips.trash.Files)
			require.Equal(t, tc.want, skips.trash.ChangedHeld)
			require.Len(t, skips.samples, tc.want, "only a changed file needs attention")
			if tc.want > 0 {
				require.Contains(t, skips.samples[0].Reason, "may be other audio")
			}
		})
	}
}

// The same at the trashed book's own path, where the scan used to write the new
// file's values onto the trashed book.
func TestScan_ChangedFileAtTheTrashedBooksOwnPath(t *testing.T) {
	f := newTrashedOwnerFixture(t)
	p := f.file(t, "Hush 1.mp3")
	id := f.book(t, database.Book{Title: "Hush", FilePath: p, MarkedForDeletion: new(true)}, p)
	f.write(t, "Hush 1.mp3", "Knightfall", "A Much Longer Publisher Name", time.Now().Add(-48*time.Hour))
	book, rows := f.snapshot(t, id)

	skips := f.run(t)

	gotBook, gotRows := f.snapshot(t, id)
	require.Equal(t, book, gotBook)
	require.Equal(t, rows, gotRows)
	require.Equal(t, 1, skips.trash.ChangedHeld)
}

// A folder read as one book (no segment list) over the trashed book stored at it.
func TestCheckFileOwnership_FolderOfATrashedBook(t *testing.T) {
	f := newTrashedOwnerFixture(t)
	old1, old2 := f.file(t, "Hush 1.mp3"), f.file(t, "Hush 2.mp3")
	f.book(t, database.Book{Title: "Hush", FilePath: f.dir, MarkedForDeletion: new(true)}, old1, old2)

	v, err := checkFileOwnership(&Book{FilePath: f.dir, directoryFiles: []string{old1, old2}})
	require.NoError(t, err)
	require.True(t, v.skip)
	require.Equal(t, []int{2, 0}, []int{v.trashedFiles, len(v.newFiles)})

	fresh := f.file(t, "Hush 3.mp3")
	v, err = checkFileOwnership(&Book{FilePath: f.dir, directoryFiles: []string{old1, old2, fresh}})
	require.NoError(t, err)
	require.True(t, v.skip)
	require.Empty(t, v.appendTo)
	require.Equal(t, []int{2, 1}, []int{v.trashedFiles, len(v.newFiles)})
}

// A book in the trash by its "deleted" label alone is a trashed owner too.
func TestScan_LabelOnlyTrashedOwnerIsTrashed(t *testing.T) {
	f := newTrashedOwnerFixture(t)
	p := f.file(t, "Hush 1.mp3")
	id := f.book(t, database.Book{Title: "Hush", FilePath: f.dir, LibraryState: new("deleted")}, p)
	book, _ := f.snapshot(t, id)
	require.True(t, database.IsInTrash(&book), "fixture")

	require.Equal(t, 1, f.run(t).trash.Files)

	got, _ := f.snapshot(t, id)
	require.Equal(t, book, got)
}

// What the log tells a person to do with new audio beside a trashed book.
func TestScan_NewFileInAFolderOfItsOwnIsImported(t *testing.T) {
	f := newTrashedOwnerFixture(t)
	f.book(t, database.Book{Title: "Hush", FilePath: f.dir, MarkedForDeletion: new(true)}, f.file(t, "Hush 1.mp3"))
	p := f.file(t, "Hush 2.mp3")
	require.Equal(t, 1, f.run(t).trash.NewHeld)
	own := filepath.Join(t.TempDir(), "Hush 2.mp3")
	require.NoError(t, os.Rename(p, own))
	f.dir = filepath.Dir(own)

	require.Zero(t, f.run(t).Total())

	b, err := f.store.GetBookByFilePath(own)
	require.NoError(t, err)
	require.NotNil(t, b)
	rows, err := f.store.GetBookFiles(b.ID)
	require.NoError(t, err)
	require.Len(t, rows, 1)
}

// Two trashed books with a row on the same file, and a merged book, are trashed
// owners like any other.
func TestScan_SeveralTrashedOwnersMintNoBook(t *testing.T) {
	f := newTrashedOwnerFixture(t)
	p := f.file(t, "Hush 1.mp3")
	keeper := f.book(t, database.Book{Title: "Keeper", FilePath: filepath.Join(t.TempDir(), "keeper.mp3")})
	f.book(t, database.Book{Title: "Hush", FilePath: f.dir, MarkedForDeletion: new(true)}, p)
	f.book(t, database.Book{Title: "Hush", FilePath: f.dir + "-b", MarkedForDeletion: new(true), MergedIntoBookID: &keeper}, p)
	before := f.ids(t)

	skips := f.run(t)

	require.ElementsMatch(t, before, f.ids(t))
	require.Equal(t, 1, skips.trash.Files)
}

// A hidden version outside the trash is a live owner: its rescan is not a
// trashed skip, and a restored book is read again by the next scan.
func TestScan_HiddenOrRestoredOwnerIsLive(t *testing.T) {
	f := newTrashedOwnerFixture(t)
	p := f.file(t, "Hush 1.mp3")
	id := f.book(t, database.Book{Title: "Hush", FilePath: f.dir, IsPrimaryVersion: new(false), MarkedForDeletion: new(true)}, p)
	require.Equal(t, 1, f.run(t).trash.Files)

	_, err := f.store.ModifyBook(id, func(b *database.Book) error { b.MarkedForDeletion = nil; return nil })
	require.NoError(t, err)
	skips := f.run(t)

	require.Equal(t, []string{id}, f.ids(t), "only the restored book is there")
	require.Zero(t, skips.trash.Files, "a restored book is still treated as trashed")
	require.Zero(t, skips.Total())
	require.Equal(t, "Gotham Press", f.publisher(t, id), "the restored book was not read")
}

// Plain trash skips have their own share of the operation log, so a large trash
// does not push the skips that need attention out of it.
func TestOwnershipSkips_TrashDoesNotCrowdOutOtherSkips(t *testing.T) {
	c := &OwnershipSkips{}
	for range MaxFileFailureSamples + 5 {
		c.Record(nil, &ownershipSkip{Path: "/t", Reason: "trash", trashedFiles: 2})
	}
	c.Record(nil, &ownershipSkip{Path: "/new", Reason: "new", trashedFiles: 1, newFiles: []string{"/new/2"}})
	c.Record(nil, &ownershipSkip{Path: "/live", Reason: "live"})

	require.Equal(t, MaxFileFailureSamples+7, c.Total())
	require.Equal(t, 2*(MaxFileFailureSamples+5)+1, c.trash.Files)
	require.Len(t, c.samples, 2)
}
