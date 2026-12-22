// file: internal/plugins/maintenance/repoint_book_file_rows_test.go
// guid: 4c8e1a57-92d3-4f6b-b0a4-6e3f9d2c7b18

package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/filehash"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/durtest"
	"github.com/stretchr/testify/require"
)

// rbfFixture: one book with a MISSING row (old path absent on disk) and a
// present sibling row; the missing row's bytes sit, rowless, at newPath.
type rbfFixture struct {
	s               *database.PebbleStore
	root            string
	book            string
	row, sibling    string
	oldPath         string
	newPath         string
	content         []byte
	contentHash     string
	siblingPath     string
	siblingDuration int
}

const (
	rbfBookID    = "01RBFBOOK000000000000000AA"
	rbfRowID     = "01RBFROW0000000000000000AB"
	rbfSiblingID = "01RBFSIB0000000000000000AC"
	rbfOtherBook = "01RBFOTHER00000000000000AD"
)

func writeRBFFile(t *testing.T, path string, data []byte) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, data, 0o644))
}

// newRBFFixture builds the fixture. rowSize and rowHash override what the
// missing row records ("-" keeps the file's true hash / size).
func newRBFFixture(t *testing.T, rowSize int64, rowHash string) rbfFixture {
	t.Helper()
	s := newRepairPebble(t)
	root := t.TempDir()
	f := rbfFixture{
		s: s, root: root, book: rbfBookID, row: rbfRowID, sibling: rbfSiblingID,
		oldPath:     filepath.Join(root, "Rebels of Last World", "01.mp3"),
		newPath:     filepath.Join(root, "Rebels of Last World", "Rebels of Last World", "01", "01.mp3"),
		siblingPath: filepath.Join(root, "Rebels of Last World", "02.mp3"),
		content:     []byte(strings.Repeat("ID3-audio-bytes-", 64)),
	}
	writeRBFFile(t, f.newPath, f.content)
	writeRBFFile(t, f.siblingPath, []byte("sibling"))
	h, err := filehash.BookFileHash(f.newPath)
	require.NoError(t, err)
	f.contentHash = h
	if rowSize < 0 {
		rowSize = int64(len(f.content))
	}
	if rowHash == "-" {
		rowHash = h
	}
	_, err = s.CreateBook(&database.Book{ID: f.book, Title: "Rebels of Last World", FilePath: filepath.Dir(f.oldPath)})
	require.NoError(t, err)
	require.NoError(t, s.CreateBookFile(&database.BookFile{ID: f.row, BookID: f.book, FilePath: f.oldPath,
		TrackNumber: 1, Duration: database.Secs(600), FileSize: rowSize, FileHash: rowHash, Missing: true}))
	f.siblingDuration = 700
	require.NoError(t, s.CreateBookFile(&database.BookFile{ID: f.sibling, BookID: f.book, FilePath: f.siblingPath,
		TrackNumber: 2, Duration: database.Secs(f.siblingDuration), FileSize: 7}))
	return f
}

func (f rbfFixture) item() rbfRepoint {
	return rbfRepoint{RowID: f.row, BookID: f.book, NewPath: f.newPath}
}

func runRBF(t *testing.T, store rbfStore, live bool, reporter *opIDReporter, items ...rbfRepoint) *rbfReport {
	t.Helper()
	p := rbfParams{Repoints: items}
	if live {
		v := false
		p.DryRunSnake = &v
	}
	if reporter == nil {
		reporter = &opIDReporter{id: "01RBFOP00000000000000000ZZ"}
	}
	rep, err := repointBookFileRows(context.Background(), rbfEnv{store: store}, p, reporter)
	require.NoError(t, err)
	return rep
}

func (f rbfFixture) storedRow(t *testing.T) *database.BookFile {
	t.Helper()
	row, err := f.s.GetBookFileByID(f.book, f.row)
	require.NoError(t, err)
	require.NotNil(t, row)
	return row
}

func TestRepointBookFileRows_PreviewWritesNothing(t *testing.T) {
	f := newRBFFixture(t, -1, "-")
	rep := runRBF(t, f.s, false, nil, f.item())
	require.True(t, rep.DryRun)
	require.Equal(t, 1, rep.Planned)
	require.Equal(t, 0, rep.Repointed)
	r := rep.Repoints[0]
	require.Equal(t, rbfStatusPlanned, r.Status, r.Reason)
	require.Equal(t, rbfGates{rbfGatePass, rbfGatePass, rbfGatePass, rbfGatePass, rbfGatePass, rbfGatePass, rbfGatePass}, r.Gates)
	require.Equal(t, f.contentHash, r.DiskHash)
	require.Len(t, rep.Before, 1)
	require.Equal(t, 1, rep.Before[0].Missing)
	require.Empty(t, rep.After)

	row := f.storedRow(t)
	require.Equal(t, f.oldPath, row.FilePath, "a preview must not repoint the row")
	require.True(t, row.Missing)
	changes, err := f.s.GetOperationChanges("01RBFOP00000000000000000ZZ")
	require.NoError(t, err)
	require.Empty(t, changes, "a preview must not journal")
	got, err := f.s.GetBookFileByPath(f.newPath)
	require.NoError(t, err)
	require.Nil(t, got)
}

func TestRepointBookFileRows_LiveRepointsJournalsAndRefreshes(t *testing.T) {
	// A row with a size and no hash (the "Rebels" shape): size alone gates,
	// and the apply stores the recomputed hash.
	f := newRBFFixture(t, -1, "")
	opID := "01RBFOPLIVE0000000000000ZZ"
	rep := runRBF(t, f.s, true, &opIDReporter{id: opID}, f.item())
	require.False(t, rep.DryRun)
	require.Equal(t, 1, rep.Repointed, rep.Repoints[0].Error)
	r := rep.Repoints[0]
	require.Equal(t, rbfStatusRepointed, r.Status)
	require.Equal(t, rbfGateSkip, r.Gates.HashMatch, "no row hash to compare")

	row := f.storedRow(t)
	require.Equal(t, f.newPath, row.FilePath)
	require.False(t, row.Missing)
	require.Equal(t, f.contentHash, row.FileHash, "the hash is recomputed from the new file")
	require.Equal(t, 1, row.TrackNumber, "track kept")
	require.Equal(t, 600, durtest.Sec(row.Duration), "row kept")

	byNew, err := f.s.GetBookFileByPath(f.newPath)
	require.NoError(t, err)
	require.NotNil(t, byNew)
	require.Equal(t, f.row, byNew.ID)
	byOld, err := f.s.GetBookFileByPath(f.oldPath)
	require.NoError(t, err)
	require.Nil(t, byOld, "the old path index entry must be gone")

	changes, err := f.s.GetOperationChanges(opID)
	require.NoError(t, err)
	require.Len(t, changes, 1)
	c := changes[0]
	require.Equal(t, rbfChangeType, c.ChangeType)
	_, classified := database.ClassifyChangeType(c.ChangeType)
	require.True(t, classified, "the repoint row must land under a classified change type")
	require.Equal(t, f.book, c.BookID)
	require.Equal(t, f.row, c.FieldName)
	require.Equal(t, f.newPath, c.NewValue)
	var old database.BookFile
	require.NoError(t, json.Unmarshal([]byte(c.OldValue), &old))
	require.Equal(t, f.oldPath, old.FilePath, "the journal holds the row as it was")
	require.True(t, old.Missing)

	require.Len(t, rep.After, 1)
	require.Equal(t, 0, rep.After[0].Missing)
	require.Equal(t, 2, rep.After[0].FileCount)
}

func TestRepointBookFileRows_JournalFailureWritesNothing(t *testing.T) {
	f := newRBFFixture(t, -1, "-")
	rep := runRBF(t, &journalFailStore{pebbleAPI: f.s}, true, nil, f.item())
	require.Equal(t, 0, rep.Repointed)
	require.Equal(t, 1, rep.Failed)
	require.Equal(t, rbfStatusFailed, rep.Repoints[0].Status)
	require.Contains(t, rep.Repoints[0].Error, "journal")
	row := f.storedRow(t)
	require.Equal(t, f.oldPath, row.FilePath, "journal-first: no journal, no write")
	require.True(t, row.Missing)
}

func TestRepointBookFileRows_Gates(t *testing.T) {
	cases := []struct {
		name     string
		rowSize  int64
		rowHash  string
		setup    func(t *testing.T, f *rbfFixture, it *rbfRepoint)
		reason   string
		gate     func(g rbfGates) string
		planned  bool
		warnings string
	}{
		{name: "row not found", rowSize: -1, rowHash: "-",
			setup:  func(_ *testing.T, _ *rbfFixture, it *rbfRepoint) { it.RowID = "01NOSUCHROW0000000000000XX" },
			reason: "row not found", gate: func(g rbfGates) string { return g.RowFound }},
		{name: "row belongs to another book", rowSize: -1, rowHash: "-",
			setup:  func(_ *testing.T, _ *rbfFixture, it *rbfRepoint) { it.BookID = rbfOtherBook },
			reason: "row not found under book", gate: func(g rbfGates) string { return g.RowFound }},
		{name: "old file present", rowSize: -1, rowHash: "-",
			setup:  func(t *testing.T, f *rbfFixture, _ *rbfRepoint) { writeRBFFile(t, f.oldPath, f.content) },
			reason: "present on disk", gate: func(g rbfGates) string { return g.OldPathMissing }},
		{name: "wrong file present, flag set", rowSize: -1, rowHash: "-",
			setup: func(t *testing.T, f *rbfFixture, it *rbfRepoint) {
				writeRBFFile(t, f.oldPath, []byte("another book"))
				it.ReplaceWrongFile = true
			},
			planned: true, warnings: "no other row records the wrong file"},
		{name: "present file has the row's size, flag set", rowSize: -1, rowHash: "-",
			setup: func(t *testing.T, f *rbfFixture, it *rbfRepoint) {
				writeRBFFile(t, f.oldPath, f.content)
				it.ReplaceWrongFile = true
			},
			reason: "not proven wrong", gate: func(g rbfGates) string { return g.OldPathMissing }},
		{name: "present file and no recorded size, flag set", rowSize: 0, rowHash: "-",
			setup: func(t *testing.T, f *rbfFixture, it *rbfRepoint) {
				writeRBFFile(t, f.oldPath, []byte("another book"))
				it.ReplaceWrongFile = true
			},
			reason: "no recorded size", gate: func(g rbfGates) string { return g.OldPathMissing }},
		{name: "the row's path is a folder", rowSize: -1, rowHash: "-",
			setup:   func(t *testing.T, f *rbfFixture, _ *rbfRepoint) { require.NoError(t, os.MkdirAll(f.oldPath, 0o755)) },
			planned: true, warnings: "is a folder, not a file"},
		{name: "the row's path is a folder but new path is not the row's size", rowSize: 12345, rowHash: "-",
			setup:  func(t *testing.T, f *rbfFixture, _ *rbfRepoint) { require.NoError(t, os.MkdirAll(f.oldPath, 0o755)) },
			reason: "size differs", gate: func(g rbfGates) string { return g.SizeMatch }},
		{name: "wrong file present but new path is not the row's size", rowSize: 12345, rowHash: "-",
			setup: func(t *testing.T, f *rbfFixture, it *rbfRepoint) {
				writeRBFFile(t, f.oldPath, []byte("another book"))
				it.ReplaceWrongFile = true
			},
			reason: "size differs", gate: func(g rbfGates) string { return g.SizeMatch }},
		{name: "new path absent", rowSize: -1, rowHash: "-",
			setup:  func(_ *testing.T, f *rbfFixture, it *rbfRepoint) { it.NewPath = filepath.Join(f.root, "nope.mp3") },
			reason: "new_path cannot be read", gate: func(g rbfGates) string { return g.NewPathRegular }},
		{name: "new path is a directory", rowSize: -1, rowHash: "-",
			setup:  func(_ *testing.T, f *rbfFixture, it *rbfRepoint) { it.NewPath = filepath.Dir(f.newPath) },
			reason: "not a regular file", gate: func(g rbfGates) string { return g.NewPathRegular }},
		{name: "new path under books/itunes", rowSize: -1, rowHash: "-",
			setup: func(t *testing.T, f *rbfFixture, it *rbfRepoint) {
				it.NewPath = filepath.Join(f.root, "books", "itunes", "Author", "01.mp3")
				writeRBFFile(t, it.NewPath, f.content)
			},
			reason: "itunes-path", gate: func(g rbfGates) string { return g.NotITunes }},
		{name: "size differs", rowSize: 12345, rowHash: "-",
			reason: "size differs", gate: func(g rbfGates) string { return g.SizeMatch }},
		{name: "no size and no hash", rowSize: 0, rowHash: "",
			reason: "no recorded size and no file_hash", gate: func(g rbfGates) string { return g.SizeMatch }},
		{name: "no size and a differing hash", rowSize: 0, rowHash: "deadbeef",
			reason: "no recorded size and new_path's hash differs", gate: func(g rbfGates) string { return g.HashMatch }},
		{name: "no size but the hash matches", rowSize: 0, rowHash: "-", planned: true},
		{name: "hash differs at equal size, not allowed", rowSize: -1, rowHash: "deadbeef",
			reason: "set allow_hash_mismatch", gate: func(g rbfGates) string { return g.HashMatch }},
		{name: "hash differs at equal size, allowed", rowSize: -1, rowHash: "deadbeef",
			setup:   func(_ *testing.T, _ *rbfFixture, it *rbfRepoint) { it.AllowHashMismatch = true },
			planned: true, warnings: "allowed by allow_hash_mismatch"},
		{name: "a stub book's file_path is new_path", rowSize: -1, rowHash: "-",
			setup: func(t *testing.T, f *rbfFixture, _ *rbfRepoint) {
				_, err := f.s.CreateBook(&database.Book{ID: rbfOtherBook, Title: "stub", FilePath: f.newPath})
				require.NoError(t, err)
			},
			planned: true, warnings: "file_path = new_path"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newRBFFixture(t, tc.rowSize, tc.rowHash)
			it := f.item()
			if tc.setup != nil {
				tc.setup(t, &f, &it)
			}
			rep := runRBF(t, f.s, false, nil, it)
			r := rep.Repoints[0]
			if tc.planned {
				require.Equal(t, rbfStatusPlanned, r.Status, r.Reason)
			} else {
				require.Equal(t, rbfStatusRefused, r.Status)
				require.Contains(t, r.Reason, tc.reason)
				require.Equal(t, rbfGateFail, tc.gate(r.Gates))
			}
			if tc.warnings != "" {
				require.Contains(t, strings.Join(r.Warnings, "|"), tc.warnings)
			}
		})
	}
}

func TestRepointBookFileRows_StubBookReported(t *testing.T) {
	f := newRBFFixture(t, -1, "-")
	_, err := f.s.CreateBook(&database.Book{ID: rbfOtherBook, Title: "stub", FilePath: f.newPath})
	require.NoError(t, err)
	rep := runRBF(t, f.s, false, nil, f.item())
	require.Equal(t, []string{rbfOtherBook}, rep.Repoints[0].StubBookIDs)
}

func TestRepointBookFileRows_PathOwnedByAnotherLiveRowRefused(t *testing.T) {
	f := newRBFFixture(t, -1, "-")
	_, err := f.s.CreateBook(&database.Book{ID: rbfOtherBook, Title: "owner", FilePath: filepath.Dir(f.newPath)})
	require.NoError(t, err)
	require.NoError(t, f.s.CreateBookFile(&database.BookFile{ID: "01RBFOWNER00000000000000AE", BookID: rbfOtherBook,
		FilePath: f.newPath, FileSize: int64(len(f.content)), Missing: true}))

	rep := runRBF(t, f.s, true, nil, f.item())
	r := rep.Repoints[0]
	require.Equal(t, rbfStatusRefused, r.Status)
	require.Contains(t, r.Reason, "owned by row")
	require.Equal(t, rbfGateFail, r.Gates.NoOtherOwner)
	require.Equal(t, f.oldPath, f.storedRow(t).FilePath)
}

// addRBFHolder adds a book and a row of it on new_path. With no title the book
// record is then removed underneath the row, which leaves an orphan: the store
// itself refuses to create one.
func (f rbfFixture) addRBFHolder(t *testing.T, rowID, bookID, title string) {
	t.Helper()
	_, err := f.s.CreateBook(&database.Book{ID: bookID, Title: "holder " + title, FilePath: filepath.Join(f.root, bookID)})
	require.NoError(t, err)
	require.NoError(t, f.s.CreateBookFile(&database.BookFile{ID: rowID, BookID: bookID,
		FilePath: f.newPath, FileSize: int64(len(f.content))}))
	if title == "" {
		require.NoError(t, f.s.DeleteRaw("book:"+bookID))
		b, err := f.s.GetBookByID(bookID)
		require.NoError(t, err)
		require.Nil(t, b, "the orphan's book must be gone")
	}
}

const (
	rbfOrphanRow  = "01RBFORPHAN0000000000000AF"
	rbfOrphanBook = "01RBFGONE00000000000000AG"
	rbfOwnerRow   = "01RBFOWNER00000000000000AE"
)

func TestRepointBookFileRows_RowOfAMissingBookDoesNotBlock(t *testing.T) {
	f := newRBFFixture(t, -1, "-")
	f.addRBFHolder(t, rbfOrphanRow, rbfOrphanBook, "")

	r := runRBF(t, f.s, false, nil, f.item()).Repoints[0]
	require.Equal(t, rbfStatusPlanned, r.Status, r.Reason)
	require.Equal(t, []string{rbfOrphanRow}, r.OrphanRows)
	require.Equal(t, f.oldPath, f.storedRow(t).FilePath)

	rep := runRBF(t, f.s, true, nil, f.item())
	require.Equal(t, 1, rep.Repointed, rep.Repoints[0].Error)
	require.Equal(t, f.newPath, f.storedRow(t).FilePath)
	orphan, err := f.s.GetBookFileByID(rbfOrphanBook, rbfOrphanRow)
	require.NoError(t, err)
	require.NotNil(t, orphan, "the orphan row must be left in place")
	require.Equal(t, f.newPath, orphan.FilePath)
	byPath, err := f.s.GetBookFileByPath(f.newPath)
	require.NoError(t, err)
	require.NotNil(t, byPath)
	require.Equal(t, f.row, byPath.ID, "the path index must name the row that has a book")
}

func TestRepointBookFileRows_TrashedOwnerStillBlocks(t *testing.T) {
	f := newRBFFixture(t, -1, "-")
	f.addRBFHolder(t, rbfOwnerRow, rbfOtherBook, "trashed owner")
	_, err := f.s.ModifyBook(rbfOtherBook, func(b *database.Book) error {
		deleted := true
		b.MarkedForDeletion = &deleted
		return nil
	})
	require.NoError(t, err)
	r := runRBF(t, f.s, true, nil, f.item()).Repoints[0]
	require.Equal(t, rbfStatusRefused, r.Status)
	require.Contains(t, r.Reason, "owned by row")
	require.Equal(t, f.oldPath, f.storedRow(t).FilePath)
}

func TestRepointBookFileRows_OrphanBesideARealOwnerStillBlocks(t *testing.T) {
	f := newRBFFixture(t, -1, "-")
	f.addRBFHolder(t, rbfOwnerRow, rbfOtherBook, "owner")
	f.addRBFHolder(t, rbfOrphanRow, rbfOrphanBook, "")
	r := runRBF(t, f.s, true, nil, f.item()).Repoints[0]
	require.Equal(t, rbfStatusRefused, r.Status)
	require.Contains(t, r.Reason, rbfOwnerRow)
	require.NotContains(t, r.Reason, rbfOrphanRow)
	require.Equal(t, f.oldPath, f.storedRow(t).FilePath)
}

// failOwnerReadStore cannot read one book.
type failOwnerReadStore struct {
	*database.PebbleStore
	bookID string
}

func (s *failOwnerReadStore) GetBookByID(id string) (*database.Book, error) {
	if id == s.bookID {
		return nil, errors.New("read failed")
	}
	return s.PebbleStore.GetBookByID(id)
}

func TestRepointBookFileRows_UnreadableOwnerBlocks(t *testing.T) {
	f := newRBFFixture(t, -1, "-")
	f.addRBFHolder(t, rbfOrphanRow, rbfOrphanBook, "")
	r := runRBF(t, &failOwnerReadStore{f.s, rbfOrphanBook}, true, nil, f.item()).Repoints[0]
	require.Equal(t, rbfStatusRefused, r.Status)
	require.Contains(t, r.Reason, "read failed")
	require.Equal(t, f.oldPath, f.storedRow(t).FilePath)
}

func TestRepointBookFileRows_DuplicatesInOneRunRefused(t *testing.T) {
	f := newRBFFixture(t, -1, "-")
	rep := runRBF(t, f.s, false, nil, f.item(), f.item())
	require.Equal(t, 1, rep.Planned)
	require.Equal(t, 1, rep.Refused)
	require.Contains(t, rep.Repoints[1].Reason, "more than once")

	// Two rows naming one new_path: only the first is planned.
	f2 := newRBFFixture(t, -1, "-")
	other := rbfRepoint{RowID: f2.sibling, BookID: f2.book, NewPath: f2.newPath}
	rep2 := runRBF(t, f2.s, false, nil, f2.item(), other)
	require.Equal(t, rbfStatusPlanned, rep2.Repoints[0].Status)
	require.Contains(t, rep2.Repoints[1].Reason, "already the target of row")
}

// setRBFHashHook runs after on the first hash call only (the plan's), so a
// test can change the world between the plan and the apply.
func setRBFHashHook(t *testing.T, after func()) {
	t.Helper()
	orig := rbfHash
	calls := 0
	rbfHash = func(p string) (string, error) {
		h, err := orig(p)
		calls++
		if calls == 1 {
			after()
		}
		return h, err
	}
	t.Cleanup(func() { rbfHash = orig })
}

// retiredAtWriteStore presents the stored row as retired to the ModifyBookFile
// callback only: the state a retire committed after the apply path's read would
// produce, which the single-threaded fixture cannot create any other way (a
// real retire re-keys the row under the holder, so the write would find no row).
//
// It embeds the concrete store, not the rbfStore interface, so the optional
// RetiredBookFileReader the claim scan type-asserts for is still visible.
type retiredAtWriteStore struct{ *database.PebbleStore }

func (s *retiredAtWriteStore) ModifyBookFile(bookID, fileID string, fn func(*database.BookFile) error) (*database.BookFile, error) {
	return s.PebbleStore.ModifyBookFile(bookID, fileID, func(f *database.BookFile) error {
		f.Retired = true
		return fn(f)
	})
}

func TestRepointBookFileRows_ApplyTimeRecheck(t *testing.T) {
	t.Run("old file reappears", func(t *testing.T) {
		f := newRBFFixture(t, -1, "-")
		setRBFHashHook(t, func() { writeRBFFile(t, f.oldPath, []byte("back")) })
		rep := runRBF(t, f.s, true, nil, f.item())
		require.Equal(t, rbfStatusFailed, rep.Repoints[0].Status)
		require.Contains(t, rep.Repoints[0].Error, "apply-time re-check")
		require.Equal(t, f.oldPath, f.storedRow(t).FilePath)
	})
	t.Run("old file reappears although the item allows a wrong file", func(t *testing.T) {
		// The plan saw a missing file, not a wrong one: the owner has not seen
		// this file in a preview, so the apply refuses it.
		f := newRBFFixture(t, -1, "-")
		it := f.item()
		it.ReplaceWrongFile = true
		setRBFHashHook(t, func() { writeRBFFile(t, f.oldPath, []byte("back")) })
		rep := runRBF(t, f.s, true, nil, it)
		require.Equal(t, rbfStatusFailed, rep.Repoints[0].Status)
		require.Contains(t, rep.Repoints[0].Error, "present on disk")
		require.Equal(t, f.oldPath, f.storedRow(t).FilePath)
	})
	t.Run("the wrong file is replaced by one of the row's size", func(t *testing.T) {
		f := newRBFFixture(t, -1, "-")
		writeRBFFile(t, f.oldPath, []byte("another book"))
		it := f.item()
		it.ReplaceWrongFile = true
		setRBFHashHook(t, func() { writeRBFFile(t, f.oldPath, f.content) })
		rep := runRBF(t, f.s, true, nil, it)
		require.Equal(t, rbfStatusFailed, rep.Repoints[0].Status)
		require.Contains(t, rep.Repoints[0].Error, "not proven wrong")
		require.Equal(t, f.oldPath, f.storedRow(t).FilePath)
	})
	t.Run("new file changes size", func(t *testing.T) {
		f := newRBFFixture(t, -1, "-")
		setRBFHashHook(t, func() { writeRBFFile(t, f.newPath, append(append([]byte{}, f.content...), 'x')) })
		rep := runRBF(t, f.s, true, nil, f.item())
		require.Equal(t, rbfStatusFailed, rep.Repoints[0].Status)
		require.Contains(t, rep.Repoints[0].Error, "size differs")
		require.Equal(t, f.oldPath, f.storedRow(t).FilePath)
	})
	t.Run("row is retired between the apply-time read and the write", func(t *testing.T) {
		// The write sees a stored row flagged Retired although the apply-time
		// read did not: the check must run on the row the write replaces, inside
		// the ModifyBookFile callback, not only before the disk re-check.
		f := newRBFFixture(t, -1, "-")
		store := &retiredAtWriteStore{PebbleStore: f.s}
		rep := runRBF(t, store, true, nil, f.item())
		require.Equal(t, rbfStatusFailed, rep.Repoints[0].Status)
		require.Contains(t, rep.Repoints[0].Error, "retired since the plan")
		require.Equal(t, f.oldPath, f.storedRow(t).FilePath, "a retired row's path is not rewritten")
	})
	t.Run("another row takes new_path", func(t *testing.T) {
		f := newRBFFixture(t, -1, "-")
		setRBFHashHook(t, func() {
			_, err := f.s.CreateBook(&database.Book{ID: rbfOtherBook, Title: "late", FilePath: filepath.Dir(f.newPath)})
			require.NoError(t, err)
			require.NoError(t, f.s.CreateBookFile(&database.BookFile{ID: "01RBFLATE000000000000000AF",
				BookID: rbfOtherBook, FilePath: f.newPath}))
		})
		rep := runRBF(t, f.s, true, nil, f.item())
		require.Equal(t, rbfStatusFailed, rep.Repoints[0].Status)
		require.Contains(t, rep.Repoints[0].Error, "owned by row")
		require.Equal(t, f.oldPath, f.storedRow(t).FilePath)
	})
}

func TestRepointBookFileRows_EmptyAndStrictParams(t *testing.T) {
	f := newRBFFixture(t, -1, "-")
	_, err := repointBookFileRows(context.Background(), rbfEnv{store: f.s}, rbfParams{}, &fakeReporter{})
	require.Error(t, err)

	var p rbfParams
	require.Error(t, decodeStrictParams(json.RawMessage(`{"repoints":[{"row_id":"a","book_id":"b","new_path":"/x","bogus":1}]}`), &p))
	require.NoError(t, decodeStrictParams(json.RawMessage(`{"repoints":[{"row_id":"a","book_id":"b","new_path":"/x","allow_hash_mismatch":true}],"dry_run":false}`), &p))
	require.True(t, p.Repoints[0].AllowHashMismatch)
	dry, err := p.dryRun()
	require.NoError(t, err)
	require.False(t, dry)
}

// The prod shape: a stub book whose file_path is new_path owns its own MISSING
// row on the same old path. The stub and its row are reported and left alone.
func TestRepointBookFileRows_StubWithRowOnOldPathLeftAlone(t *testing.T) {
	f := newRBFFixture(t, -1, "-")
	_, err := f.s.CreateBook(&database.Book{ID: rbfOtherBook, Title: "stub", FilePath: f.newPath})
	require.NoError(t, err)
	stubRow := "01RBFSTUBROW000000000000AG"
	require.NoError(t, f.s.CreateBookFile(&database.BookFile{ID: stubRow, BookID: rbfOtherBook,
		FilePath: f.oldPath, FileSize: int64(len(f.content)), Missing: true}))
	idxBefore, err := f.s.GetBookFileByPath(f.oldPath)
	require.NoError(t, err)

	rep := runRBF(t, f.s, true, nil, f.item())
	r := rep.Repoints[0]
	require.Equal(t, rbfStatusRepointed, r.Status, r.Error)
	require.Equal(t, []string{rbfOtherBook}, r.StubBookIDs)
	require.Equal(t, []string{stubRow}, r.OldPathOtherRows)
	require.Equal(t, f.newPath, f.storedRow(t).FilePath)

	stub, err := f.s.GetBookFileByID(rbfOtherBook, stubRow)
	require.NoError(t, err)
	require.NotNil(t, stub)
	require.Equal(t, f.oldPath, stub.FilePath)
	require.True(t, stub.Missing)
	b, err := f.s.GetBookByID(rbfOtherBook)
	require.NoError(t, err)
	require.Equal(t, f.newPath, b.FilePath, "Book.FilePath is never changed")

	// Observation, logged not asserted: which row the single-owner old-path
	// index names before and after (the store owns that index's semantics).
	idxAfter, err := f.s.GetBookFileByPath(f.oldPath)
	require.NoError(t, err)
	name := func(bf *database.BookFile) string {
		if bf == nil {
			return "<none>"
		}
		return bf.ID
	}
	t.Logf("old-path index: before=%s after=%s", name(idxBefore), name(idxAfter))
}

func TestRepointBookFileRows_LiveZeroSizeHashMatchSetsSize(t *testing.T) {
	f := newRBFFixture(t, 0, "-")
	rep := runRBF(t, f.s, true, nil, f.item())
	require.Equal(t, rbfStatusRepointed, rep.Repoints[0].Status, rep.Repoints[0].Error)
	row := f.storedRow(t)
	require.Equal(t, int64(len(f.content)), row.FileSize, "an unknown size is filled from disk")
	require.Equal(t, f.contentHash, row.FileHash)
	b, err := f.s.GetBookByID(f.book)
	require.NoError(t, err)
	require.NotNil(t, b.FileSize)
	require.Equal(t, int64(len(f.content))+7, *b.FileSize, "the book's size follows the row")
}

func TestRepointBookFileRows_LiveAllowedHashMismatchStoresNewHash(t *testing.T) {
	f := newRBFFixture(t, -1, "deadbeef")
	it := f.item()
	it.AllowHashMismatch = true
	rep := runRBF(t, f.s, true, nil, it)
	r := rep.Repoints[0]
	require.Equal(t, rbfStatusRepointed, r.Status, r.Error)
	require.True(t, r.HashMismatchAllowed)
	require.Equal(t, "deadbeef", r.RowHash)
	require.Equal(t, f.contentHash, r.DiskHash)
	require.Equal(t, f.contentHash, f.storedRow(t).FileHash)
}

// casRetryStore stands in for a ModifyBookFile whose compare-and-swap lost
// rounds: the store re-runs the callback on a fresh copy of the row for every
// lost round (internal/books/store/bookfile_cas.go), so a callback that does
// anything but edit its argument runs more than once. extraRuns is how many
// discarded runs happen before the one the write commits; conflict makes the
// final write give up the way an exhausted retry budget does, after the
// callback ran and with nothing written.
type casRetryStore struct {
	pebbleAPI
	extraRuns int
	conflict  bool
	// retireLast makes the row look retired to the final run only: a retire that
	// committed after the earlier (discarded) runs had already journaled.
	retireLast bool
	// failWith, when set, is returned after the callback ran, in place of a
	// commit: an error the repoint code does not know the meaning of.
	failWith error
}

func (s *casRetryStore) ModifyBookFile(bookID, fileID string, fn func(*database.BookFile) error) (*database.BookFile, error) {
	return s.pebbleAPI.ModifyBookFile(bookID, fileID, func(f *database.BookFile) error {
		for i := 0; i < s.extraRuns; i++ {
			lost := *f
			if err := fn(&lost); err != nil {
				return err
			}
		}
		if s.retireLast {
			f.Retired = true
		}
		if err := fn(f); err != nil {
			return err
		}
		if s.conflict {
			return &database.BookFileConflictError{BookID: bookID, FileID: fileID, Attempts: s.extraRuns + 1}
		}
		return s.failWith
	})
}

// A write whose fsync failed was still applied: the row is repointed, so its
// journal row must keep standing, or the repoint could not be undone.
func TestRepointBookFileRows_DurabilityUnknownKeepsItsJournalRow(t *testing.T) {
	f := newRBFFixture(t, -1, "-")
	opID := "01RBFOPDURAB0000000000000Z"
	rep := runRBF(t, &durabilityUnknownStore{PebbleStore: f.s}, true, &opIDReporter{id: opID}, f.item())
	require.Equal(t, 1, rep.Failed)
	require.Equal(t, f.newPath, f.storedRow(t).FilePath, "the write was applied")

	standing, voided := repointJournalRows(t, f.s, opID)
	require.Len(t, standing, 1, "the repoint happened, so its undo row stands")
	require.Empty(t, voided)
}

// durabilityUnknownStore applies the write for real, then reports that its
// fsync failed, the way the store does (database.ErrBookFileDurabilityUnknown).
type durabilityUnknownStore struct{ *database.PebbleStore }

func (s *durabilityUnknownStore) ModifyBookFile(bookID, fileID string, fn func(*database.BookFile) error) (*database.BookFile, error) {
	if _, err := s.PebbleStore.ModifyBookFile(bookID, fileID, fn); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("ModifyBookFile: write %s: %w: fsync", fileID, database.ErrBookFileDurabilityUnknown)
}

// repointJournalRows returns the repoint rows of one op, split into the ones
// that stand and the ones that were voided (taken back).
func repointJournalRows(t *testing.T, s *database.PebbleStore, opID string) (standing, voided []*database.OperationChange) {
	t.Helper()
	changes, err := s.GetOperationChanges(opID)
	require.NoError(t, err)
	for _, c := range changes {
		if c.ChangeType != rbfChangeType {
			continue
		}
		if c.Voided {
			voided = append(voided, c)
		} else {
			standing = append(standing, c)
		}
	}
	return standing, voided
}

// A lost CAS round re-runs the callback. The journal must still hold ONE repoint
// row for the row, not one per run: a stale second row would replay a repoint
// the ledger has already undone, or one against a pre-image that never
// committed.
func TestRepointBookFileRows_LostCASRoundsJournalOneRow(t *testing.T) {
	f := newRBFFixture(t, -1, "-")
	opID := "01RBFOPRETRY0000000000000Z"
	rep := runRBF(t, &casRetryStore{pebbleAPI: f.s, extraRuns: 3}, true, &opIDReporter{id: opID}, f.item())
	require.Equal(t, 1, rep.Repointed, rep.Repoints[0].Error)
	require.Equal(t, f.newPath, f.storedRow(t).FilePath)

	standing, voided := repointJournalRows(t, f.s, opID)
	require.Len(t, standing, 1, "one repoint, one journal row, however many times the callback ran")
	require.Empty(t, voided)
	var old database.BookFile
	require.NoError(t, json.Unmarshal([]byte(standing[0].OldValue), &old))
	require.Equal(t, f.oldPath, old.FilePath, "the pre-image is the row as it was before the write")
}

// A write that gives up after the callback ran leaves nothing repointed, so the
// ledger must not carry a live row for it.
func TestRepointBookFileRows_ConflictedWriteVoidsItsJournalRow(t *testing.T) {
	f := newRBFFixture(t, -1, "-")
	opID := "01RBFOPCONFL0000000000000Z"
	rep := runRBF(t, &casRetryStore{pebbleAPI: f.s, extraRuns: 2, conflict: true}, true, &opIDReporter{id: opID}, f.item())
	require.Equal(t, 0, rep.Repointed)
	require.Equal(t, 1, rep.Failed)
	row := f.storedRow(t)
	require.Equal(t, f.oldPath, row.FilePath, "nothing was written")

	standing, voided := repointJournalRows(t, f.s, opID)
	require.Empty(t, standing, "a repoint that did not happen has no standing journal row")
	require.Len(t, voided, 1, "the one row the callback wrote is taken back, not duplicated")
}

// A row retired between two runs of the callback stops the write before it
// commits, so the row an earlier run journaled is taken back, like any other
// refusal that provably wrote nothing.
func TestRepointBookFileRows_RetiredAfterAnEarlierRunVoidsItsJournalRow(t *testing.T) {
	f := newRBFFixture(t, -1, "-")
	opID := "01RBFOPRETIR0000000000000Z"
	rep := runRBF(t, &casRetryStore{pebbleAPI: f.s, extraRuns: 1, retireLast: true}, true, &opIDReporter{id: opID}, f.item())
	require.Equal(t, 0, rep.Repointed)
	require.Equal(t, 1, rep.Failed)
	require.Equal(t, f.oldPath, f.storedRow(t).FilePath, "nothing was written")

	standing, voided := repointJournalRows(t, f.s, opID)
	require.Empty(t, standing, "a repoint that did not happen has no standing journal row")
	require.Len(t, voided, 1)
}

// An error the repoint code cannot classify may have been raised after the
// commit, so its journal row keeps standing (the rule the repairs writer
// follows): voiding it would leave an applied repoint that no revert can see.
func TestRepointBookFileRows_UnclassifiedErrorKeepsItsJournalRow(t *testing.T) {
	f := newRBFFixture(t, -1, "-")
	opID := "01RBFOPUNKNO0000000000000Z"
	rep := runRBF(t, &casRetryStore{pebbleAPI: f.s, failWith: errors.New("disk on fire")}, true, &opIDReporter{id: opID}, f.item())
	require.Equal(t, 1, rep.Failed)

	standing, voided := repointJournalRows(t, f.s, opID)
	require.Len(t, standing, 1, "the outcome is unknown, so the undo row stands")
	require.Empty(t, voided)
}

// failSecondJournalStore refuses the second journal write only: the first run
// of the callback journals, the second cannot, and the void that takes the
// first row back (a third write) goes through.
type failSecondJournalStore struct {
	*casRetryStore
	writes int
}

func (s *failSecondJournalStore) CreateOperationChange(c *database.OperationChange) error {
	s.writes++
	if s.writes == 2 {
		return errors.New("journal disk full")
	}
	return s.casRetryStore.CreateOperationChange(c)
}

// A callback that fails before changing a field wrote nothing, so the row an
// earlier run of it journaled is taken back.
func TestRepointBookFileRows_CallbackFailureVoidsTheEarlierRunsJournalRow(t *testing.T) {
	f := newRBFFixture(t, -1, "-")
	opID := "01RBFOPJRNFL0000000000000Z"
	st := &failSecondJournalStore{casRetryStore: &casRetryStore{pebbleAPI: f.s, extraRuns: 1}}
	rep := runRBF(t, st, true, &opIDReporter{id: opID}, f.item())
	require.Equal(t, 1, rep.Failed)
	require.Equal(t, f.oldPath, f.storedRow(t).FilePath, "nothing was written")

	standing, voided := repointJournalRows(t, f.s, opID)
	require.Empty(t, standing)
	require.Len(t, voided, 1)
}

// A row on another book's file (present, wrong size) moves to its own file. The
// other book's row and the wrong file itself are left alone, and the journal
// holds the row as it was.
func TestRepointBookFileRows_LiveReplacesWrongFile(t *testing.T) {
	f := newRBFFixture(t, -1, "-")
	wrong := []byte("another book's audio")
	writeRBFFile(t, f.oldPath, wrong)
	_, err := f.s.CreateBook(&database.Book{ID: rbfOtherBook, Title: "owner of the wrong file", FilePath: filepath.Dir(f.oldPath)})
	require.NoError(t, err)
	const ownerRow = "01RBFWRONG00000000000000AG"
	require.NoError(t, f.s.CreateBookFile(&database.BookFile{ID: ownerRow, BookID: rbfOtherBook,
		FilePath: f.oldPath, FileSize: int64(len(wrong))}))

	// What the row holds was measured from the wrong file.
	transcript := "This is another book."
	_, err = f.s.ModifyBookFile(f.book, f.row, func(r *database.BookFile) error {
		r.AcoustIDFingerprint = []byte{1, 2, 3, 4}
		r.AcoustIDFPVersion = 1
		r.IntroTranscription = &transcript
		r.Codec = "mp3"
		r.Title = "Chapter 1"
		return nil
	})
	require.NoError(t, err)

	it := f.item()
	it.ReplaceWrongFile = true
	opID := "01RBFOPWRONG000000000000ZZ"
	rep := runRBF(t, f.s, true, &opIDReporter{id: opID}, it)
	r := rep.Repoints[0]
	require.Equal(t, rbfStatusRepointed, r.Status, r.Reason+r.Error)
	require.True(t, r.WrongFileReplaced)
	require.Equal(t, int64(len(wrong)), r.OldDiskSize)
	require.Equal(t, []string{ownerRow}, r.OldPathOtherRows)
	require.NotContains(t, strings.Join(r.Warnings, "|"), "no other row records the wrong file")

	row := f.storedRow(t)
	require.Equal(t, f.newPath, row.FilePath)
	require.Empty(t, row.AcoustIDFingerprint, "the other book's fingerprint must not follow the row")
	require.Zero(t, row.AcoustIDFPVersion)
	require.Nil(t, row.IntroTranscription)
	require.Nil(t, row.Duration, "the length was the wrong file's; the backfill measures the right one")
	require.Empty(t, row.Codec)
	require.Equal(t, "Chapter 1", row.Title)
	require.Equal(t, 1, row.TrackNumber)
	owner, err := f.s.GetBookFileByID(rbfOtherBook, ownerRow)
	require.NoError(t, err)
	require.Equal(t, f.oldPath, owner.FilePath)
	got, err := os.ReadFile(f.oldPath)
	require.NoError(t, err)
	require.Equal(t, wrong, got)

	standing, _ := repointJournalRows(t, f.s, opID)
	require.Len(t, standing, 1)
	var old database.BookFile
	require.NoError(t, json.Unmarshal([]byte(standing[0].OldValue), &old))
	require.Equal(t, f.oldPath, old.FilePath)
	require.Equal(t, []byte{1, 2, 3, 4}, old.AcoustIDFingerprint, "the journal keeps what was cleared")
	require.NotNil(t, old.IntroTranscription)

	// A second run finds the row already on new_path.
	again := runRBF(t, f.s, true, nil, it)
	require.Equal(t, rbfStatusRefused, again.Repoints[0].Status)
	require.Contains(t, again.Repoints[0].Reason, "already points at new_path")
}

// Without the writer that can clear the wrong file's measurements, the row is
// left as it was rather than moved with another book's fingerprint.
func TestRepointBookFileRows_WrongFileNeedsTheClearingWriter(t *testing.T) {
	f := newRBFFixture(t, -1, "-")
	writeRBFFile(t, f.oldPath, []byte("another book's audio"))
	r := rbfResult{RowID: f.row, BookID: f.book, NewPath: f.newPath, OldPath: f.oldPath,
		RowSize: int64(len(f.content)), RowHash: f.contentHash, DiskSize: int64(len(f.content)),
		DiskHash: f.contentHash, WrongFileReplaced: true}
	reason := rbfApplyOne(rbfEnv{store: f.s}, &r, nil, "01RBFOPNOWRITER0000000000ZZ")
	require.Contains(t, reason, "cannot clear")
	require.Equal(t, f.oldPath, f.storedRow(t).FilePath)
}
