// file: internal/scanner/scan_gaps_test.go
// guid: 0409d531-7552-4c76-811d-c34374e3bc04

package scanner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/stretchr/testify/require"
)

func TestWorkNames(t *testing.T) {
	const author = "Piers Anthony"
	one := workNames("Apprentice Adept 01 - Split Infinity", "/n/Piers Anthony - Apprentice Adept [1-7]/Piers Anthony - Apprentice Adept 01 - Split Infinity.m4b", author)
	two := workNames("Split Infinity: Apprentice Adept Series, Book 1 (Unabridged)", "/n/1980 - Split Infinity (Burns)/Split Infinity - Apprentice Adept Series Book 1 (Unabridged).m4b", author)
	require.Contains(t, one, "splitinfinity")
	require.Contains(t, two, "splitinfinity")
	require.NotContains(t, one, "piersanthony")
	require.NotContains(t, one, "anthonypiers")
	require.Contains(t, workNames("06", "/n/Xanth Series/06 - Nightmare", author), "nightmare")
	require.Contains(t, workNames("", "/n/x/Night Mare (1983) [Xanth 6].mp3", author), "nightmare")
	require.NotContains(t, workNames("Dungeon Life 5", "/n/a.m4b", ""), "dungeonlife4")
	require.Empty(t, workNames("01", "/n/02/03.mp3", ""))
}

func TestReadAsPieces(t *testing.T) {
	const hour = 3600
	name := func(format string, n int) (out []string) {
		for i := 1; i <= n; i++ {
			out = append(out, fmt.Sprintf(format, i))
		}
		return out
	}
	for _, tc := range []struct {
		name    string
		files   []string
		lengths []int
		want    bool
	}{
		{"short files", name("/n/Skein-%02d.mp3", 4), []int{600, 640, 610, 90}, true},
		{"counted to a total", name("/n/vole_-_%d_of_4.mp3", 4), []int{5000, 5100, 4700, 3000}, true},
		{"a total without the word", name("/n/Lover - %02d - 09.mp3", 4), []int{5000, 5300, 4700, 3000}, true},
		{"cut to one length", name("/n/Lover %d.mp3", 4), []int{5000, 5002, 4999, 2100}, true},
		{"books of a series", name("/n/Dragonfire %d.m4b", 3), []int{9 * hour, 10 * hour, 9 * hour}, false},
		{"one whole book among them", name("/n/Dragonfire %d.m4b", 3), []int{600, 600, 9 * hour}, false},
		{"short whole books", name("/n/Tree House %d.m4b", 4), []int{3100, 3900, 4400, 2900}, false},
		{"nothing readable", name("/n/Gone %d.m4b", 3), []int{0, 0, 0}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			at := map[string]int{}
			for i, f := range tc.files {
				at[f] = tc.lengths[i]
			}
			require.Equal(t, tc.want, readAsPieces(tc.files, func(p string) int { return at[p] }))
		})
	}
}

func TestSave_LoosePiecesAreNotABookEach(t *testing.T) {
	f := newCopyFixture(t)
	var files []string
	for i := range 4 {
		files = append(files, f.put(t, fmt.Sprintf("skein/Skein-(%d).mp3", i+1), fmt.Sprint("piece ", i)))
	}
	other := f.put(t, "skein/A Whole Book.mp3", "whole")
	books := []Book{{FilePath: other, Title: "A Whole Book"}}
	for _, p := range files {
		books = append(books, Book{FilePath: p, Title: "Skein"})
	}
	markLoosePieces(books)
	ctx := withListedTitles(context.Background())
	require.Nil(t, f.save(t, ctx, books[0]), "the book beside them comes in")
	for _, b := range books[1:] {
		skip := f.save(t, ctx, b)
		require.NotNil(t, skip)
		require.Equal(t, holdPieces, skip.hold)
	}
	require.Nil(t, f.save(t, WithPersonalImport(ctx), books[1]), "a person may import one")
}

// Two copies of one book in different folders: one comes in, whichever worker
// is first, and it stays the only one in the next run.
func TestSave_TheSameNewBookTwice(t *testing.T) {
	const author = "Piers Anthony"
	for _, order := range [][2]int{{0, 1}, {1, 0}} {
		f := newCopyFixture(t)
		books := []Book{
			{FilePath: f.put(t, "a/Piers Anthony - Adept 01 - Split Infinity.m4b", "one"), Title: "Adept 01 - Split Infinity", Author: author, Duration: 47317},
			{FilePath: f.put(t, "b/Split Infinity - Adept Series Book 1.m4b", "two"), Title: "Split Infinity: Adept Series, Book 1", Author: author, Duration: 47210},
		}
		ctx := withListedTitles(context.Background())
		require.Nil(t, f.save(t, ctx, books[order[0]]))
		skip := f.save(t, ctx, books[order[1]])
		require.NotNil(t, skip)
		require.Equal(t, holdAlike, skip.hold)
		next := f.save(t, withListedTitles(context.Background()), books[order[1]])
		require.NotNil(t, next, "nor in the next run")
		require.Equal(t, holdAlike, next.hold)
		// Another book of the series, and another recording, come in.
		require.Nil(t, f.save(t, ctx, Book{FilePath: f.put(t, "a/Piers Anthony - Adept 02 - Blue Adept.m4b", "three"), Title: "Adept 02 - Blue Adept", Author: author, Duration: 47300}))
		require.Nil(t, f.save(t, ctx, Book{FilePath: f.put(t, "c/Split Infinity.m4b", "four"), Title: "Split Infinity", Author: author, Duration: 45520}))
	}
}

// Two books of one series with nearly the same length are two books, in one run
// and beside a listed one (issue 6113).
func TestSave_AnotherBookOfTheSeriesIsNoCopy(t *testing.T) {
	const author = "Ann Writer"
	for _, tc := range []struct {
		name     string
		one, two Book // FilePath is relative
		copy     bool
	}{
		{"numbered, the series named last",
			Book{FilePath: "a/Ann Writer - Book 03 - Glass Harbour - Tidewater Series.m4b", Title: "Glass Harbour"},
			Book{FilePath: "b/Ann Writer - Book 04 - Night Falls - Tidewater Series.m4b", Title: "Night Falls"}, false},
		{"numbered, no word for the series",
			Book{FilePath: "a/Tidewater - Book 03 - Glass Harbour.m4b", Title: "Glass Harbour"},
			Book{FilePath: "b/Tidewater - Book 04 - Night Falls.m4b", Title: "Night Falls"}, false},
		{"a half number",
			Book{FilePath: "a/Tidewater - Book 3.m4b", Title: "Tidewater: Book 3"},
			Book{FilePath: "b/Tidewater - Book 3.5.m4b", Title: "Tidewater: Book 3.5"}, false},
		{"numbers as words",
			Book{FilePath: "a/1.m4b", Title: "Tidewater: Book Three"},
			Book{FilePath: "b/1.m4b", Title: "Tidewater: Book Four"}, false},
		{"title tags like the album",
			Book{FilePath: "a/Ann Writer - Book 03 - Glass Harbour - Tidewater Series - 2011/Ann Writer - Book 03 - Glass Harbour - Tidewater Series (Bo Reader).m4b", Title: "Book 03 - Glass Harbour - Tidewater Series", Series: "Tidewater", Position: 3},
			Book{FilePath: "b/Ann Writer - Book 16.5 - Night Falls - Tidewater Series - 2021/Ann Writer - Book 16.5 - Night Falls - Tidewater Series (Bo Reader).m4b", Title: "Night Falls: The Tidewater, Book 0.5 (Unabridged)", Series: "Tidewater", Position: 16}, false},
		{"a number only in the entry",
			Book{FilePath: "a/Glass Harbour_ Low Tide Station, Book.m4b", Title: "Glass Harbour", Series: "Low Tide Station", Position: 3},
			Book{FilePath: "b/Low Tide Station, Book 29 - Night Falls/Ann Writer - Low Tide Station, Book 29 - Night Falls.m4b", Title: "Night Falls", Series: "Low Tide Station", Position: 29}, false},
		{"packs of several books",
			Book{FilePath: "a/Tide Bites- Publisher's Pack 2 - Tide Bites, Book 3, 4.m4b", Title: "Tide Bites: Publisher's Pack 2 - Tide Bites, Book 3, 4", Series: "Tide Bites"},
			Book{FilePath: "b/Tide Bites- Publisher's Pack 3 - Tide Bites, Book 5, 6.m4b", Title: "Tide Bites: Publisher's Pack 3 - Tide Bites, Book 5, 6", Series: "Tide Bites"}, false},
		{"packs",
			Book{FilePath: "a/Tidewater - Pack 2.m4b", Title: "Tidewater - Pack 2"},
			Book{FilePath: "b/Tidewater - Pack 3.m4b", Title: "Tidewater - Pack 3"}, false},
		{"no number, only the series is shared",
			Book{FilePath: "a/x.m4b", Title: "Tidewater - Glass Harbour", Series: "Tidewater"},
			Book{FilePath: "b/y.m4b", Title: "Night Falls - Tidewater", Series: "Tidewater"}, false},
		{"the first book has the name of the series",
			Book{FilePath: "a/x.m4b", Title: "Tidewater"},
			Book{FilePath: "b/y.m4b", Title: "Tidewater: Book 4", Series: "Tidewater"}, false},
		{"a copy of that first book",
			Book{FilePath: "a/x.m4b", Title: "Tidewater"},
			Book{FilePath: "b/y.m4b", Title: "Tidewater: Book 1", Series: "Tidewater"}, true},
		{"a copy without the number",
			Book{FilePath: "a/Ann Writer - Book 03 - Glass Harbour - Tidewater Series.m4b", Title: "Glass Harbour", Series: "Tidewater"},
			Book{FilePath: "b/Ann Writer - Glass Harbour.m4b", Title: "Glass Harbour: A Novel", Series: "Glass Harbour"}, true},
		{"a copy with a longer number",
			Book{FilePath: "a/Tidewater, Vol. 03 - Glass Harbour.m4b", Title: "Tidewater - Glass Harbour"},
			Book{FilePath: "b/Glass Harbour - Tidewater Series Book 3.m4b", Title: "Glass Harbour: Tidewater Series, Book 3"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, order := range [][2]Book{{tc.one, tc.two}, {tc.two, tc.one}} {
				f := newCopyFixture(t)
				first, second := order[0], order[1]
				for i, b := range []*Book{&first, &second} {
					b.FilePath, b.Author, b.Duration = f.put(t, b.FilePath, fmt.Sprint("bytes", i)), author, 40000+300*i
				}
				want := func(skip *ownershipSkip, when string) {
					t.Helper()
					if tc.copy {
						require.NotNil(t, skip, when)
						require.Equal(t, holdAlike, skip.hold)
					} else {
						require.Nil(t, skip, when)
					}
				}
				// Both on their way in: the claim alone decides.
				var idx listedTitles
				one := alikeQuery{files: []string{first.FilePath}, title: first.Title, author: author, series: first.Series, position: first.Position, seconds: first.Duration}
				two := alikeQuery{files: []string{second.FilePath}, title: second.Title, author: author, series: second.Series, position: second.Position, seconds: second.Duration}
				claimed := context.WithValue(context.Background(), listedTitlesKey{}, &idx)
				require.Nil(t, heldForClaim(claimed, one, nil))
				require.Equal(t, tc.copy, heldForClaim(claimed, two, nil) != nil, "in one run")

				ctx := withListedTitles(context.Background())
				require.Nil(t, f.save(t, ctx, first))
				if tc.copy {
					want(f.save(t, ctx, second), "after the first was saved")
				}
				want(f.save(t, withListedTitles(context.Background()), second), "beside a listed book")
			}
		})
	}
}

func TestSave_TheSameNewBookOnManyWorkers(t *testing.T) {
	f := newCopyFixture(t)
	ctx := withListedTitles(context.Background())
	var wg sync.WaitGroup
	var mu sync.Mutex
	in := 0
	for i := range 8 {
		// Half of them have the same bytes, half only the name and length.
		b := Book{FilePath: f.put(t, fmt.Sprintf("%d/Split Infinity.m4b", i), fmt.Sprint("bytes", i/2)), Title: "Split Infinity", Duration: 47317 + i}
		wg.Go(func() {
			skip, err := saveBookToDatabase(ctx, &b)
			if skip == nil && err == nil {
				mu.Lock()
				in++
				mu.Unlock()
			} else if !errors.Is(err, errFileOwnedByOtherBook) {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	require.Equal(t, 1, in)
}

func TestClaim_SameBytesWithoutALength(t *testing.T) {
	var idx listedTitles
	require.Nil(t, idx.claim(newClaim{path: "/a/1", hashes: []string{"x", "y"}}, nil))
	require.Nil(t, idx.claim(newClaim{path: "/a/1", hashes: []string{"x", "y"}}, nil), "a retried save")
	require.NotNil(t, idx.claim(newClaim{path: "/b/1", hashes: []string{"x", "y"}}, nil))
	require.Nil(t, idx.claim(newClaim{path: "/c/1", hashes: []string{"x", "z"}}, nil), "one shared file is no copy")
	require.Nil(t, idx.claim(newClaim{path: "/d/1", hashes: []string{""}}, nil))
}

func TestWithWorkName_ANameOfManyBooksIsNoWork(t *testing.T) {
	idx := listedTitles{works: map[string][]titleMatch{}}
	for i := range 4 {
		b := database.Book{ID: fmt.Sprint(i), Title: fmt.Sprintf("In Death - Book %d", i), Duration: new(40000 + 3000*i)}
		idx.addWorkLocked(&b, "")
		require.Equal(t, i < 3, len(idx.withWorkName([]string{"indeath"}, factsOf("In Death", "", "", 0))) > 0)
	}
	b := database.Book{ID: "whole", Title: "In Death", Duration: new(90000)}
	idx.addWorkLocked(&b, "")
	got := idx.withWorkName([]string{"indeath"}, factsOf("In Death", "", "", 0))
	require.Len(t, got, 1, "but it is that book's own title")
	require.Equal(t, "whole", got[0].id)
}

// An entry with no file, or one, is not filled with a book listed elsewhere,
// and is when there is none.
func TestStubIsNotFilledWithABookListedWhole(t *testing.T) {
	for _, own := range []int{0, 1} {
		for _, whole := range []bool{true, false} {
			t.Run(fmt.Sprintf("%d own files, whole elsewhere %t", own, whole), func(t *testing.T) {
				f := newCopyFixture(t)
				ctx := withListedTitles(context.Background())
				var files, there []string
				for i := range 4 {
					files = append(files, f.put(t, fmt.Sprintf("new/%02d - Hyperion.mp3", i+1), fmt.Sprint("part ", i)))
					there = append(there, f.put(t, fmt.Sprintf("lib/%02d.mp3", i+1), fmt.Sprint("part ", i)))
				}
				if whole {
					f.own(t, database.Book{Title: "Hyperion"}, there...)
				}
				f.own(t, database.Book{Title: "Hyperion", MarkedForDeletion: new(true)}, there...)
				// Without a row the entry stands at its folder.
				at, b := files[0], Book{FilePath: files[0], Title: "Hyperion", SegmentFiles: files}
				if own == 0 {
					b = directoryBook(files)
					at = b.FilePath
				}
				stub := f.own(t, database.Book{Title: "01", FilePath: at}, files[:own]...)
				skip, err := saveBookToDatabase(ctx, &b)
				if own == 0 && !whole {
					require.NoError(t, err)
					require.Nil(t, skip)
					return
				}
				require.NotNil(t, skip)
				if own == 1 {
					require.Equal(t, stub, skip.AppendTo)
				}
				tally := &OwnershipSkips{}
				require.True(t, handleOwnershipSkip(ctx, skip, tally, &FileFailures{}, nil, logger.New("test")))
				rows, err := f.store.GetBookFiles(stub)
				require.NoError(t, err)
				if whole {
					require.Len(t, rows, own)
					require.Equal(t, 1, tally.LeftAlone().StubBooks)
				} else {
					require.Len(t, rows, 4)
				}
			})
		}
	}
}

// A trashed book with the same bytes does not hide the listed one that only has
// the name and the length.
func TestStub_TheListedBookBesideATrashedCopy(t *testing.T) {
	f := newCopyFixture(t)
	p := f.put(t, "new/Spear of Destiny A LitRPG Adventure/Outlaws.mp3", "bytes")
	f.own(t, database.Book{Title: "Trashed", MarkedForDeletion: new(true)}, f.put(t, "old/x.mp3", "bytes"))
	f.own(t, database.Book{Title: "Spear of Destiny: Book 5", Duration: new(39954)}, f.put(t, "lib/y.mp3", "other"))
	stub, err := f.store.CreateBook(&database.Book{Title: "01", FilePath: p})
	require.NoError(t, err)
	ctx := withListedTitles(context.Background())
	m, err := alikeBook(ctx, getStore(), alikeQuery{files: []string{p}, title: "01", seconds: 40000, except: stub})
	require.NoError(t, err)
	require.NotNil(t, m)
	k, err := wholeElsewhere(ctx, getStore(), stub, []string{p}, nil)
	require.NoError(t, err)
	require.Nil(t, k, "without a length only the content is left, and the trash has it")
}

// The entry's own length and version group say nothing about another book.
func TestAlikeBook_NotTheEntryItself(t *testing.T) {
	f := newCopyFixture(t)
	p := f.put(t, "a/Retaliation.mp3", "r")
	group := new("vg")
	id := f.own(t, database.Book{Title: "Retaliation", Duration: new(39954), FilePath: p, VersionGroupID: group, IsPrimaryVersion: new(true)})
	f.own(t, database.Book{Title: "Retaliation", Duration: new(39954), VersionGroupID: group, IsPrimaryVersion: new(false)}, f.put(t, filepath.Join("b", "Retaliation.mp3"), "s"))
	stub, err := f.store.GetBookByID(id)
	require.NoError(t, err)
	ctx := withListedTitles(context.Background())
	q := alikeQuery{files: []string{p}, title: "Retaliation", seconds: 39954}
	m, err := alikeBook(ctx, getStore(), q)
	require.NoError(t, err)
	require.NotNil(t, m)
	q.except = stub
	m, err = alikeBook(ctx, getStore(), q)
	require.NoError(t, err)
	require.Nil(t, m)
}

// A scan of a file the book has a row for leaves the path alone while what it
// names is there, and follows the file once that is gone.
func TestRescanLeavesThePathOfABookThatIsStillThere(t *testing.T) {
	for _, tagged := range []bool{false, true} {
		for _, tc := range []struct {
			name, path string
			gone, move bool
			row        bool // the book has one for the file at its path too
		}{
			{name: "another file of the book", path: "a/Hush.m4b", row: true},
			{name: "a copy the book has no row for", path: "a/Hush.m4b", move: true},
			{name: "a file that is gone", path: "a/Hush.m4b", gone: true, move: true},
			{name: "the folder of the file", path: "b"},
			{name: "a folder the book has left", path: "c/", move: true},
		} {
			t.Run(fmt.Sprintf("%s, tagged %t", tc.name, tagged), func(t *testing.T) {
				f := newCopyFixture(t)
				own := f.put(t, "b/Hush.m4b", "own")
				f.put(t, "a/Hush.m4b", "other")
				f.put(t, "c/Year One.m4b", "year")
				path := filepath.Join(f.root, tc.path)
				id := f.own(t, database.Book{Title: "Hush", FilePath: path, FileSize: new(int64(77)), Format: "m4b"}, own)
				if tc.row {
					require.NoError(t, f.store.CreateBookFile(&database.BookFile{BookID: id, FilePath: path, TrackNumber: 2}))
				}
				if tc.gone {
					require.NoError(t, os.Remove(path))
				}
				b := Book{FilePath: own, Title: "Hush", Format: ".m4b", Duration: 1234}
				if tc.row {
					b.FilePath, b.SegmentFiles = own, []string{own, path}
				}
				if tagged {
					b.BookOrganizerID = id
				}
				require.Nil(t, f.save(t, context.Background(), b))
				got, err := f.store.GetBookByID(id)
				require.NoError(t, err)
				if tc.move {
					require.Equal(t, own, got.FilePath)
					return
				}
				require.Equal(t, path, got.FilePath)
				require.Equal(t, int64(77), *got.FileSize, "nor what describes the file there")
			})
		}
	}
}

func TestAlikeBook_NamesThatNeedALook(t *testing.T) {
	f := newCopyFixture(t)
	author, err := f.store.CreateAuthor("Troy Osgood")
	require.NoError(t, err)
	listed := func(title string, sec int) string {
		return f.own(t, database.Book{Title: title, AuthorID: &author.ID, Duration: &sec}, f.put(t, "lib/"+title+"/"+title+".m4b", title))
	}
	riot, twice, atopia := listed("Warbreakers Riot", 63917), listed("Kingdom Online", 22087), listed("The Atopia Chronicles", 51488)
	for _, tc := range []struct {
		name, want string
		q          alikeQuery
	}{
		{"the title among the authors", riot, alikeQuery{files: []string{f.put(t, "a/x.m4b", "1")}, title: "Warbreakers Riot", author: "Warbreakers Riot, Troy Osgood", seconds: 64359}},
		{"the organizer's copy of a part", atopia, alikeQuery{files: []string{f.put(t, "b/The Atopia Chronicles_copy1/1.mp3", "2"), f.put(t, "b/The Atopia Chronicles_copy1/2.mp3", "3")}, title: "The Atopia Chronicles", author: "Troy Osgood"}},
		{"the same mark, another author", "", alikeQuery{files: []string{f.put(t, "c/Kingdom Online_copy1.m4b", "4")}, title: "Kingdom Online", author: "Jane Roe", seconds: 9000}},
		{"the title of the book in that place", twice, alikeQuery{files: []string{f.put(t, "d/Kingdom Online_copy1.m4b", "5")}, title: "Kingdom Online", author: "Troy Osgood", seconds: 9000}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, err := alikeBook(withListedTitles(context.Background()), getStore(), tc.q)
			require.NoError(t, err)
			if tc.want == "" {
				require.Nil(t, m)
				return
			}
			require.NotNil(t, m)
			require.Equal(t, tc.want, m.id)
		})
	}
}

// A whole-book file beside its chapters comes in only as a version of the book
// that has the chapters. Without one it is a book like any other.
func TestSave_WholeFileBesideChapters(t *testing.T) {
	for _, chaptersStored := range []bool{false, true} {
		t.Run(fmt.Sprintf("chapters stored %t", chaptersStored), func(t *testing.T) {
			f := newCopyFixture(t)
			listed := f.own(t, database.Book{Title: "Wind and Truth", Duration: new(226113)}, f.put(t, "lib/Wind and Truth.m4b", "listed"))
			whole := f.put(t, "shelf/Wind and Truth.m4b", "another rip")
			chapters := []string{f.put(t, "shelf/Wind and Truth - 01.mp3", "1"), f.put(t, "shelf/Wind and Truth - 02.mp3", "2")}
			if chaptersStored {
				f.own(t, database.Book{Title: "Wind and Truth", Duration: new(226110)}, chapters...)
			}
			skip := f.save(t, withListedTitles(context.Background()), Book{FilePath: whole, Title: "Wind and Truth", Format: ".m4b", Duration: 226113, copyPaths: chapters})
			if !chaptersStored {
				require.NotNil(t, skip)
				require.Equal(t, holdAlike, skip.hold)
				require.Equal(t, []string{listed}, skip.Owners)
				return
			}
			require.Nil(t, skip)
			got, err := f.store.GetBookByFilePath(whole)
			require.NoError(t, err)
			require.NotNil(t, got)
			require.NotEmpty(t, got.VersionGroupID)
		})
	}
}

// A listed book in a folder with another book's files re-reads their rows, but
// not those of a trashed book.
func TestScan_SharedFolderLeavesTheTrashedBookAlone(t *testing.T) {
	for _, trashed := range []bool{false, true} {
		t.Run(fmt.Sprintf("trashed %t", trashed), func(t *testing.T) {
			f := newCopyFixture(t)
			p := f.put(t, "shelf/Small Favor - 01.mp3", "one")
			other := f.own(t, database.Book{Title: "Small Favor", FilePath: filepath.Join(f.root, "gone"), MarkedForDeletion: &trashed}, p)
			require.NoError(t, os.WriteFile(p, []byte("one, tagged anew"), 0o644))
			require.NoError(t, os.Chtimes(p, time.Now(), time.Now().Add(-1000*time.Hour)))
			before, rowsBefore := f.snapshot(t, other)
			dir := filepath.Dir(p)
			f.own(t, database.Book{Title: "Small Favor", FilePath: dir})
			createBookFilesForBook(dir, nil, logger.New("test"), normalizeToDirectory)
			writeBackSegmentScanCache(dir, []string{p}, logger.New("test"))
			after, rows := f.snapshot(t, other)
			require.Len(t, rows, 1)
			if trashed {
				require.Equal(t, before, after)
				require.Equal(t, rowsBefore, rows)
				return
			}
			require.Equal(t, int64(len("one, tagged anew")), rows[0].FileSize)
			require.NotNil(t, rows[0].LastScanMtime)
		})
	}
}

// Content links a new book to an old one as its version, but never to one in
// the trash.
func TestLinkVersionGroup_NotATrashedBook(t *testing.T) {
	for _, trashed := range []bool{false, true} {
		f := newCopyFixture(t)
		id := f.own(t, database.Book{MarkedForDeletion: &trashed}, f.put(t, "a/Hush.m4b", "a"))
		before, _ := f.snapshot(t, id)
		_, ok := linkVersionGroup(id, "vg-1", true)
		require.Equal(t, !trashed, ok)
		after, _ := f.snapshot(t, id)
		require.Equal(t, trashed, after.VersionGroupID == nil)
		if trashed {
			require.Equal(t, before, after)
		}
	}
}

// A row can stay flagged missing after its file is back. The file still counts:
// for what a book owns and for what the library already has.
func TestFlaggedMissingButThere(t *testing.T) {
	for _, there := range []bool{true, false} {
		t.Run(fmt.Sprintf("there %t", there), func(t *testing.T) {
			f := newCopyFixture(t)
			flag := func(id, path string) {
				rows, err := f.store.GetBookFiles(id)
				require.NoError(t, err)
				for _, r := range rows {
					if r.FilePath == path {
						r.Missing = true
						require.NoError(t, f.store.UpdateBookFile(r.ID, &r))
					}
				}
				if !there {
					require.NoError(t, os.Remove(path))
				}
			}
			one, two := f.put(t, "lib/Hush - 01.mp3", "one"), f.put(t, "lib/Hush - 02.mp3", "two")
			hush := f.own(t, database.Book{Title: "Hush", FilePath: filepath.Dir(one)}, one, two)
			flag(hush, two)
			v, err := checkFileOwnership(&Book{FilePath: one, Title: "Hush"})
			require.NoError(t, err)
			require.Equal(t, there, v.skip, v.reason)

			dune := f.put(t, "lib2/Dune.m4b", "dune")
			id := f.own(t, database.Book{Title: "Dune", Duration: new(40000)}, dune)
			flag(id, dune)
			skip := f.save(t, withListedTitles(context.Background()), Book{FilePath: f.put(t, "new/Dune again.m4b", "dune"), Title: "Dune again"})
			require.Equal(t, there, skip != nil)
		})
	}
}
