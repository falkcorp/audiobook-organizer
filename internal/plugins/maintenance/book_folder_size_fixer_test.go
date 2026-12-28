// file: internal/plugins/maintenance/book_folder_size_fixer_test.go
// guid: a4e81c37-5b29-4f06-9d72-1c3b0e7fa658

package maintenance

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/repairrun"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
)

// bfsLibrary is a library of multi-file Batman books with their files on disk.
type bfsLibrary struct {
	t    *testing.T
	st   *database.PebbleStore
	root string
}

func newBFSLibrary(t *testing.T) *bfsLibrary {
	t.Helper()
	st, err := database.NewPebbleStoreInMemory(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	return &bfsLibrary{t: t, st: st, root: t.TempDir()}
}

// bfsSize is the size of file i of a book: each differs.
func bfsSize(i int) int64 { return int64(1000 + i) }

// book adds a book of n files in its own folder, stored as the scan stores it.
// damaged then gives it the first file's path and size, as the old rescan did.
func (l *bfsLibrary) book(title string, n int, damaged bool) (id, dir string) {
	l.t.Helper()
	dir = filepath.Join(l.root, title)
	require.NoError(l.t, os.MkdirAll(dir, 0o755))
	b, err := l.st.CreateBook(&database.Book{Title: title, FilePath: dir, Format: "mp3"})
	require.NoError(l.t, err)
	l.files(b.ID, dir, title, n)
	if damaged {
		l.damage(b.ID, dir, title)
	}
	return b.ID, dir
}

func (l *bfsLibrary) damage(id, dir, title string) {
	l.t.Helper()
	size := bfsSize(1)
	_, err := l.st.ModifyBook(id, func(cur *database.Book) error {
		cur.FilePath, cur.FileSize = filepath.Join(dir, title+" 01.mp3"), &size
		return nil
	})
	require.NoError(l.t, err)
}

func (l *bfsLibrary) files(bookID, dir, name string, n int) {
	l.t.Helper()
	for i := 1; i <= n; i++ {
		path := filepath.Join(dir, fmt.Sprintf("%s %02d.mp3", name, i))
		require.NoError(l.t, os.WriteFile(path, []byte("audio"), 0o600))
		sec := 600 + 100*i
		require.NoError(l.t, l.st.CreateBookFile(&database.BookFile{BookID: bookID, FilePath: path,
			FileSize: bfsSize(i), TrackNumber: i, Duration: &sec, Format: "mp3", FileHash: fmt.Sprintf("%s-%d", name, i)}))
	}
}

func (l *bfsLibrary) get(id string) *database.Book {
	l.t.Helper()
	b, err := l.st.GetBookByID(id)
	require.NoError(l.t, err)
	require.NotNil(l.t, b)
	require.NotNil(l.t, b.FileSize)
	return b
}

func (l *bfsLibrary) plan(f *bookFolderSizeFixer) (*repairs.PlanResult, map[string]repairs.Row) {
	l.t.Helper()
	res, err := repairrun.Plan(context.Background(), f, nil, repairrun.Deps{Guard: l.st})
	require.NoError(l.t, err)
	rows := map[string]repairs.Row{}
	for _, r := range res.Rows {
		rows[r.RowID] = r
	}
	return res, rows
}

const bfsThree = int64(1001 + 1002 + 1003)

func TestBookFolderSizeFixer(t *testing.T) {
	l := newBFSLibrary(t)
	f := newBookFolderSizeFixer(&Plugin{deps: fakeDeps{store: l.st}})
	damaged, dir := l.book("Hush", 3, true)
	healthy, _ := l.book("Year One", 3, false)
	single, _ := l.book("Ego", 1, true)
	withSub, subDir := l.book("Knightfall", 3, true)
	require.NoError(t, os.Mkdir(filepath.Join(subDir, "Another Book"), 0o755))
	shared, sharedDir := l.book("Dark Victory", 3, true)
	guest, err := l.st.CreateBook(&database.Book{Title: "The Cult", FilePath: filepath.Join(sharedDir, "The Cult 01.mp3")})
	require.NoError(t, err)
	l.files(guest.ID, sharedDir, "The Cult", 1)
	stale, _ := l.book("The Long Halloween", 3, true)

	res, rows := l.plan(f)
	require.Len(t, rows, 4)
	require.NotContains(t, rows, healthy)
	require.NotContains(t, rows, single)
	require.Equal(t, bfsClassFolder, rows[damaged].Class)
	require.Equal(t, map[string]string{"file_path": dir, "file_size": fmt.Sprint(bfsThree)}, rows[damaged].Proposed)
	for _, id := range []string{withSub, shared} {
		require.Equal(t, bfsClassSize, rows[id].Class, "a folder that holds something else is not claimed")
		require.Equal(t, rows[id].Current["file_path"], rows[id].Proposed["file_path"], "the path stays, and the row says so")
	}

	// Another writer moved this one after the plan.
	_, err = l.st.ModifyBook(stale, func(b *database.Book) error { b.FilePath = "/elsewhere/01.mp3"; return nil })
	require.NoError(t, err)

	const opID = "op-bfs"
	w := repairs.NewWriter(l.st, l.st, f.ID(), "bulk_update", "repairs-").WithJournal(l.st, l.st, opID)
	out, err := repairrun.Apply(context.Background(), f, res, "plan-1", []string{damaged, withSub, shared, stale}, repairrun.Deps{Guard: l.st, Writer: w, OpID: opID})
	require.NoError(t, err)
	require.Equal(t, 3, out.Applied, "%v", out.ByOutcome)
	require.Equal(t, 1, out.ByOutcome[repairs.OutcomeChangedSincePlan], "%v", out.ByOutcome)

	require.Equal(t, dir, l.get(damaged).FilePath)
	require.Equal(t, filepath.Join(subDir, "Knightfall 01.mp3"), l.get(withSub).FilePath)
	require.Equal(t, filepath.Join(sharedDir, "Dark Victory 01.mp3"), l.get(shared).FilePath)
	for _, id := range []string{damaged, withSub, shared} {
		require.Equal(t, bfsThree, *l.get(id).FileSize)
	}
	require.Equal(t, bfsSize(1), *l.get(stale).FileSize)

	changes, err := l.st.GetOperationChanges(opID)
	require.NoError(t, err)
	require.Len(t, changes, 1, "one path changed")
	require.Equal(t, undo.ChangeTypeBookPathUpdate, changes[0].ChangeType)
	require.Equal(t, damaged, changes[0].BookID)

	_, rows = l.plan(f)
	require.NotContains(t, rows, damaged, "a repaired book is not listed again")
}

// A book that holds itself twice also shows one file's size, but its files' sum
// is no better.
func TestBookFolderSizeDoubt(t *testing.T) {
	file := func(name string, track, sec int, size int64) database.BookFile {
		return database.BookFile{FilePath: "/b/" + name, TrackNumber: track, Duration: &sec, FileSize: size}
	}
	gone := file("2.mp3", 2, 900, 900)
	gone.Missing = true
	for name, tc := range map[string]struct {
		files []database.BookFile
		sure  bool
	}{
		"parts":                 {[]database.BookFile{file("1.mp3", 1, 900, 900), file("2.mp3", 2, 700, 700), file("3.mp3", 3, 800, 800)}, true},
		"parts of equal length": {[]database.BookFile{file("1.mp3", 1, 900, 900), file("2.mp3", 2, 900, 900), file("3.mp3", 3, 900, 900)}, true},
		"two uneven parts":      {[]database.BookFile{file("1.m4b", 1, 51246, 882), file("2.m4b", 2, 59132, 854)}, true},
		"credits and the book":  {[]database.BookFile{file("0.mp3", 0, 30, 1), file("1.mp3", 1, 9000, 90), file("2.mp3", 2, 40, 1)}, true},
		"two near-even parts":   {[]database.BookFile{file("1.mp3", 1, 23572, 94290), file("2.mp3", 1, 23780, 95120)}, true},
		"unnumbered parts":      {[]database.BookFile{file("1.mp3", 1, 300, 160), file("2.mp3", 1, 300, 170), file("3.mp3", 1, 300, 171)}, true},
		"a long copy": {[]database.BookFile{file("a.m4b", 1, 46124, 734), file("b.m4b", 2, 46124, 734),
			file("c.m4b", 3, 47792, 761)}, false},
		"the whole and more": {[]database.BookFile{file("0.mp3", 1, 60000, 500), file("1.mp3", 2, 20000, 200), file("2.mp3", 3, 21000, 210)}, false},
		"two copies":         {[]database.BookFile{file("a.m4b", 0, 44413, 3574), file("b.m4b", 0, 44413, 3575)}, false},
		"two formats":        {[]database.BookFile{file("a.m4b", 1, 9000, 900), file("b.mp3", 2, 5000, 300)}, false},
		"whole beside parts": {[]database.BookFile{file("a.mp3", 0, 1600, 160), file("1.mp3", 1, 900, 90), file("2.mp3", 2, 700, 70)}, false},
		"every track twice": {[]database.BookFile{file("1.mp3", 1, 900, 90), file("2.mp3", 2, 700, 70),
			file("1b.mp3", 1, 901, 95), file("2b.mp3", 2, 700, 75)}, false},
		"a missing file": {[]database.BookFile{file("1.mp3", 1, 500, 500), gone}, false},
		"no length":      {[]database.BookFile{file("1.mp3", 1, 500, 500), {FilePath: "/b/2.mp3", FileSize: 9}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.sure, bfsDoubt(tc.files) == "", bfsDoubt(tc.files))
		})
	}
}

func TestBookFolderSizeFixer_ListsDoubtfulBooksApart(t *testing.T) {
	l := newBFSLibrary(t)
	f := newBookFolderSizeFixer(&Plugin{deps: fakeDeps{store: l.st}})
	id, dir := l.book("Hush", 3, false)
	files, err := l.st.GetBookFiles(id)
	require.NoError(t, err)
	files[2].Duration = nil
	require.NoError(t, l.st.UpdateBookFile(files[2].ID, &files[2]))
	l.damage(id, dir, "Hush") // last: a file update recomputes the book's size
	_, rows := l.plan(f)
	require.Equal(t, bfsClassCheck, rows[id].Class)
	require.Equal(t, repairs.RiskReview, rows[id].Risk)
}
