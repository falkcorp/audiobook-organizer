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
		size := bfsSize(1)
		_, err = l.st.ModifyBook(b.ID, func(cur *database.Book) error {
			cur.FilePath, cur.FileSize = filepath.Join(dir, title+" 01.mp3"), &size
			return nil
		})
		require.NoError(l.t, err)
	}
	return b.ID, dir
}

func (l *bfsLibrary) files(bookID, dir, name string, n int) {
	l.t.Helper()
	for i := 1; i <= n; i++ {
		path := filepath.Join(dir, fmt.Sprintf("%s %02d.mp3", name, i))
		require.NoError(l.t, os.WriteFile(path, []byte("audio"), 0o600))
		require.NoError(l.t, l.st.CreateBookFile(&database.BookFile{BookID: bookID, FilePath: path,
			FileSize: bfsSize(i), TrackNumber: i, Format: "mp3", FileHash: fmt.Sprintf("%s-%d", name, i)}))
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
	res, err := repairs.RunPlan(context.Background(), f, nil, repairs.PlanDeps{Guard: l.st}, &fakeReporter{})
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
		require.NotContains(t, rows[id].Proposed, "file_path")
	}

	// Another writer moved this one after the plan.
	_, err = l.st.ModifyBook(stale, func(b *database.Book) error { b.FilePath = "/elsewhere/01.mp3"; return nil })
	require.NoError(t, err)

	const opID = "op-bfs"
	w := repairs.NewWriter(l.st, l.st, f.ID(), "bulk_update", "repairs-").WithJournal(l.st, l.st, opID)
	out, err := repairs.RunApply(context.Background(), f, res, "plan-1", []string{damaged, withSub, shared, stale}, false,
		repairs.ApplyDeps{Guard: l.st, Writer: w, OpID: opID}, &fakeReporter{})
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
