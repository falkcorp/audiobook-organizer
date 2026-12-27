// file: internal/scanner/known_copies_test.go
// guid: 5db759d4-8c93-4fbd-8144-ea6a5d400940

package scanner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/stretchr/testify/require"
)

// copyFixture holds books of one or more files under one folder; a file's
// content is given as text.
type copyFixture struct {
	trashedOwnerFixture
	root string
}

func newCopyFixture(t *testing.T) copyFixture {
	return copyFixture{newTrashedOwnerFixture(t), t.TempDir()}
}

func (f copyFixture) put(t *testing.T, rel, content string) string {
	t.Helper()
	p := filepath.Join(f.root, rel)
	require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
	require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
	return p
}

// own stores a book whose rows carry the hashes of its files.
func (f copyFixture) own(t *testing.T, b database.Book, files ...string) string {
	t.Helper()
	if b.FilePath == "" {
		b.FilePath = files[0]
	}
	if b.Title == "" {
		b.Title = "Hush"
	}
	got, err := f.store.CreateBook(&b)
	require.NoError(t, err)
	for i, p := range files {
		h, err := ComputeFileHash(p)
		require.NoError(t, err)
		require.NoError(t, f.store.CreateBookFile(&database.BookFile{BookID: got.ID, FilePath: p, TrackNumber: i + 1, FileHash: h}))
	}
	return got.ID
}

func (f copyFixture) save(t *testing.T, ctx context.Context, b Book) *ownershipSkip {
	t.Helper()
	skip, err := saveBookToDatabase(ctx, &b)
	if skip == nil {
		require.NoError(t, err)
	} else {
		require.ErrorIs(t, err, errFileOwnedByOtherBook)
	}
	return skip
}

func TestSave_ACopyOfAnotherBookIsNotImported(t *testing.T) {
	hidden := func(group string) database.Book {
		return database.Book{IsPrimaryVersion: new(false), VersionGroupID: new(group)}
	}
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, f copyFixture, original string)
		want  bookHold
	}{
		{"a listed book", func(t *testing.T, f copyFixture, p string) { f.own(t, database.Book{}, p) }, holdCopy},
		{"a hidden version of a listed book", func(t *testing.T, f copyFixture, p string) {
			f.own(t, hidden("vg-a"), p)
			f.own(t, database.Book{IsPrimaryVersion: new(true), VersionGroupID: new("vg-a")}, f.put(t, "main/Hush.m4b", "main"))
		}, holdCopy},
		{"only a hidden book", func(t *testing.T, f copyFixture, p string) { f.own(t, hidden("vg-b"), p) }, holdHidden},
		{"only a trashed book", func(t *testing.T, f copyFixture, p string) {
			f.own(t, database.Book{MarkedForDeletion: new(true)}, p)
		}, holdTrashed},
		{"a trashed and a listed book", func(t *testing.T, f copyFixture, p string) {
			f.own(t, database.Book{MarkedForDeletion: new(true)}, p)
			f.own(t, database.Book{Title: "Batman"}, f.put(t, "batman/01.mp3", "audio"))
		}, holdCopy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCopyFixture(t)
			tc.setup(t, f, f.put(t, "library/Hush.mp3", "audio"))
			before := f.ids(t)
			again := f.put(t, "imports/Hush again.mp3", "audio")

			skip := f.save(t, context.Background(), Book{FilePath: again, Title: "Hush again", Format: ".mp3"})

			require.NotNil(t, skip)
			require.Equal(t, tc.want, skip.hold, skip.Reason)
			require.Equal(t, before, f.ids(t))
			require.FileExists(t, again)

			// A person who picks the file gets it, unless the library lists it.
			skip = f.save(t, WithPersonalImport(context.Background()), Book{FilePath: again, Title: "Hush again", Format: ".mp3"})
			if tc.want == holdCopy {
				require.NotNil(t, skip)
				return
			}
			require.Nil(t, skip)
			b, err := f.store.GetBookByFilePath(again)
			require.NoError(t, err)
			require.NotNil(t, b)
			require.True(t, database.InLibraryDefaultView(b), "the imported book is listed")
			require.Nil(t, b.VersionGroupID)
		})
	}
}

// The book whose content it is has lost its own file: the scanned one may be
// that file after a move, so it is no copy.
func TestSave_ContentOfAGoneFileIsNoCopy(t *testing.T) {
	f := newCopyFixture(t)
	old := f.put(t, "library/Hush.mp3", "audio")
	f.own(t, database.Book{}, old)
	require.NoError(t, os.Remove(old))
	p := f.put(t, "imports/Hush.mp3", "audio")
	require.Nil(t, f.save(t, context.Background(), Book{FilePath: p, Title: "Hush", Format: ".mp3"}))
	b, err := f.store.GetBookByFilePath(p)
	require.NoError(t, err)
	require.NotNil(t, b)
}

// The same, but the book is in a version group: the file was skipped silently.
func TestSave_ContentOfALinkedBookWithoutFileIsReported(t *testing.T) {
	f := newCopyFixture(t)
	old := f.put(t, "library/Hush.mp3", "audio")
	h, err := ComputeFileHash(old)
	require.NoError(t, err)
	f.own(t, database.Book{FileHash: new(h), VersionGroupID: new("vg-a"), IsPrimaryVersion: new(true)}, old)
	require.NoError(t, os.Remove(old))
	skip := f.save(t, context.Background(), Book{FilePath: f.put(t, "imports/Hush.mp3", "audio"), Title: "Hush", Format: ".mp3"})
	require.NotNil(t, skip)
	require.Equal(t, holdAlike, skip.hold)
}

func TestSave_CopyOfSeveralFiles(t *testing.T) {
	f := newCopyFixture(t)
	names := []string{"01.mp3", "02.mp3", "03.mp3", "04.mp3", "05.mp3"}
	var own, again, partly, mostly []string
	for _, n := range names {
		own = append(own, f.put(t, "library/"+n, "part "+n))
		again = append(again, f.put(t, "again/"+n, "part "+n))
		mostly = append(mostly, f.put(t, "mostly/"+n, map[bool]string{true: "other", false: "part " + n}[n == "05.mp3"]))
		partly = append(partly, f.put(t, "partly/"+n, map[bool]string{true: "other " + n, false: "part " + n}[n > "02.mp3"]))
	}
	f.own(t, database.Book{FilePath: filepath.Join(f.root, "library")}, own...)
	book := func(files []string) Book {
		return Book{FilePath: files[0], SegmentFiles: files, Title: "Hush", Format: ".mp3"}
	}
	require.Equal(t, holdCopy, f.save(t, context.Background(), book(again)).hold)
	skip := f.save(t, context.Background(), book(mostly))
	require.Equal(t, holdAlike, skip.hold)
	require.Contains(t, skip.Reason, mostly[4], "the part that is no copy is named")
	require.Nil(t, f.save(t, context.Background(), book(partly)), "a book that shares two of five files is another book")
}

func TestFindAlike(t *testing.T) {
	const hour = 3600
	authors := map[int]string{1: "Jeph Loeb", 2: "Frank Miller"}
	name := func(id int) (string, error) { return authors[id], nil }
	lib := filepath.Join(t.TempDir(), "Hush")
	require.NoError(t, os.MkdirAll(lib, 0o755))
	stored := filepath.Join(lib, "Hush.m4b")
	require.NoError(t, os.WriteFile(stored, []byte("x"), 0o644))
	listed := []titleMatch{{id: "b", path: stored, seconds: 9 * hour, authorID: new(1), narrator: "Jason O'Mara"}}
	for _, tc := range []struct {
		name, path, author, narrator string
		seconds                      int
		want                         bool
	}{
		{"same author, other format elsewhere", "/in/Hush.mp3", "Loeb, Jeph", "", 9*hour + 4, true},
		{"nobody named", "/in/Hush.mp3", "", "", 9 * hour, true},
		{"placeholder author", "/in/Hush.mp3", "Unknown Author", "narrator", 9 * hour, true},
		{"another author", "/in/Hush.mp3", "Frank Miller", "", 9 * hour, false},
		{"another narrator", "/in/Hush.mp3", "Jeph Loeb", "Kevin Conroy", 9 * hour, false},
		{"another length", "/in/Hush.mp3", "Jeph Loeb", "", 9*hour + 300, false},
		{"another format beside it is a version", filepath.Join(lib, "Hush.mp3"), "Jeph Loeb", "", 9 * hour, false},
		{"a second file of the format beside it", filepath.Join(lib, "Hush_copy1.m4b"), "Jeph Loeb", "", 9 * hour, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, err := findAlike(listed, tc.path, tc.author, tc.narrator, tc.seconds, alikeSlack(tc.seconds), name)
			require.NoError(t, err)
			require.Equal(t, tc.want, m != nil)
		})
	}
	short := []titleMatch{{id: "c", path: "/lib/x.mp3", seconds: 600}}
	m, err := findAlike(short, "/in/x.mp3", "", "", 600, 5, name)
	require.NoError(t, err)
	require.Nil(t, m, "a chapter's title and length say too little")
	_, err = findAlike(listed, "/in/Hush.mp3", "Loeb", "", 9*hour, 5, func(int) (string, error) { return "", errors.New("down") })
	require.Error(t, err)

	// The book's own file is gone: the scanned one may be it, moved.
	require.NoError(t, os.Remove(stored))
	m, err = findAlike(listed, "/in/Hush.mp3", "", "", 9*hour, 5, name)
	require.NoError(t, err)
	require.Nil(t, m)
}

func TestTitleKey(t *testing.T) {
	for _, s := range []string{"Hush (Unabridged)", "hush", "Hush_copy2", " HUSH! [64k]"} {
		require.Equal(t, "hush", titleKey(s), s)
	}
	require.NotEqual(t, titleKey("Hush 1"), titleKey("Hush 2"))
	require.Equal(t, "untitled", titleKey("(Untitled)"))
}

func TestSave_TheTitleAndLengthOfAListedBook(t *testing.T) {
	f := newCopyFixture(t)
	f.own(t, database.Book{Title: "Hush", Duration: new(9 * 3600)}, f.put(t, "library/Hush.m4b", "m4b"))
	f.own(t, database.Book{Title: "Year One", Duration: new(5 * 3600), IsPrimaryVersion: new(false)}, f.put(t, "library/Year One.m4b", "y1"))
	other := func(title string, sec int) Book {
		return Book{FilePath: f.put(t, "imports/"+title+".mp3", "mp3 "+title), Title: title, Duration: sec, Format: ".mp3"}
	}
	skip := f.save(t, context.Background(), other("Hush (Unabridged)", 9*3600+3))
	require.NotNil(t, skip)
	require.Equal(t, holdAlike, skip.hold)
	require.Nil(t, f.save(t, context.Background(), other("Year One", 5*3600)), "a hidden book holds nothing back by title")
	require.Nil(t, f.save(t, WithPersonalImport(context.Background()), other("Hush (Unabridged)", 9*3600+3)))
}

// A file created earlier in the run counts for those after it.
func TestSave_TwoCopiesInOneRun(t *testing.T) {
	f := newCopyFixture(t)
	ctx := withListedTitles(context.Background())
	one := Book{FilePath: f.put(t, "a/Hush.mp3", "one"), Title: "Hush", Duration: 9 * 3600, Format: ".mp3"}
	two := Book{FilePath: f.put(t, "b/Hush.m4b", "two"), Title: "Hush", Duration: 9 * 3600, Format: ".m4b"}
	require.Nil(t, f.save(t, ctx, one))
	require.NotNil(t, f.save(t, ctx, two))
}

func TestHoldRepeats_AudioOfAnotherListedBook(t *testing.T) {
	f := newCopyFixture(t)
	id := f.own(t, database.Book{Title: "Hush"}, f.put(t, "hush/Hush - 01.mp3", "h1"))
	f.own(t, database.Book{Title: "Omnibus"}, f.put(t, "omnibus/07.mp3", "h2"), f.put(t, "omnibus/08.mp3", "extra"))
	part, stray := f.put(t, "hush/Hush - 02.mp3", "h2"), f.put(t, "hush/Interview.mp3", "extra")
	se := &ownershipSkip{AppendTo: id, Unowned: []string{part, stray}}
	require.NoError(t, holdRepeats(context.Background(), se, nil))
	require.Equal(t, []string{part}, se.Unowned, "a part the book lacks is added, also when a box set has it")
	require.Len(t, se.held, 1)
	require.True(t, se.held[0].unsure)
}

func TestHeldBooksAreCountedByReason(t *testing.T) {
	c := &OwnershipSkips{}
	for i, h := range []bookHold{holdCopy, holdHidden, holdTrashed, holdAlike} {
		c.Record(logger.New("test"), &ownershipSkip{Path: "/x/" + string(rune('a'+i)), hold: h})
	}
	got := c.LeftAlone()
	require.Equal(t, LeftAlone{CopyBooks: 1, HiddenBooks: 1, TrashedBooks: 1, AlikeBooks: 1, Held: []string{"/x/b", "/x/c", "/x/d"}}, got)
	require.True(t, got.Any())
}

// Half of the library's rows have no hash: their files are compared by size,
// then content.
func TestSave_ACopyOfABookStoredWithoutHashes(t *testing.T) {
	f := newCopyFixture(t)
	bare := func(id string, files ...string) {
		_, err := f.store.CreateBook(&database.Book{ID: id, Title: id, FilePath: files[0]})
		require.NoError(t, err)
		for i, p := range files {
			fi, err := os.Stat(p)
			require.NoError(t, err)
			require.NoError(t, f.store.CreateBookFile(&database.BookFile{BookID: id, FilePath: p, TrackNumber: i + 1, FileSize: fi.Size()}))
		}
	}
	bare("Hush", f.put(t, "library/01.mp3", "part 1"), f.put(t, "library/02.mp3", "part 2"))
	copies := []string{f.put(t, "in/a.mp3", "part 1"), f.put(t, "in/b.mp3", "part 2")}
	others := []string{f.put(t, "other/a.mp3", "PART 1"), f.put(t, "other/b.mp3", "PART 2")}
	ctx := withListedTitles(context.Background())
	skip := f.save(t, ctx, Book{FilePath: copies[0], SegmentFiles: copies, Title: "X", Format: ".mp3"})
	require.NotNil(t, skip)
	require.Equal(t, holdCopy, skip.hold)
	require.Nil(t, f.save(t, ctx, Book{FilePath: others[0], SegmentFiles: others, Title: "Y", Format: ".mp3"}), "the same sizes, but other content")
}

func TestWithLengths(t *testing.T) {
	none := func(*titleMatch) bool { return false }
	idx := &listedTitles{cuts: map[int][]bookCut{4: {{titleMatch{id: "b"}, []int{100, 200, 300, 400}}}}}
	require.Equal(t, "b", idx.withLengths([]int{401, 200, 99, 300}, none).id)
	require.Nil(t, idx.withLengths([]int{402, 200, 100, 300}, none))
	require.Nil(t, idx.withLengths([]int{100, 200, 300}, none))
	require.False(t, tellingLengths([]int{300, 300, 300, 417}), "a rip cut by time")
	require.False(t, tellingLengths([]int{0, 200, 300}))
}

// A repair pointed the book's rows at a new folder, but the book itself still
// names the old one, which is gone. A scan of the new folder makes no second
// book and adds no file.
func TestScan_RowsInANewFolderAndTheBooksOwnPathGone(t *testing.T) {
	f := newCopyFixture(t)
	var files []string
	for _, n := range []string{"01.mp3", "02.mp3", "03.mp3"} {
		files = append(files, f.put(t, "Author/Captain/Captain - "+n, "part "+n))
	}
	id := f.own(t, database.Book{Title: "Captain", FilePath: filepath.Join(f.root, "Author/Captain (old)")}, files...)
	before := f.ids(t)

	books := groupFilesIntoBooks(context.Background(), files)
	require.NoError(t, ProcessBooksParallel(withListedTitles(context.Background()), books, 1, nil, logger.New("test")))

	require.Equal(t, before, f.ids(t))
	rows, err := f.store.GetBookFiles(id)
	require.NoError(t, err)
	var paths []string
	for _, r := range rows {
		paths = append(paths, r.FilePath)
	}
	require.ElementsMatch(t, files, paths)
	b, err := f.store.GetBookByID(id)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(f.root, "Author/Captain"), b.FilePath, "the folder, not its first file")
}

// Importing a copy by hand does not show a book to people it is hidden from.
func TestSave_ImportByHandKeepsWhoMaySeeTheBook(t *testing.T) {
	five := []string{"01.mp3", "02.mp3", "03.mp3", "04.mp3", "05.mp3"}
	for name, b := range map[string]database.Book{
		"hidden":  {IsPrimaryVersion: new(false), VersionGroupID: new("vg-a")},
		"trashed": {MarkedForDeletion: new(true)},
		"alike":   {},
	} {
		for _, raced := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s raced=%v", name, raced), func(t *testing.T) {
				f := newCopyFixture(t)
				var own, in []string
				for _, n := range five {
					own = append(own, f.put(t, "library/"+n, "part "+n))
					body := "part " + n
					if name == "alike" && n == "05.mp3" {
						body = "other"
					}
					in = append(in, f.put(t, "in/"+n, body))
				}
				b.HiddenFromOthers, b.Explicit = true, new(true)
				b.FilePath = filepath.Join(f.root, "library")
				f.own(t, b, own...)
				if raced {
					SetStore(&racedCreateStore{scannerStore: getStore(), target: in[0]})
				}
				require.Nil(t, f.save(t, WithPersonalImport(context.Background()), Book{FilePath: in[0], SegmentFiles: in, Title: "Hush", Format: ".mp3"}))
				got, err := f.store.GetBookByFilePath(in[0])
				require.NoError(t, err)
				require.NotNil(t, got)
				require.True(t, got.HiddenFromOthers)
				require.NotNil(t, got.Explicit)
				require.True(t, *got.Explicit)
			})
		}
	}
}

// A trashed owner's restriction counts too, also when the verdict rests on a
// hidden one.
func TestSave_ImportByHandHeedsEveryOwner(t *testing.T) {
	f := newCopyFixture(t)
	p := f.put(t, "library/Hush.mp3", "audio")
	f.own(t, database.Book{IsPrimaryVersion: new(false), VersionGroupID: new("vg-a")}, p)
	f.own(t, database.Book{MarkedForDeletion: new(true), HiddenFromOthers: true, SharedWith: []string{"u1"}}, f.put(t, "old/Hush.mp3", "audio"))
	in := f.put(t, "in/Hush.mp3", "audio")
	require.Nil(t, f.save(t, WithPersonalImport(context.Background()), Book{FilePath: in, Title: "Hush", Format: ".mp3"}))
	got, err := f.store.GetBookByFilePath(in)
	require.NoError(t, err)
	require.True(t, got.HiddenFromOthers)
	require.Equal(t, []string{"u1"}, got.SharedWith)
}

// The version link of a moved file, when another run created the row first.
func TestSave_RacedRowOfAMovedHiddenBookStaysHidden(t *testing.T) {
	f := newCopyFixture(t)
	old := f.put(t, "library/Hush.mp3", "audio")
	h, err := ComputeFileHash(old)
	require.NoError(t, err)
	f.own(t, database.Book{FileHash: new(h), HiddenFromOthers: true}, old)
	require.NoError(t, os.Remove(old))
	in := f.put(t, "in/Hush.mp3", "audio")
	SetStore(&racedCreateStore{scannerStore: getStore(), target: in})
	require.Nil(t, f.save(t, context.Background(), Book{FilePath: in, Title: "Hush", Format: ".mp3"}))
	got, err := f.store.GetBookByFilePath(in)
	require.NoError(t, err)
	require.True(t, got.HiddenFromOthers)
}

// A new book that shares some files with a hidden one is imported, but stays
// hidden from the same people.
func TestSave_PartOfAHiddenBookStaysHidden(t *testing.T) {
	f := newCopyFixture(t)
	f.own(t, database.Book{HiddenFromOthers: true, SharedWith: []string{"u1"}}, f.put(t, "library/01.mp3", "part 1"), f.put(t, "library/02.mp3", "part 2"))
	in := []string{f.put(t, "in/01.mp3", "part 1"), f.put(t, "in/02.mp3", "new 2"), f.put(t, "in/03.mp3", "new 3")}
	require.Nil(t, f.save(t, context.Background(), Book{FilePath: in[0], SegmentFiles: in, Title: "Hush", Format: ".mp3"}))
	got, err := f.store.GetBookByFilePath(in[0])
	require.NoError(t, err)
	require.NotNil(t, got)
	require.True(t, got.HiddenFromOthers)
	require.Equal(t, []string{"u1"}, got.SharedWith)
}

// failingLinkStore refuses every change of a stored book, so a version link
// does not land.
type failingLinkStore struct{ scannerStore }

func (s failingLinkStore) Unwrap() database.Store { return innerStore(s.scannerStore) }
func (s failingLinkStore) ModifyBook(string, func(*database.Book) error) (*database.Book, error) {
	return nil, errors.New("down")
}

func TestSave_AFailedVersionLinkKeepsTheBookHidden(t *testing.T) {
	for _, several := range []bool{false, true} {
		f := newCopyFixture(t)
		own, in := []string{f.put(t, "library/01.mp3", "part 1")}, []string{f.put(t, "in/01.mp3", "part 1")}
		if several {
			own, in = append(own, f.put(t, "library/02.mp3", "part 2")), append(in, f.put(t, "in/02.mp3", "part 2"))
		}
		b := database.Book{HiddenFromOthers: true}
		if !several {
			h, err := ComputeFileHash(own[0])
			require.NoError(t, err)
			b.FileHash = new(h)
		}
		f.own(t, b, own...)
		for _, p := range own {
			require.NoError(t, os.Remove(p))
		}
		SetStore(failingLinkStore{getStore()})
		scanned := Book{FilePath: in[0], Title: "Hush", Format: ".mp3"}
		if several {
			scanned.SegmentFiles = in
		}
		require.Nil(t, f.save(t, context.Background(), scanned))
		got, err := f.store.GetBookByFilePath(in[0])
		require.NoError(t, err)
		require.NotNil(t, got)
		require.True(t, got.HiddenFromOthers, "several files: %v", several)
	}
}

// coldIndexStore answers BookFilesWithHash as a store whose memdb is warming.
type coldIndexStore struct{ scannerStore }

func (s coldIndexStore) Unwrap() database.Store { return innerStore(s.scannerStore) }
func (s coldIndexStore) BookFilesWithHash(string) ([]database.BookFile, error) {
	return nil, database.ErrBookFilesWithHashUnavailable
}

// Every owner of the content counts for who may see the new row: one whose own
// file is gone, and all of them while the store's index is not ready.
func TestSave_EveryOwnerLimitsWhoSeesTheNewBook(t *testing.T) {
	for _, cold := range []bool{false, true} {
		for _, gone := range []bool{false, true} {
			f := newCopyFixture(t)
			first, second := f.put(t, "one/Hush.mp3", "audio"), f.put(t, "two/Hush.mp3", "audio")
			trashed := func(hide bool) database.Book {
				return database.Book{MarkedForDeletion: new(true), HiddenFromOthers: hide}
			}
			f.own(t, trashed(true), first)
			f.own(t, trashed(false), second)
			if gone {
				require.NoError(t, os.Remove(first))
			}
			if cold {
				SetStore(coldIndexStore{getStore()})
			}
			in := f.put(t, "in/Hush.mp3", "audio")
			require.Nil(t, f.save(t, WithPersonalImport(context.Background()), Book{FilePath: in, Title: "Hush", Format: ".mp3"}))
			got, err := f.store.GetBookByFilePath(in)
			require.NoError(t, err)
			require.NotNil(t, got)
			require.True(t, got.HiddenFromOthers, "cold=%v gone=%v", cold, gone)
		}
	}
}

// A retired row's book counts as an owner too, also while the index is cold.
func TestStoreContentOwners_RetiredRows(t *testing.T) {
	f := newRetiredScanFixture(t)
	f.retiredRow(filepath.Join(f.root, "shell", "01.mp3"), "h-retired")
	for name, store := range map[string]scannerStore{"warm": f.store, "cold": coldIndexStore{f.store}} {
		o, err := storeContentOwners(store, &listedTitles{}, nil)(filepath.Join(f.root, "in.mp3"), "h-retired")
		require.NoError(t, err)
		require.Contains(t, o.any, f.holder.ID, name)
		require.Empty(t, o.listed, name)
	}
}
