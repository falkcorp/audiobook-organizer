// file: internal/scanner/group_ownership_test.go
// version: 1.0.0
// guid: 6b0e4a8f-3f52-4d0c-9b71-1e2a7c5d9f30
// last-edited: 2026-12-03

package scanner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/stretchr/testify/require"
)

// id3Frames is the bytes of a file carrying only an ID3v2.3 tag with the
// given text frames (ISO-8859-1), in the order given, and some padding.
func id3Frames(frames ...[2]string) []byte {
	var body []byte
	for _, fr := range frames {
		text := append([]byte{0}, fr[1]...)
		n := len(text)
		body = append(body, fr[0]...)
		body = append(body, byte(n>>24), byte(n>>16), byte(n>>8), byte(n), 0, 0)
		body = append(body, text...)
	}
	n := len(body)
	hdr := []byte{'I', 'D', '3', 3, 0, 0, byte(n >> 21 & 0x7f), byte(n >> 14 & 0x7f), byte(n >> 7 & 0x7f), byte(n & 0x7f)}
	return append(append(hdr, body...), make([]byte, 64)...)
}

// splitFolderFixture is a folder whose files earlier scans imported as
// separate books, rescanned by the incremental scan exactly as a run does it:
// the scan-cache map loaded first, the walk's grouping, then the workers.
type splitFolderFixture struct {
	store *database.PebbleStore
	dir   string
}

func newSplitFolderFixture(t *testing.T) *splitFolderFixture {
	t.Helper()
	store, cleanup := setupPebbleStore(t)
	t.Cleanup(cleanup)
	store.WaitForWarmup()
	useScannerStore(t, store)
	prevGlobal := database.GetGlobalStore()
	database.SetGlobalStore(store)
	t.Cleanup(func() { database.SetGlobalStore(prevGlobal) })
	prevExts, prevMinSize := config.Get().SupportedExtensions, config.Get().MinBookSizeBytes
	prevMinAge, prevAI := config.Get().MinRescanAgeHours, config.Get().EnableAIParsing
	t.Cleanup(func() {
		config.SetForTest(func(c *config.Config) {
			c.SupportedExtensions, c.MinBookSizeBytes = prevExts, prevMinSize
			c.MinRescanAgeHours, c.EnableAIParsing = prevMinAge, prevAI
		})
	})
	config.SetForTest(func(c *config.Config) {
		c.SupportedExtensions = []string{".mp3"}
		c.MinBookSizeBytes = 0
		// A just-written fixture is otherwise inside the rescan-age window:
		// the gate defers it and the write-back re-arms its rescan flag.
		c.MinRescanAgeHours = 0
		c.EnableAIParsing = false
	})
	stubChapterDurations(t, 600, nil)
	return &splitFolderFixture{store: store, dir: t.TempDir()}
}

// write writes one file with the given album (none when "") and publisher,
// and gives it an mtime of its own so a rewrite is always seen as a change.
func (f *splitFolderFixture) write(t *testing.T, name, album, publisher string, mtime time.Time) string {
	t.Helper()
	frames := [][2]string{{"TPUB", publisher}}
	if album != "" {
		frames = append(frames, [2]string{"TALB", album})
	}
	p := filepath.Join(f.dir, name)
	require.NoError(t, os.WriteFile(p, append(id3Frames(frames...), []byte("payload "+name)...), 0o644))
	require.NoError(t, os.Chtimes(p, mtime, mtime))
	return p
}

// paths is the folder in os.ReadDir order, as the walk hands it over.
func (f *splitFolderFixture) paths(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(f.dir)
	require.NoError(t, err)
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, filepath.Join(f.dir, e.Name()))
	}
	return out
}

// book creates a book at bookPath owning files, one row each.
func (f *splitFolderFixture) book(t *testing.T, title, bookPath string, files ...string) string {
	t.Helper()
	b, err := f.store.CreateBook(&database.Book{Title: title, FilePath: bookPath})
	require.NoError(t, err)
	for i, p := range files {
		require.NoError(t, f.store.CreateBookFile(&database.BookFile{BookID: b.ID, FilePath: p, TrackNumber: i + 1}))
	}
	return b.ID
}

// scan runs one incremental scan of the folder and returns how many scanned
// books were refused for their files' ownership.
func (f *splitFolderFixture) scan(t *testing.T) int {
	t.Helper()
	cache, err := f.store.GetScanCacheMap()
	require.NoError(t, err)
	release := AcquireScanCache(cache)
	defer release()
	skips := &OwnershipSkips{}
	ctx := withOwnershipSkips(context.Background(), skips)
	books := groupFilesIntoBooks(ctx, f.paths(t))
	require.NoError(t, ProcessBooksParallel(ctx, books, 2, nil, logger.New("test")))
	return skips.Total()
}

// group is groupFilesIntoBooks over the folder with the run's scan-cache map
// installed, as the walk of an incremental scan sees it.
func (f *splitFolderFixture) group(t *testing.T) []Book {
	t.Helper()
	cache, err := f.store.GetScanCacheMap()
	require.NoError(t, err)
	release := AcquireScanCache(cache)
	defer release()
	return groupFilesIntoBooks(context.Background(), f.paths(t))
}

// state is what the scan must leave alone: every book's path, and the one
// owner of every file.
func (f *splitFolderFixture) state(t *testing.T) (map[string]string, map[string]string) {
	t.Helper()
	all, err := f.store.GetAllBooksCore(0, 0)
	require.NoError(t, err)
	bookPaths := map[string]string{}
	for _, b := range all {
		bookPaths[b.ID] = b.FilePath
	}
	owners := map[string]string{}
	for _, p := range f.paths(t) {
		rows, err := database.BookFileRowsAtPath(f.store, p)
		require.NoError(t, err)
		require.Len(t, rows, 1, "%s has %d rows", filepath.Base(p), len(rows))
		owners[p] = rows[0].BookID
	}
	return bookPaths, owners
}

func (f *splitFolderFixture) needsRescan(t *testing.T, id string) bool {
	t.Helper()
	b, err := f.store.GetBookByID(id)
	require.NoError(t, err)
	require.NotNil(t, b)
	return b.NeedsRescan != nil && *b.NeedsRescan
}

func (f *splitFolderFixture) publisher(t *testing.T, id string) string {
	t.Helper()
	b, err := f.store.GetBookByID(id)
	require.NoError(t, err)
	require.NotNil(t, b)
	if b.Publisher == nil {
		return ""
	}
	return *b.Publisher
}

// TestRescanOfSplitChapterFolder_DoesNotFreeze is a folder of chapter-titled
// files that an earlier scan imported one book per file. The grouping now
// makes it one book, whose files those five books own. Before the fix the
// save refused the group and ran nothing else, so a book flagged needs_rescan
// (organize flags the source, force-rescan flags the book) stayed flagged
// forever and its file's tags were never read again.
//
// Two folders reach the same freeze through different rules: a wholly
// untagged one (the multi-file detector takes uniformly absent tags as
// agreement) and one with three of five files tagged, which the detector
// refuses and the 2026-12-02 folder rule groups.
func TestRescanOfSplitChapterFolder_DoesNotFreeze(t *testing.T) {
	names := []string{"01 The Joker.mp3", "02 The Riddler.mp3", "03 Two-Face.mp3", "04 The Penguin.mp3", "05 Poison Ivy.mp3"}
	for _, tc := range []struct {
		name    string
		album   func(i int) string
		viaRule string
	}{
		{"untagged folder", func(int) string { return "" }, "the multi-file detector"},
		{"partly tagged folder", func(i int) string {
			if i%2 == 0 {
				return "Knightfall"
			}
			return ""
		}, "the folder rule"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSplitFolderFixture(t)
			base := time.Now().Add(-48 * time.Hour)
			ids := make([]string, len(names))
			for i, n := range names {
				p := f.write(t, n, tc.album(i), "Gotham Press", base.Add(time.Duration(i)*time.Minute))
				ids[i] = f.book(t, n, p, p)
			}
			grouped := groupFilesByRules(context.Background(), f.paths(t))
			require.Len(t, grouped, 1, "precondition: %s must group the folder as one book, or this test proves nothing", tc.viaRule)
			require.Len(t, grouped[0].SegmentFiles, len(names), "precondition: the group must hold every file")
			require.NoError(t, f.store.MarkNeedsRescan(ids[0]))
			paths0, owners0 := f.state(t)

			require.Zero(t, f.scan(t), "the scan refused a book for its files' ownership")
			require.False(t, f.needsRescan(t, ids[0]), "the flagged book was not re-read: its rescan flag is still set")
			for i, id := range ids {
				require.Equal(t, "Gotham Press", f.publisher(t, id), "%s: its tags were not read", names[i])
			}

			require.Len(t, f.group(t), 1,
				"an unchanged folder must be kept as the rules grouped it (the worker skips it): no ownership read")

			f.write(t, names[2], tc.album(2), "Wayne Enterprises", base.Add(time.Hour))
			require.NoError(t, f.store.MarkNeedsRescan(ids[4]))

			require.Zero(t, f.scan(t), "the second scan refused a book for its files' ownership")
			require.Equal(t, "Wayne Enterprises", f.publisher(t, ids[2]), "%s: the changed tag was not read", names[2])
			for i, id := range ids {
				require.False(t, f.needsRescan(t, id), "%s is still flagged for rescan", names[i])
			}
			paths1, owners1 := f.state(t)
			require.Equal(t, paths0, paths1, "a book was created, removed or moved")
			require.Equal(t, owners0, owners1, "a file changed owner")
		})
	}
}

// TestRescanOfAlbumWithSplitSiblings_DoesNotFreeze is the fold shape: the
// tagged chapters were imported as one album book, the untagged ones as one
// book each. The fold now groups all six as one book over files four books
// own.
//
// The album row is tried at both paths an album book is found at: the folder
// (createBookFilesForBookWithAudio normalizes a new album book's row there)
// and its first file. A rescan by the album grouping as it was before the
// fold existed moves a folder row to the first file, the group's lookup key
// (the scan's upsert writes the scanned FilePath and the row recovery
// returns early once the book has rows); the album book the scan gets back
// is that same grouping, so it ends there too, and is otherwise untouched.
func TestRescanOfAlbumWithSplitSiblings_DoesNotFreeze(t *testing.T) {
	for _, atFolder := range []bool{true, false} {
		t.Run(fmt.Sprintf("album row at folder=%v", atFolder), func(t *testing.T) {
			f := newSplitFolderFixture(t)
			base := time.Now().Add(-48 * time.Hour)
			// Tagged and untagged alternate: three tagged files first would make
			// the small-folder fast path read only them and call the folder one
			// book.
			var tagged []string
			sibling := map[string]string{}
			for i := 1; i <= 6; i++ {
				n := fmt.Sprintf("Hush %02d.mp3", i)
				if i%2 == 1 {
					tagged = append(tagged, f.write(t, n, "Hush", "Gotham Press", base))
					continue
				}
				p := f.write(t, n, "", "Gotham Press", base)
				sibling[n] = f.book(t, n, p, p)
			}
			albumPath := tagged[0]
			if atFolder {
				albumPath = f.dir
			}
			album := f.book(t, "Hush", albumPath, tagged...)
			grouped := groupFilesByRules(context.Background(), f.paths(t))
			require.Len(t, grouped, 1, "precondition: the fold must group the folder as one book")
			require.Len(t, grouped[0].SegmentFiles, 6, "precondition: the fold must take the untagged siblings")
			require.NoError(t, f.store.MarkNeedsRescan(album))
			require.NoError(t, f.store.MarkNeedsRescan(sibling["Hush 04.mp3"]))
			paths0, owners0 := f.state(t)
			paths0[album] = tagged[0]

			require.Zero(t, f.scan(t), "the scan refused a book for its files' ownership")
			require.False(t, f.needsRescan(t, album), "the album book was not re-read: its rescan flag is still set")
			require.False(t, f.needsRescan(t, sibling["Hush 04.mp3"]), "the flagged sibling was not re-read: its rescan flag is still set")

			f.write(t, "Hush 04.mp3", "", "Wayne Enterprises", base.Add(time.Hour))

			require.Zero(t, f.scan(t), "the second scan refused a book for its files' ownership")
			require.Equal(t, "Wayne Enterprises", f.publisher(t, sibling["Hush 04.mp3"]), "the changed tag was not read")
			require.False(t, f.needsRescan(t, album), "the album book is flagged for rescan again")
			paths1, owners1 := f.state(t)
			require.Equal(t, paths0, paths1, "a book was created, removed or moved")
			require.Equal(t, owners0, owners1, "a file changed owner")
		})
	}
}

// TestSplitGroupByOwner pins the shape each existing owner gets back, and
// that an ownerless file is a book of its own only when it may be read as
// itself.
func TestSplitGroupByOwner(t *testing.T) {
	dir := "/library/Hush"
	p := func(n string) string { return filepath.Join(dir, n) }
	group := &Book{
		FilePath: p("Hush 1.mp3"),
		SegmentFiles: []string{p("Hush 1.mp3"), p("Hush 2.mp3"), p("Hush 3.mp3"), p("Hush 4.mp3"),
			p("Hush 5.mp3"), p("Hush 6.mp3"), p("Hush 10.mp3"), p("Hush 11.mp3"), p("Hush 12.mp3")},
		sharesDirectory: true,
	}
	owner := map[string]string{
		p("Hush 1.mp3"): "A", p("Hush 2.mp3"): "D", p("Hush 10.mp3"): "D", p("Hush 3.mp3"): "B",
		p("Hush 4.mp3"): "", p("Hush 5.mp3"): "C", p("Hush 6.mp3"): "C", p("Hush 11.mp3"): "",
		p("Hush 12.mp3"): "A",
	}
	// D's stored key is "Hush 10"; C's is its folder, so it takes its first
	// file in byte order; A holds the group's key.
	ownerPaths := map[string]string{"A": p("Hush 1.mp3"), "B": p("Hush 3.mp3"), "C": dir, "D": p("Hush 10.mp3")}
	readAsItself := func(f string) (string, error) {
		if f == p("Hush 4.mp3") {
			return "R", nil
		}
		return "", nil
	}
	parts, unimported, err := splitGroupByOwner(group, owner, ownerPaths, readAsItself)
	require.NoError(t, err)
	require.Equal(t, 1, unimported, "Hush 11 may not be read as itself: it must be left out")
	require.Equal(t, []Book{
		{FilePath: p("Hush 1.mp3"), Format: ".mp3", SegmentFiles: []string{p("Hush 1.mp3"), p("Hush 12.mp3")}, sharesDirectory: true, handBack: handBackTarget{bookID: "A"}},
		{FilePath: p("Hush 10.mp3"), Format: ".mp3", SegmentFiles: []string{p("Hush 2.mp3"), p("Hush 10.mp3")}, sharesDirectory: true, handBack: handBackTarget{bookID: "D"}},
		{FilePath: p("Hush 3.mp3"), Format: ".mp3", handBack: handBackTarget{bookID: "B"}},
		{FilePath: p("Hush 4.mp3"), Format: ".mp3", handBack: handBackTarget{bookID: "R", rowless: true}},
		{FilePath: p("Hush 5.mp3"), Format: ".mp3", SegmentFiles: []string{p("Hush 5.mp3"), p("Hush 6.mp3")}, sharesDirectory: true, handBack: handBackTarget{bookID: "C"}},
	}, parts)

	_, _, err = splitGroupByOwner(group, owner, ownerPaths, func(string) (string, error) { return "", os.ErrPermission })
	require.ErrorIs(t, err, os.ErrPermission, "a lookup error must reach the caller, which keeps the group")
}

// TestRescanOfSplitFolder_OwnerKeepsItsLookupKey: unpadded chapter numbers
// sort "10" before "2" by name but after it by number. A book owning "2
// Robin" and "10 Bane", stored at "10 Bane", is handed back at "10 Bane":
// taking the first file in natural order would move its row to "2 Robin".
func TestRescanOfSplitFolder_OwnerKeepsItsLookupKey(t *testing.T) {
	names := []string{"1 The Joker.mp3", "2 Robin.mp3", "3 Two-Face.mp3", "4 The Penguin.mp3", "5 Poison Ivy.mp3",
		"6 Catwoman.mp3", "7 Scarecrow.mp3", "8 Mr. Freeze.mp3", "9 Harley Quinn.mp3", "10 Bane.mp3"}
	// Five of ten tagged, the first file not: the detector wants 75% and the
	// small-folder fast path reads only the first three files by name.
	tagged := map[string]bool{"2 Robin.mp3": true, "3 Two-Face.mp3": true, "4 The Penguin.mp3": true, "5 Poison Ivy.mp3": true, "10 Bane.mp3": true}
	// Each stored key is the one a fallback would not pick: natural order
	// picks "2 Robin" over "10 Bane", byte order picks "10 Bane" over
	// "2 Robin". Only the owner's stored FilePath keeps both.
	for _, stored := range []string{"10 Bane.mp3", "2 Robin.mp3"} {
		t.Run("stored at "+stored, func(t *testing.T) {
			f := newSplitFolderFixture(t)
			base := time.Now().Add(-48 * time.Hour)
			path := map[string]string{}
			for _, n := range names {
				album := ""
				if tagged[n] {
					album = "Knightfall"
				}
				path[n] = f.write(t, n, album, "Gotham Press", base)
			}
			owner := f.book(t, "Knightfall", path[stored], path["2 Robin.mp3"], path["10 Bane.mp3"])
			for _, n := range names {
				if n != "2 Robin.mp3" && n != "10 Bane.mp3" {
					f.book(t, n, path[n], path[n])
				}
			}
			grouped := groupFilesByRules(context.Background(), f.paths(t))
			require.Len(t, grouped, 1, "precondition: the folder rule must group the folder as one book")
			require.Equal(t, path["1 The Joker.mp3"], grouped[0].FilePath, "precondition: the group's key is not the owner's")
			require.NoError(t, f.store.MarkNeedsRescan(owner))
			paths0, owners0 := f.state(t)

			require.Zero(t, f.scan(t), "the scan refused a book for its files' ownership")
			require.False(t, f.needsRescan(t, owner), "the owner was not re-read")
			paths1, owners1 := f.state(t)
			require.Equal(t, path[stored], paths1[owner], "the owner's row moved off its lookup key")
			require.Equal(t, paths0, paths1, "a book was created, removed or moved")
			require.Equal(t, owners0, owners1, "a file changed owner")
		})
	}
}

// TestRescanOfSplitFolder_BookAtPathIsNotRewritten: a file no book owns is
// read as the book at its path only when that book is live, has no rows at
// all and owns nothing in the group. A book whose FilePath is stale (its one
// row is elsewhere) or that is in the trash must not be rewritten from the
// file's tags and hash -- a wrong hash on a live row also misleads dedup.
func TestRescanOfSplitFolder_BookAtPathIsNotRewritten(t *testing.T) {
	names := []string{"01 The Joker.mp3", "02 The Riddler.mp3", "03 Two-Face.mp3", "04 The Penguin.mp3"}
	for _, tc := range []struct {
		name string
		make func(t *testing.T, f *splitFolderFixture, at string) string
	}{
		{"stale path: its row is elsewhere", func(t *testing.T, f *splitFolderFixture, at string) string {
			elsewhere := filepath.Join(t.TempDir(), "The Joker.mp3")
			require.NoError(t, os.WriteFile(elsewhere, []byte("elsewhere"), 0o644))
			b, err := f.store.CreateBook(&database.Book{Title: "The Joker", FilePath: at, FileHash: new("deadbeef")})
			require.NoError(t, err)
			require.NoError(t, f.store.CreateBookFile(&database.BookFile{BookID: b.ID, FilePath: elsewhere, TrackNumber: 1}))
			return b.ID
		}},
		{"in the trash", func(t *testing.T, f *splitFolderFixture, at string) string {
			b, err := f.store.CreateBook(&database.Book{Title: "The Joker", FilePath: at, FileHash: new("deadbeef"),
				MarkedForDeletion: new(true)})
			require.NoError(t, err)
			return b.ID
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSplitFolderFixture(t)
			base := time.Now().Add(-48 * time.Hour)
			var paths []string
			for _, n := range names {
				paths = append(paths, f.write(t, n, "", "Gotham Press", base))
			}
			id := tc.make(t, f, paths[0])
			require.NoError(t, f.store.MarkNeedsRescan(id))
			before, err := f.store.GetAllBooksCore(0, 0)
			require.NoError(t, err)

			books := f.group(t)
			require.Len(t, books, 1, "nothing may be read as the book at the first file: the group must stay as it was")
			f.scan(t)

			b, err := f.store.GetBookByID(id)
			require.NoError(t, err)
			require.NotNil(t, b.FileHash)
			require.Equal(t, "deadbeef", *b.FileHash, "the book at the path took the file's hash")
			require.Empty(t, f.publisher(t, id), "the book at the path took the file's tags")
			after, err := f.store.GetAllBooksCore(0, 0)
			require.NoError(t, err)
			require.Len(t, after, len(before), "a book was created")
			for _, p := range paths {
				rows, err := database.BookFileRowsAtPath(f.store, p)
				require.NoError(t, err)
				require.Empty(t, rows, "%s got a row", filepath.Base(p))
			}
		})
	}
}

// TestRescanOfSplitFolderWithANewFile_MintsNothing: five books own five
// files of an untagged numbered folder and a sixth file has just arrived.
// While the group was refused that file was not imported; handing the group
// back to its owners must not import it either, as one more single-file book
// for the repair to merge. It waits for the folder to have one owner.
func TestRescanOfSplitFolderWithANewFile_MintsNothing(t *testing.T) {
	f := newSplitFolderFixture(t)
	names := []string{"01 The Joker.mp3", "02 The Riddler.mp3", "03 Two-Face.mp3", "04 The Penguin.mp3", "05 Poison Ivy.mp3"}
	base := time.Now().Add(-48 * time.Hour)
	ids := make([]string, len(names))
	for i, n := range names {
		p := f.write(t, n, "", "Gotham Press", base)
		ids[i] = f.book(t, n, p, p)
	}
	arrived := f.write(t, "06 Mr. Freeze.mp3", "", "Gotham Press", base)
	require.Len(t, groupFilesByRules(context.Background(), f.paths(t)), 1, "precondition: the folder must group as one book")
	require.NoError(t, f.store.MarkNeedsRescan(ids[0]))
	before, err := f.store.GetAllBooksCore(0, 0)
	require.NoError(t, err)

	require.Zero(t, f.scan(t), "the scan refused a book for its files' ownership")
	require.False(t, f.needsRescan(t, ids[0]), "the flagged book was not re-read")
	after, err := f.store.GetAllBooksCore(0, 0)
	require.NoError(t, err)
	require.Len(t, after, len(before), "the new file was imported as a book of its own")
	rows, err := database.BookFileRowsAtPath(f.store, arrived)
	require.NoError(t, err)
	require.Empty(t, rows, "the new file got a row")
}

// TestRescanOfGroupOverARowlessBook: a book sits at the first file of an
// untagged numbered folder but has no book_file row (imported before rows
// existed), and no book owns the other files. The group is refused as an
// overlay of that book. The first scan reads that book as itself (it gets its
// row) and imports nothing else; the second finds one owner and the rest of
// the folder as its staged arrival, appended to it.
func TestRescanOfGroupOverARowlessBook(t *testing.T) {
	f := newSplitFolderFixture(t)
	names := []string{"01 The Joker.mp3", "02 The Riddler.mp3", "03 Two-Face.mp3", "04 The Penguin.mp3"}
	base := time.Now().Add(-48 * time.Hour)
	var paths []string
	for _, n := range names {
		paths = append(paths, f.write(t, n, "", "Gotham Press", base))
	}
	b, err := f.store.CreateBook(&database.Book{Title: "The Joker", FilePath: paths[0]})
	require.NoError(t, err)
	require.NoError(t, f.store.MarkNeedsRescan(b.ID))
	require.Len(t, groupFilesByRules(context.Background(), f.paths(t)), 1, "precondition: the folder must group as one book")

	require.Zero(t, f.scan(t), "the scan refused a book for its files' ownership")
	all, err := f.store.GetAllBooksCore(0, 0)
	require.NoError(t, err)
	require.Len(t, all, 1, "the first scan imported the other files as books of their own")
	require.False(t, f.needsRescan(t, b.ID), "the book at the first file was not re-read")
	rows, err := f.store.GetBookFiles(b.ID)
	require.NoError(t, err)
	require.Len(t, rows, 1, "the book at the first file did not get its row")

	require.Zero(t, f.scan(t), "the second scan refused a book for its files' ownership")
	all, err = f.store.GetAllBooksCore(0, 0)
	require.NoError(t, err)
	require.Len(t, all, 1, "the second scan created a book")
	rows, err = f.store.GetBookFiles(b.ID)
	require.NoError(t, err)
	var got []string
	for _, r := range rows {
		got = append(got, r.FilePath)
	}
	require.ElementsMatch(t, paths, got, "the rest of the folder did not join the book at its first file")
}

// TestCheckFileOwnership_Regroup pins which refusals carry the owner of each
// file (the verdicts deferGroupsToOwnership splits), and that the ones a
// split could only rebuild do not.
func TestCheckFileOwnership_Regroup(t *testing.T) {
	cases := []struct {
		name string
		// setup returns the scanned group and the owner each file must map to
		// (nil: no regroup).
		setup func(t *testing.T, f ownershipFixture) (*Book, func(f ownershipFixture) map[string]string)
	}{
		{"several owners", func(t *testing.T, f ownershipFixture) (*Book, func(ownershipFixture) map[string]string) {
			other, err := f.store.CreateBook(&database.Book{Title: "Hush", FilePath: f.loose[0]})
			require.NoError(t, err)
			require.NoError(t, f.store.CreateBookFile(&database.BookFile{BookID: other.ID, FilePath: f.loose[0], TrackNumber: 1}))
			segs := append(append([]string{}, f.chapters...), f.loose...)
			return &Book{FilePath: segs[0], SegmentFiles: segs}, func(f ownershipFixture) map[string]string {
				return map[string]string{f.chapters[0]: f.parent.ID, f.chapters[1]: f.parent.ID, f.chapters[2]: f.parent.ID,
					f.loose[0]: other.ID, f.loose[1]: ""}
			}
		}},
		{"unowned group over a rowless book at its first file", func(t *testing.T, f ownershipFixture) (*Book, func(ownershipFixture) map[string]string) {
			_, err := f.store.CreateBook(&database.Book{Title: "01", FilePath: f.loose[0]})
			require.NoError(t, err)
			return &Book{FilePath: f.loose[0], SegmentFiles: f.loose}, func(f ownershipFixture) map[string]string {
				return map[string]string{f.loose[0]: "", f.loose[1]: ""}
			}
		}},
		{"owned group over a different book at its first file", func(t *testing.T, f ownershipFixture) (*Book, func(ownershipFixture) map[string]string) {
			_, err := f.store.CreateBook(&database.Book{Title: "97", FilePath: f.chapters[0]})
			require.NoError(t, err)
			return &Book{FilePath: f.chapters[0], SegmentFiles: f.chapters}, nil
		}},
		{"two of three chapters is a piece of the parent", func(t *testing.T, f ownershipFixture) (*Book, func(ownershipFixture) map[string]string) {
			return &Book{FilePath: f.chapters[0], SegmentFiles: f.chapters[:2]}, nil
		}},
		{"owned chapter mixed with unowned files", func(t *testing.T, f ownershipFixture) (*Book, func(ownershipFixture) map[string]string) {
			segs := []string{f.chapters[0], f.loose[0], f.loose[1]}
			return &Book{FilePath: segs[0], SegmentFiles: segs}, nil
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newOwnershipFixture(t)
			useScannerStore(t, f.store)
			book, want := tc.setup(t, f)
			v, err := checkFileOwnership(book)
			require.NoError(t, err)
			require.True(t, v.skip, "precondition: the group must be refused")
			if want == nil {
				require.Nil(t, v.regroup, "a refusal a split could only rebuild carries no regroup")
				require.Equal(t, []Book{*book}, deferGroupsToOwnership(context.Background(), []Book{*book}), "the group must be kept")
				return
			}
			require.Equal(t, want(f), v.regroup)
		})
	}
}

// TestHandBackToOwners_RetiredOnlyFile: a group holding a file only a retired
// row claims is refused with the retired version's holder as its "owner". The
// books handed back are the files' real owners; the retired file has no book
// at its path, so it stays out, and the holder is not named as an owner.
func TestHandBackToOwners_RetiredOnlyFile(t *testing.T) {
	f := newRetiredScanFixture(t)
	a := f.write("batcave/01.mp3", "joker")
	b := f.write("batcave/02.mp3", "riddler")
	retired := f.write("batcave/03.mp3", "two-face")
	owner := map[string]string{}
	for _, p := range []string{a, b} {
		bk, err := f.store.CreateBook(&database.Book{Title: filepath.Base(p), FilePath: p})
		require.NoError(t, err)
		require.NoError(t, f.store.CreateBookFile(&database.BookFile{BookID: bk.ID, FilePath: p, TrackNumber: 1}))
		owner[p] = bk.ID
	}
	f.retiredRow(retired, "h-two-face")
	group := &Book{FilePath: a, SegmentFiles: []string{a, b, retired}}

	v, err := checkFileOwnership(group)
	require.NoError(t, err)
	require.Contains(t, v.reason, "retired version of book", "precondition: the retired-only refusal")
	require.Equal(t, map[string]string{a: owner[a], b: owner[b], retired: ""}, v.regroup)

	parts, d, ok := handBackToOwners(f.store, group)
	require.True(t, ok)
	require.Equal(t, []Book{
		{FilePath: a, Format: ".mp3", handBack: handBackTarget{bookID: owner[a]}},
		{FilePath: b, Format: ".mp3", handBack: handBackTarget{bookID: owner[b]}},
	}, parts)
	want := []string{owner[a], owner[b]}
	slices.Sort(want)
	require.Equal(t, want, d.owners, "the logged owners must be the books handed back, not the retired holder")
	require.NotContains(t, d.owners, f.holder.ID)
	require.Equal(t, 1, d.unimported)
	require.Equal(t, 2, d.accepted)
}

// TestDeferGroupsToOwnership_KeepsTheGroup covers the cases that leave the
// group as the rules made it, so the save decides exactly as before.
func TestDeferGroupsToOwnership_KeepsTheGroup(t *testing.T) {
	t.Run("an ownership read that fails", func(t *testing.T) {
		f := newOwnershipFixture(t)
		other, err := f.store.CreateBook(&database.Book{Title: "Hush", FilePath: f.loose[0]})
		require.NoError(t, err)
		require.NoError(t, f.store.CreateBookFile(&database.BookFile{BookID: other.ID, FilePath: f.loose[0], TrackNumber: 1}))
		segs := append(append([]string{}, f.chapters...), f.loose...)
		group := Book{FilePath: segs[0], SegmentFiles: segs}
		useScannerStore(t, f.store)
		require.Len(t, deferGroupsToOwnership(context.Background(), []Book{group}), 2,
			"precondition: with a working store this group is handed back")
		useScannerStore(t, ownershipErrStore{f.store})
		require.Equal(t, []Book{group}, deferGroupsToOwnership(context.Background(), []Book{group}))
	})
	t.Run("every book handed back would be refused too", func(t *testing.T) {
		f := newOwnershipFixture(t)
		useScannerStore(t, f.store)
		// Two books, each owning one file here and one in another folder:
		// each one-file part is "part of a larger book" and refused.
		elsewhere := t.TempDir()
		var segs []string
		for i, p := range f.loose {
			b, err := f.store.CreateBook(&database.Book{Title: filepath.Base(p), FilePath: filepath.Join(elsewhere, fmt.Sprintf("x%d.mp3", i))})
			require.NoError(t, err)
			require.NoError(t, f.store.CreateBookFile(&database.BookFile{BookID: b.ID, FilePath: p, TrackNumber: 1}))
			other := filepath.Join(elsewhere, fmt.Sprintf("x%d.mp3", i))
			require.NoError(t, os.WriteFile(other, []byte("x"), 0o644))
			require.NoError(t, f.store.CreateBookFile(&database.BookFile{BookID: b.ID, FilePath: other, TrackNumber: 2}))
			segs = append(segs, p)
		}
		group := Book{FilePath: segs[0], SegmentFiles: segs}
		v, err := checkFileOwnership(&group)
		require.NoError(t, err)
		require.NotNil(t, v.regroup, "precondition: several owners")
		_, d, ok := handBackToOwners(f.store, &group)
		require.False(t, ok, "a split whose every book the save refuses changes nothing and must not be counted")
		require.Equal(t, 2, d.refused)
		ctx, counters := withScanRunCounters(context.Background())
		require.Equal(t, []Book{group}, deferGroupsToOwnership(ctx, []Book{group}))
		require.Zero(t, counters.groupsDeferred.Load(), "a group kept as it was must not be counted as handed back")
		require.Zero(t, counters.groupsDeferredFiles.Load())
	})
}

// TestRowlessLiveBookAt pins who an ownerless file may be read as: only a live
// book with no book_file rows at all, at a file no row of any book claims. A
// book with a row anywhere (a stale FilePath), a trashed one, a retired shell,
// a missing one, and a rowless book over a file that is retired-only or
// contested are all refused, and a store error reaches the caller.
func TestRowlessLiveBookAt(t *testing.T) {
	f := newRetiredScanFixture(t)
	at := func(name string) string { return f.write("batcave/"+name+".mp3", name) }
	create := func(path string, mark bool) *database.Book {
		b := &database.Book{Title: filepath.Base(path), FilePath: path}
		if mark {
			b.MarkedForDeletion = new(true)
		}
		created, err := f.store.CreateBook(b)
		require.NoError(t, err)
		return created
	}

	live := at("01 Joker")
	liveBook := create(live, false)

	stale := at("02 Riddler")
	staleBook := create(stale, false)
	require.NoError(t, f.store.CreateBookFile(&database.BookFile{BookID: staleBook.ID, FilePath: at("elsewhere"), TrackNumber: 1}))

	trashed := at("03 Penguin")
	create(trashed, true)

	ownerPath := at("04 Bane")
	ownerBook := create(ownerPath, false)
	require.NoError(t, f.store.CreateBookFile(&database.BookFile{BookID: ownerBook.ID, FilePath: ownerPath, TrackNumber: 1}))

	// The holder's row sits at another path, so only the retired row makes the
	// shell: its own FilePath is the one the scan reads.
	shellPath := f.shell.FilePath
	f.retiredRow(at("05 Scarecrow"), "h-scarecrow")

	// A rowless live book at a file only a retired row claims, and at one
	// two live books claim: the file is contested or retired, not unclaimed.
	retiredOnly := at("07 Gordon")
	create(retiredOnly, false)
	f.retiredRow(retiredOnly, "h-gordon")
	contested := at("08 Alfred")
	create(contested, false)
	for _, title := range []string{"Year Two", "Year Three"} {
		claimant := create(at(title), false)
		require.NoError(t, f.store.CreateBookFile(&database.BookFile{BookID: claimant.ID, FilePath: contested, TrackNumber: 1}))
	}

	for _, tc := range []struct {
		name string
		path string
		want string
	}{
		{"live, no rows, unclaimed", live, liveBook.ID},
		{"live with a row elsewhere", stale, ""},
		{"in the trash", trashed, ""},
		{"an owner of the file (it has a row)", ownerPath, ""},
		{"a retired shell", shellPath, ""},
		{"no book at the path", at("06 Ivy"), ""},
		{"live and rowless, but only a retired row claims the file", retiredOnly, ""},
		{"live and rowless, but two live books claim the file", contested, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := rowlessLiveBookAt(f.store, tc.path)
			require.NoError(t, err)
			if tc.want == "" {
				require.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			require.Equal(t, tc.want, got.ID)
		})
	}
	t.Run("a store error", func(t *testing.T) {
		got, err := rowlessLiveBookAt(bookFilesErrStore{f.store}, live)
		require.Error(t, err)
		require.Nil(t, got)
	})
}

// bookFilesErrStore fails the row read, to prove the rowless test fails closed.
type bookFilesErrStore struct{ *database.PebbleStore }

func (bookFilesErrStore) GetBookFiles(string) ([]database.BookFile, error) {
	return nil, errors.New("injected: book file read failed")
}

// TestFolderChapterBook_ReportsItsEvidence: the rule returns the median
// duration and the numbering shape it accepted a folder on, which the caller
// puts on its log line.
func TestFolderChapterBook_ReportsItsEvidence(t *testing.T) {
	f := newSplitFolderFixture(t) // stubs every duration to 600 s
	base := time.Now().Add(-48 * time.Hour)
	for _, n := range []string{"01 The Joker.mp3", "02 The Riddler.mp3", "03 Two-Face.mp3", "04 The Penguin.mp3"} {
		f.write(t, n, "", "Gotham Press", base)
	}
	book, facts, ok := folderChapterBook(context.Background(), f.paths(t), 0, 0, false)
	require.True(t, ok, "precondition: the folder rule accepts the folder")
	require.Len(t, book.SegmentFiles, 4)
	require.Equal(t, folderChapterFacts{MedianSec: 600, DiscTrackPairs: false}, facts)

	_, facts, ok = folderChapterBook(context.Background(), f.paths(t)[:2], 0, 0, false)
	require.False(t, ok, "a folder under three files is not claimed")
	require.Zero(t, facts, "nothing is reported for a folder the rule did not accept")
}
