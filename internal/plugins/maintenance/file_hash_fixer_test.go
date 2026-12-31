// file: internal/plugins/maintenance/file_hash_fixer_test.go
// guid: e2b7094d-6c51-4a83-8f1e-3d90b5a7c618

package maintenance

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/filehash"
	"github.com/falkcorp/audiobook-organizer/internal/fileops"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/repairrun"
)

type fhLibrary struct {
	t    *testing.T
	st   *database.PebbleStore
	root string
}

func newFHLibrary(t *testing.T) *fhLibrary {
	t.Helper()
	st, err := database.NewPebbleStoreInMemory(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	return &fhLibrary{t: t, st: st, root: t.TempDir()}
}

func (l *fhLibrary) fixer() *fileHashFixer {
	return newFileHashFixer(&Plugin{deps: fakeDeps{store: l.st}})
}

// file writes a file of size bytes and its row; hash makes the stored value.
func (l *fhLibrary) file(name string, size int64, hash func(path string) string, edit func(*database.BookFile)) *database.BookFile {
	l.t.Helper()
	path := filepath.Join(l.root, name+".mp3")
	require.NoError(l.t, os.WriteFile(path, append(bytes.Repeat([]byte(name), 300_000), 'x'), 0o600))
	require.NoError(l.t, os.Truncate(path, size)) // sparse above the content
	b, err := l.st.CreateBook(&database.Book{Title: name, FilePath: path, Format: "mp3"})
	require.NoError(l.t, err)
	row := &database.BookFile{BookID: b.ID, FilePath: path, FileSize: size, Format: "mp3", FileHash: hash(path)}
	if edit != nil {
		edit(row)
	}
	require.NoError(l.t, l.st.CreateBookFile(row))
	return row
}

func (l *fhLibrary) head(path string) string {
	h, err := fhHeadHash(path)
	require.NoError(l.t, err)
	return h
}

func (l *fhLibrary) right(path string) string {
	h, err := filehash.BookFileHash(path)
	require.NoError(l.t, err)
	return h
}

func (l *fhLibrary) whole(path string) string {
	h, _, err := fileops.ComputeFileHashAndSize(path)
	require.NoError(l.t, err)
	return h
}

func (l *fhLibrary) get(f *database.BookFile) *database.BookFile {
	l.t.Helper()
	got, err := l.st.GetBookFileByID(f.BookID, f.ID)
	require.NoError(l.t, err)
	require.NotNil(l.t, got)
	return got
}

func (l *fhLibrary) plan(params string) (*repairs.PlanResult, map[string]repairs.Row) {
	l.t.Helper()
	res, err := repairrun.Plan(context.Background(), l.fixer(), json.RawMessage(params), repairrun.Deps{Guard: l.st})
	require.NoError(l.t, err)
	rows := map[string]repairs.Row{}
	for _, r := range res.Rows {
		rows[r.RowID] = r
	}
	return res, rows
}

func TestFileHashFixer(t *testing.T) {
	const small, large = 3 << 20, filehash.Threshold + 4096
	l := newFHLibrary(t)
	head := l.file("Robin", small, l.head, nil)
	whole := l.file("Oracle", large, l.whole, nil)
	right := l.file("Alfred", small, l.right, nil)
	tiny := l.file("Ace", 1000, l.head, nil) // all of it is in the first megabyte
	changed := l.file("Joker", small, func(string) string { return "0badc0de" }, nil)
	resized := l.file("Bane", small, func(string) string { return "0badc0de" }, func(f *database.BookFile) { f.FileSize++ })
	raced := l.file("Riddler", small, l.head, nil)
	scanned := l.file("Batgirl", small, l.head, func(f *database.BookFile) { f.OriginalFileHash = f.FileHash })

	res, rows := l.plan("")
	require.Len(t, rows, 5, "%v", rows)
	require.Equal(t, fhClassHead, rows[head.ID].Class)
	require.Equal(t, fhClassWhole, rows[whole.ID].Class)
	require.Equal(t, l.right(head.FilePath), rows[head.ID].Proposed["file_hash"])
	require.Equal(t, fhSkipChanged, rows[changed.ID].Skipped, "changed content is the scanner's to notice")
	require.Equal(t, fhSkipSize, rows[resized.ID].Skipped)
	for _, f := range []*database.BookFile{right, tiny, scanned} {
		require.NotContains(t, rows, f.ID)
	}

	// Another writer changed this row after the plan.
	_, err := l.st.ModifyBookFile(raced.BookID, raced.ID, func(f *database.BookFile) error { f.FileHash = "newer"; return nil })
	require.NoError(t, err)

	const opID = "op-file-hash"
	w := repairs.NewWriter(l.st, l.st, fileHashFixerID, "bulk_update", "repairs-").WithJournal(l.st, l.st, opID)
	out, err := repairrun.Apply(context.Background(), l.fixer(), res, "plan-1", []string{head.ID, whole.ID, raced.ID},
		repairrun.Deps{Guard: l.st, Writer: w, OpID: opID})
	require.NoError(t, err)
	require.Equal(t, 2, out.Applied, "%v", out.ByOutcome)
	require.Equal(t, 1, out.ByOutcome[repairs.OutcomeChangedSincePlan], "%v", out.ByOutcome)
	require.Equal(t, l.right(head.FilePath), l.get(head).FileHash)
	require.Equal(t, l.right(whole.FilePath), l.get(whole).FileHash)
	require.Equal(t, "newer", l.get(raced).FileHash)
	_, rows = l.plan("")
	require.NotContains(t, rows, head.ID, "a corrected row is not listed again")

	rev, err := audiobooks.NewRevertService(l.st).RevertOperation(opID)
	require.NoError(t, err)
	require.Equal(t, 2, rev.Restored)
	require.Equal(t, head.FileHash, l.get(head).FileHash)
	require.Equal(t, whole.FileHash, l.get(whole).FileHash)
}

// The original hash holding the same wrong digest follows, and comes back.
func TestFileHashFixer_OriginalHash(t *testing.T) {
	l := newFHLibrary(t)
	same := func(f *database.BookFile) { f.OriginalFileHash = f.FileHash }
	loose := l.file("Batgirl", 3<<20, l.head, same)
	frozen := l.file("Huntress", 3<<20, l.head, func(f *database.BookFile) {
		same(f)
		f.OriginalFileHashKind = database.FileHashKindSampled
	})
	other := l.file("Penguin", 3<<20, l.head, same)
	res, rows := l.plan(`{"book_ids": ["` + loose.BookID + `","` + frozen.BookID + `"]}`)
	require.NotContains(t, rows, other.ID)
	_, all := l.plan(`{"all": true}`)
	require.Contains(t, all, other.ID)

	const opID = "op-original-hash"
	w := repairs.NewWriter(l.st, l.st, fileHashFixerID, "bulk_update", "repairs-").WithJournal(l.st, l.st, opID)
	out, err := repairrun.Apply(context.Background(), l.fixer(), res, "plan-1", []string{loose.ID, frozen.ID},
		repairrun.Deps{Guard: l.st, Writer: w, OpID: opID})
	require.NoError(t, err)
	require.Equal(t, 2, out.Applied, "%v", out.ByOutcome)
	require.Equal(t, l.right(loose.FilePath), l.get(loose).OriginalFileHash)
	require.Equal(t, l.right(frozen.FilePath), l.get(frozen).FileHash)
	require.Equal(t, frozen.OriginalFileHash, l.get(frozen).OriginalFileHash, "a frozen original is never rewritten")

	_, err = audiobooks.NewRevertService(l.st).RevertOperation(opID)
	require.NoError(t, err)
	for _, f := range []*database.BookFile{loose, frozen} {
		require.Equal(t, f.FileHash, l.get(f).FileHash)
		require.Equal(t, f.OriginalFileHash, l.get(f).OriginalFileHash)
	}
}

// The import that shortened the hash also saved the size of another copy.
func TestFileHashFixer_WrongSize(t *testing.T) {
	l := newFHLibrary(t)
	both := l.file("Nightwing", 3<<20, l.head, func(f *database.BookFile) { f.FileSize -= 313 })
	sizeOnly := l.file("Spoiler", 1000, l.right, func(f *database.BookFile) { f.FileSize = 0 })

	res, rows := l.plan("")
	require.Equal(t, fhClassHead, rows[both.ID].Class)
	require.Equal(t, repairs.RiskReview, rows[both.ID].Risk, "the bytes past the first megabyte are not proven")
	require.Equal(t, fhClassSize, rows[sizeOnly.ID].Class)
	require.Equal(t, "1000", rows[sizeOnly.ID].Proposed["file_size"])

	const opID = "op-file-size"
	w := repairs.NewWriter(l.st, l.st, fileHashFixerID, "bulk_update", "repairs-").WithJournal(l.st, l.st, opID)
	out, err := repairrun.Apply(context.Background(), l.fixer(), res, "plan-1", []string{both.ID, sizeOnly.ID},
		repairrun.Deps{Guard: l.st, Writer: w, OpID: opID})
	require.NoError(t, err)
	require.Equal(t, 2, out.Applied, "%v", out.ByOutcome)
	require.Equal(t, l.right(both.FilePath), l.get(both).FileHash)
	require.EqualValues(t, 3<<20, l.get(both).FileSize)
	require.Equal(t, sizeOnly.FileHash, l.get(sizeOnly).FileHash)
	require.EqualValues(t, 1000, l.get(sizeOnly).FileSize)

	_, err = audiobooks.NewRevertService(l.st).RevertOperation(opID)
	require.NoError(t, err)
	for _, f := range []*database.BookFile{both, sizeOnly} {
		require.Equal(t, f.FileHash, l.get(f).FileHash)
		require.Equal(t, f.FileSize, l.get(f).FileSize)
	}
}

// A row that may point at another part's audio is held: its recorded size is the
// clue to the right file.
func TestFileHashFixer_MaybeWrongAudio(t *testing.T) {
	const size = 3 << 20
	l := newFHLibrary(t)
	far := l.file("Penguin", size, l.head, func(f *database.BookFile) { f.FileSize -= fhTagBytes + 1 })
	near := l.file("Robin", size, l.head, func(f *database.BookFile) { f.FileSize -= fhTagBytes })
	sizeOnly := l.file("Bane", size, l.right, func(f *database.BookFile) { f.FileSize += 1 << 20 })

	// sibling adds a second file to the book of f.
	sibling := func(f *database.BookFile, name, hash string, size int64) {
		require.NoError(t, l.st.CreateBookFile(&database.BookFile{BookID: f.BookID, Format: "mp3",
			FilePath: filepath.Join(l.root, name+" 2.mp3"), FileHash: hash, FileSize: size, OriginalFileHash: hash}))
	}
	off := func(f *database.BookFile) { f.FileSize -= 313 }
	sameHead := l.file("Joker", size, l.head, off)
	sibling(sameHead, "Joker", sameHead.FileHash, 5)
	sameRight := l.file("Riddler", size, l.head, off)
	sibling(sameRight, "Riddler", l.right(sameRight.FilePath), 5)
	sameSize := l.file("Scarecrow", size, l.head, off)
	sibling(sameSize, "Scarecrow", "0badc0de", sameSize.FileSize)
	other := l.file("Batgirl", size, l.head, off)
	sibling(other, "Batgirl", "0badc0de", 5)

	_, rows := l.plan("")
	for _, f := range []*database.BookFile{far, sizeOnly, sameHead, sameRight, sameSize} {
		require.Equal(t, fhSkipAudio, rows[f.ID].Skipped, f.FilePath)
		require.Contains(t, rows[f.ID].SkipReason, "clue to the right file")
	}
	for _, f := range []*database.BookFile{near, other} {
		require.Equal(t, fhClassHead, rows[f.ID].Class, f.FilePath)
	}
}
