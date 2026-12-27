// file: internal/scanner/arrivals_test.go
// guid: fc18bb94-43b9-4285-ad54-f47c02663255

package scanner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// arrivalCase is a folder on disk: the book's files, then the arrivals. A
// file's text is its content; its length is given apart.
type arrivalFile struct {
	path, content string
	length        int
	gone          bool
	// flagged sets the row's missing flag, whatever the disk says.
	flagged bool
}

func sortCase(t *testing.T, own, arrived []arrivalFile) (add []string, held map[string]heldArrival) {
	t.Helper()
	root := t.TempDir()
	lengths := map[string]int{}
	var rows []database.BookFile
	var files []string
	put := func(f arrivalFile) string {
		p := filepath.Join(root, f.path)
		lengths[p] = f.length
		if !f.gone {
			require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
			require.NoError(t, os.WriteFile(p, []byte(f.content), 0o644))
		}
		return p
	}
	for _, f := range own {
		p := put(f)
		r := database.BookFile{FilePath: p, FileSize: int64(len(f.content)), Missing: f.flagged}
		if f.length > 0 {
			require.NoError(t, r.SetMeasuredDuration(f.length))
		}
		rows = append(rows, r)
	}
	for _, f := range arrived {
		files = append(files, put(f))
	}
	add, list, err := sortArrivals(rows, files, arrivalProbe{hash: ComputeFileHash, length: func(p string) int { return lengths[p] }})
	require.NoError(t, err)
	held = map[string]heldArrival{}
	for _, h := range list {
		rel, err := filepath.Rel(root, h.path)
		require.NoError(t, err)
		held[rel] = h
	}
	for i := range add {
		add[i], _ = filepath.Rel(root, add[i])
	}
	return add, held
}

func TestSortArrivals(t *testing.T) {
	const hour = 3600
	for _, tc := range []struct {
		name         string
		own, arrived []arrivalFile
		repeats      []string // held back for certain
		unsure       []string // held back and reported as possibly new
	}{
		{name: "the same bytes under any name",
			own:     []arrivalFile{{path: "Hush/Hush - 01.mp3", content: "one", length: 500}, {path: "Hush/Hush - 02.mp3", content: "two!", length: 500}},
			arrived: []arrivalFile{{path: "Hush/track.mp3", content: "two!", length: 500}},
			repeats: []string{"Hush/track.mp3"}},
		{name: "a copy with other tags: name and length",
			own:     []arrivalFile{{path: "Hush/Hush.m4b", content: "audio", length: 9 * hour}},
			arrived: []arrivalFile{{path: "Hush/Hush_copy1.m4b", content: "audio+tags", length: 9*hour + 1}},
			repeats: []string{"Hush/Hush_copy1.m4b"}},
		{name: "real new parts, all cut to one length",
			own:     []arrivalFile{{path: "Hush/001.mp3", content: "a", length: 180}},
			arrived: []arrivalFile{{path: "Hush/002.mp3", content: "b", length: 180}, {path: "Hush/003.mp3", content: "c", length: 180}}},
		{name: "long parts of one length",
			own:     []arrivalFile{{path: "Hush/Part 1.mp3", content: "a", length: hour}},
			arrived: []arrivalFile{{path: "Hush/Part 2.mp3", content: "b", length: hour}}},
		{name: "Track 01 of disc 2 is not Track 01 of disc 1, whatever its length",
			own:     []arrivalFile{{path: "Hush/Disc 1/Track 01.mp3", content: "a", length: 600}},
			arrived: []arrivalFile{{path: "Hush/Disc 2/Track 01.mp3", content: "b", length: 600}}},
		{name: "the disc number in the file name",
			own:     []arrivalFile{{path: "Hush/Disk 1 Part 01 of 19.mp3", content: "a", length: 600}},
			arrived: []arrivalFile{{path: "Hush/Disk 2 Part 01 of 20.mp3", content: "b", length: 600}}},
		{name: "the same number and length under another name",
			own:     []arrivalFile{{path: "Hush/01 - Intro.mp3", content: "a", length: 600}},
			arrived: []arrivalFile{{path: "Hush/01.mp3", content: "aa", length: 600}},
			unsure:  []string{"Hush/01.mp3"}},
		{name: "the same name, another format, another length",
			own:     []arrivalFile{{path: "Hush/Hush.m4b", content: "a", length: 9 * hour}},
			arrived: []arrivalFile{{path: "Hush/Hush.mp3", content: "aa", length: 5 * hour}},
			unsure:  []string{"Hush/Hush.mp3"}},
		{name: "a copy whose length cannot be read",
			own:     []arrivalFile{{path: "Hush/Hush - 01.m4b", content: "a", length: 600}},
			arrived: []arrivalFile{{path: "Hush/Hush - 01_copy1.m4b", content: "aa"}},
			unsure:  []string{"Hush/Hush - 01_copy1.m4b"}},
		{name: "as long as the only file, under a longer name",
			own:     []arrivalFile{{path: "Hush/Hush 2.m4b", content: "a", length: 9 * hour}},
			arrived: []arrivalFile{{path: "Hush/Hush 2 - Jeph Loeb.m4b", content: "aa", length: 9 * hour}},
			unsure:  []string{"Hush/Hush 2 - Jeph Loeb.m4b"}},
		{name: "beside a file whose row is wrongly flagged missing",
			own:     []arrivalFile{{path: "Hush/Hush.m4b", content: "a", length: 9*hour + 8, flagged: true}},
			arrived: []arrivalFile{{path: "Hush/Hush - Jeph Loeb.m4b", content: "aa", length: 9 * hour}},
			unsure:  []string{"Hush/Hush - Jeph Loeb.m4b"}},
		{name: "beside a row flagged missing whose file is gone",
			own:     []arrivalFile{{path: "Hush/Hush.m4b", content: "a", length: 9 * hour, flagged: true, gone: true}},
			arrived: []arrivalFile{{path: "Hush/Hush - Jeph Loeb.m4b", content: "aa", length: 9 * hour}}},
		{name: "a short file as long as the only file says nothing",
			own:     []arrivalFile{{path: "Hush/Opening.mp3", content: "a", length: 60}},
			arrived: []arrivalFile{{path: "Hush/Credits.mp3", content: "aa", length: 60}}},
		{name: "the whole book encoded anew, under a longer name",
			own:     []arrivalFile{{path: "Hush/Hush - Jeph Loeb - read by narrator.m4b", content: "a", length: 33766}},
			arrived: []arrivalFile{{path: "Hush/Hush.m4b", content: "aa", length: 33986}},
			unsure:  []string{"Hush/Hush.m4b"}},
		{name: "a third copy beside two",
			own:     []arrivalFile{{path: "Hush/Hush.m4b", content: "a", length: 11673}, {path: "Hush/Hush - Loeb.m4b", content: "aa", length: 11674}},
			arrived: []arrivalFile{{path: "Hush/Hush - Loeb - read by narrator.m4b", content: "aaa", length: 11673}},
			unsure:  []string{"Hush/Hush - Loeb - read by narrator.m4b"}},
		{name: "one part again without its number, and a real next part",
			own:     []arrivalFile{{path: "Hush/Hush - 01.m4b", content: "a", length: 4546}, {path: "Hush/Hush - 02.m4b", content: "aa", length: 4335}},
			arrived: []arrivalFile{{path: "Hush/Hush.m4b", content: "aaa", length: 4400}, {path: "Hush/Hush - 03.m4b", content: "aaaa", length: 4335}},
			unsure:  []string{"Hush/Hush.m4b"}},
		{name: "another book beside numbered parts",
			own:     []arrivalFile{{path: "Fate/Fate Part1.mp3", content: "a", length: 24584}, {path: "Fate/Fate Part2.mp3", content: "aa", length: 22131}},
			arrived: []arrivalFile{{path: "Fate/Conviction - Unknown Author.m4b", content: "aaa", length: 33338}},
			unsure:  []string{"Fate/Conviction - Unknown Author.m4b"}},
		{name: "long parts with a name each, about one length",
			own:     []arrivalFile{{path: "Hush/Gotham.mp3", content: "a", length: hour}},
			arrived: []arrivalFile{{path: "Hush/Metropolis.mp3", content: "aa", length: hour + 20}}},
		{name: "the whole book beside its chapters",
			own: []arrivalFile{{path: "Hush/Hush - 01.mp3", content: "a", length: hour}, {path: "Hush/Hush - 02.mp3", content: "bb", length: hour},
				{path: "Hush/Hush - 03.mp3", content: "ccc", length: hour}},
			arrived: []arrivalFile{{path: "Hush/Hush.m4b", content: "dddd", length: 3*hour + 20}},
			unsure:  []string{"Hush/Hush.m4b"}},
		{name: "a row whose file is gone holds nothing back",
			own:     []arrivalFile{{path: "Hush/old.mp3", content: "a", length: hour, gone: true}},
			arrived: []arrivalFile{{path: "Hush/old_copy1.mp3", content: "a", length: hour}}},
		{name: "two copies that arrive together: the first is new",
			own:     []arrivalFile{{path: "Hush/Hush - 01.mp3", content: "a", length: 600}},
			arrived: []arrivalFile{{path: "Hush/Hush - 02_copy1.mp3", content: "bbb", length: 700}, {path: "Hush/Hush - 02.mp3", content: "bb", length: 700}},
			repeats: []string{"Hush/Hush - 02_copy1.mp3"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			add, held := sortCase(t, tc.own, tc.arrived)
			want := map[string]bool{}
			for _, p := range tc.repeats {
				want[p] = false
			}
			for _, p := range tc.unsure {
				want[p] = true
			}
			var wantAdd []string
			for _, f := range tc.arrived {
				if _, ok := want[f.path]; !ok {
					wantAdd = append(wantAdd, f.path)
				}
			}
			require.ElementsMatch(t, wantAdd, add)
			got := map[string]bool{}
			for p, h := range held {
				got[p] = h.unsure
			}
			require.Equal(t, want, got)
		})
	}
}

// Only files of equal size are hashed: a scan must not read a library again.
func TestSortArrivals_HashesOnlyOnEqualSize(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		p := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
		return p
	}
	rows := []database.BookFile{{FilePath: write("01.mp3", "a")}, {FilePath: write("02.mp3", "bbb"), FileHash: "stored"}}
	var hashed []string
	probe := arrivalProbe{length: func(string) int { return 0 }, hash: func(p string) (string, error) {
		hashed = append(hashed, filepath.Base(p))
		return "of " + p, nil
	}}
	_, _, err := sortArrivals(rows, []string{write("03.mp3", "cc")}, probe)
	require.NoError(t, err)
	require.Empty(t, hashed)
	_, _, err = sortArrivals(rows, []string{write("04.mp3", "ddd")}, probe)
	require.NoError(t, err)
	require.Equal(t, []string{"04.mp3"}, hashed, "the book's file has a stored hash")

	// A file that cannot be read is not judged: the caller fails this book.
	probe.hash = func(string) (string, error) { return "", errors.New("unreadable") }
	_, _, err = sortArrivals(rows, []string{write("05.mp3", "eee")}, probe)
	require.Error(t, err)
}

func TestScan_RepeatIsNotAddedToItsBook(t *testing.T) {
	f := newTrashedOwnerFixture(t)
	one, two := f.file(t, "Hush - 01.mp3"), f.file(t, "Hush - 02.mp3")
	id := f.book(t, database.Book{Title: "Hush", FilePath: f.dir}, one)
	data, err := os.ReadFile(one)
	require.NoError(t, err)
	again := filepath.Join(f.dir, "Hush - 01_copy1.mp3")
	require.NoError(t, os.WriteFile(again, data, 0o644))

	skips := &OwnershipSkips{}
	se := &ownershipSkip{Path: f.dir, Owners: []string{id}, AppendTo: id, Unowned: []string{two, again}}
	require.True(t, handleOwnershipSkip(context.Background(), se, skips, &FileFailures{}, nil, logger.New("test")))

	_, rows := f.snapshot(t, id)
	var paths []string
	for _, r := range rows {
		paths = append(paths, r.FilePath)
	}
	require.ElementsMatch(t, []string{one, two}, paths, "the new part is added, the copy is not")
	require.Equal(t, 1, skips.LeftAlone().Repeats)

	// Nothing but repeats: the book is not touched at all.
	book, before := f.snapshot(t, id)
	se = &ownershipSkip{Path: f.dir, Owners: []string{id}, AppendTo: id, Unowned: []string{again}}
	require.True(t, handleOwnershipSkip(context.Background(), se, skips, &FileFailures{}, nil, logger.New("test")))
	after, rowsAfter := f.snapshot(t, id)
	require.Equal(t, book, after)
	require.Equal(t, before, rowsAfter)
}

func TestHoldRepeats_AnImportByHandAddsALookalike(t *testing.T) {
	f := newTrashedOwnerFixture(t)
	one := f.file(t, "Hush.mp3")
	id := f.book(t, database.Book{Title: "Hush", FilePath: f.dir}, one)
	data, err := os.ReadFile(one)
	require.NoError(t, err)
	alike, same := filepath.Join(f.dir, "Hush.m4b"), filepath.Join(f.dir, "again.mp3")
	require.NoError(t, os.WriteFile(alike, append(data, "more"...), 0o644))
	require.NoError(t, os.WriteFile(same, data, 0o644))

	se := &ownershipSkip{AppendTo: id, Unowned: []string{alike, same}}
	require.NoError(t, holdRepeats(context.Background(), se, nil))
	require.Empty(t, se.Unowned)
	require.Len(t, se.held, 2)

	se = &ownershipSkip{AppendTo: id, Unowned: []string{alike, same}}
	require.NoError(t, holdRepeats(WithPersonalImport(context.Background()), se, nil))
	require.Equal(t, []string{alike}, se.Unowned)
	require.Len(t, se.held, 1, "an exact repeat is held back even then")
	require.False(t, se.held[0].unsure)
}

func TestLookalikesAreNamedInTheTally(t *testing.T) {
	c := &OwnershipSkips{}
	c.Record(logger.New("test"), &ownershipSkip{AppendTo: "b", held: []heldArrival{{path: "/x/a.mp3", unsure: true}, {path: "/x/b.mp3"}}})
	got := c.LeftAlone()
	require.Equal(t, LeftAlone{Repeats: 1, Lookalikes: 1, Held: []string{"/x/a.mp3"}}, got)
	require.True(t, got.Any())
	require.Zero(t, c.Total(), "the scanned book itself was not refused")
}

// promotionFixture is a library folder and an import folder, with a book stored
// in the import folder and the same bytes found in the library folder.
type promotionFixture struct {
	trashedOwnerFixture
	library, imports, stored, found string
}

func newPromotionFixture(t *testing.T, content string) promotionFixture {
	f := promotionFixture{trashedOwnerFixture: newTrashedOwnerFixture(t)}
	base := t.TempDir()
	f.library, f.imports = filepath.Join(base, "library"), filepath.Join(base, "imports")
	f.stored, f.found = filepath.Join(f.imports, "Hush.mp3"), filepath.Join(f.library, "Jeph Loeb", "Hush", "Hush.mp3")
	for _, p := range []string{f.stored, f.found} {
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
	}
	libroot.SetForTest(t, f.library)
	return f
}

func (f promotionFixture) add(t *testing.T, b database.Book) string {
	t.Helper()
	h, err := ComputeFileHash(f.found)
	require.NoError(t, err)
	b.Title, b.FilePath, b.FileHash = "Hush", f.stored, new(h)
	return f.book(t, b, f.stored)
}

func (f promotionFixture) save(t *testing.T) (*ownershipSkip, error) {
	t.Helper()
	return saveBookToDatabase(context.Background(), &Book{FilePath: f.found, Title: "Hush", Format: ".mp3"})
}

func TestSave_ACopyInTheLibraryDoesNotTakeItsBooksPath(t *testing.T) {
	for _, linked := range []bool{false, true} {
		f := newPromotionFixture(t, "audio")
		b := database.Book{}
		if linked {
			b.VersionGroupID, b.IsPrimaryVersion = new("vg-1"), new(true)
		}
		id := f.add(t, b)
		before, rows := f.snapshot(t, id)

		skip, err := f.save(t)

		require.ErrorIs(t, err, errFileOwnedByOtherBook)
		require.True(t, skip.copyKept)
		after, rowsAfter := f.snapshot(t, id)
		require.Equal(t, before, after, "linked=%v", linked)
		require.Equal(t, rows, rowsAfter)
		require.Equal(t, []string{id}, f.ids(t), "no second book, linked=%v", linked)
	}
}

func TestSave_AMovedFileIsStillFollowed(t *testing.T) {
	f := newPromotionFixture(t, "audio")
	id := f.add(t, database.Book{})
	require.NoError(t, os.WriteFile(filepath.Join(f.imports, "other.mp3"), []byte("x"), 0o644))
	require.NoError(t, os.Remove(f.stored))

	_, err := f.save(t)

	require.NoError(t, err)
	got, _ := f.snapshot(t, id)
	require.Equal(t, f.found, got.FilePath)
	require.Equal(t, []string{id}, f.ids(t))
}

// An import folder that is not mounted is an empty folder: every path in it
// reads as "does not exist".
func TestSave_AnUnmountedFolderIsNotAMove(t *testing.T) {
	f := newPromotionFixture(t, "audio")
	id := f.add(t, database.Book{})
	config.SetForTest(func(c *config.Config) { c.ITunes.MediaRoot = f.imports })
	require.Contains(t, config.ConfiguredScanRoots(), f.imports, "fixture: the import folder must be a configured root")
	require.NoError(t, os.Remove(f.stored))
	before, _ := f.snapshot(t, id)

	_, err := f.save(t)

	require.ErrorIs(t, err, errRootUnavailable)
	after, _ := f.snapshot(t, id)
	require.Equal(t, before, after)
	require.Equal(t, []string{id}, f.ids(t))
}

// A trashed book without file rows at the scanned path used to be updated.
func TestScan_TrashedBookWithoutRowsIsNotWritten(t *testing.T) {
	f := newTrashedOwnerFixture(t)
	p := f.file(t, "Hush.mp3")
	id := f.book(t, database.Book{Title: "Hush", FilePath: p, MarkedForDeletion: new(true)})
	before, _ := f.snapshot(t, id)

	left := f.run(t).LeftAlone()

	after, rows := f.snapshot(t, id)
	require.Equal(t, before, after)
	require.Empty(t, rows)
	require.Empty(t, f.ids(t), "no live book")
	require.Equal(t, 1, left.Files)
	require.Zero(t, left.NewHeld)
}

// A live book owns the file, but a trashed one is stored at its path.
func TestScan_LiveOwnerAtATrashedBooksPath(t *testing.T) {
	f := newTrashedOwnerFixture(t)
	p := f.file(t, "Hush.mp3")
	live := f.book(t, database.Book{Title: "Hush", FilePath: f.dir}, p)
	trashed := f.book(t, database.Book{Title: "Hush", FilePath: p, MarkedForDeletion: new(true)})
	liveBefore, liveRows := f.snapshot(t, live)
	trashedBefore, _ := f.snapshot(t, trashed)

	f.run(t)

	liveAfter, liveRowsAfter := f.snapshot(t, live)
	trashedAfter, rows := f.snapshot(t, trashed)
	require.Equal(t, trashedBefore, trashedAfter)
	require.Empty(t, rows)
	require.Equal(t, liveBefore, liveAfter)
	require.Equal(t, liveRows, liveRowsAfter)
	require.Equal(t, []string{live}, f.ids(t))
}

func TestPartNameOf(t *testing.T) {
	a, b := partNameOf("/b/Hush/Hush - 01_copy1.MP3"), partNameOf("/b/Hush/hush - 01.m4b")
	require.Equal(t, a, b)
	require.Equal(t, []int{1}, a.numbers)
	require.False(t, strings.Contains(a.text, "copy"))
}
