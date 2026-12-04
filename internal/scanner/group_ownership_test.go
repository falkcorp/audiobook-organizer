// file: internal/scanner/group_ownership_test.go
// version: 1.0.0
// guid: 6b0e4a8f-3f52-4d0c-9b71-1e2a7c5d9f30
// last-edited: 2026-12-03

package scanner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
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
// that an ownerless file is a book of its own only when a book sits at it.
func TestSplitGroupByOwner(t *testing.T) {
	dir := "/library/Hush"
	p := func(n string) string { return filepath.Join(dir, n) }
	group := &Book{
		FilePath: p("Hush 10.mp3"),
		SegmentFiles: []string{p("Hush 2.mp3"), p("Hush 3.mp3"), p("Hush 10.mp3"), p("Hush 4.mp3"),
			p("Hush 5.mp3"), p("Hush 6.mp3"), p("Hush 7.mp3")},
		sharesDirectory: true,
	}
	owner := map[string]string{
		p("Hush 2.mp3"): "A", p("Hush 10.mp3"): "A", p("Hush 3.mp3"): "B",
		p("Hush 4.mp3"): "", p("Hush 5.mp3"): "C", p("Hush 6.mp3"): "C", p("Hush 7.mp3"): "",
	}
	bookAt := func(f string) (bool, error) { return f == p("Hush 4.mp3"), nil }
	parts, unimported, err := splitGroupByOwner(group, owner, bookAt)
	require.NoError(t, err)
	require.Equal(t, 1, unimported, "Hush 7 has no row and no book: it must be left out")
	require.Equal(t, []Book{
		{FilePath: p("Hush 10.mp3"), Format: ".mp3", SegmentFiles: []string{p("Hush 2.mp3"), p("Hush 10.mp3")}, sharesDirectory: true},
		{FilePath: p("Hush 3.mp3"), Format: ".mp3"},
		{FilePath: p("Hush 4.mp3"), Format: ".mp3"},
		{FilePath: p("Hush 5.mp3"), Format: ".mp3", SegmentFiles: []string{p("Hush 5.mp3"), p("Hush 6.mp3")}, sharesDirectory: true},
	}, parts)

	_, _, err = splitGroupByOwner(group, owner, func(string) (bool, error) { return false, os.ErrPermission })
	require.ErrorIs(t, err, os.ErrPermission, "a lookup error must reach the caller, which keeps the group")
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
