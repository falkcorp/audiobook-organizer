// file: internal/books/store/memdb_row_parity_test.go
// guid: 45ec0d34-347c-4b7c-b200-41f758221874

package store

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

// Every way the app edits, scans, repoints, moves or cleans up file rows must
// leave the stored row with every field it was not asked to change, and the
// memdb row equal to the stored one minus the heavy fields. The row starts with
// every field set, so a field that either copy drops shows up by name.
func TestFileRowWrites_KeepEveryFieldInBothCopies(t *testing.T) {
	type env struct {
		s      *PebbleStore
		row    *BookFile // as stored before the write
		bookID string
		other  string // a second book
	}
	const moved = "/lib/Rescan Preserve/moved.m4b"
	cases := map[string]struct {
		write   func(t *testing.T, e env)
		changes []string // fields the write is meant to change
	}{
		"edit": {func(t *testing.T, e env) {
			_, err := e.s.ModifyBookFile(e.bookID, e.row.ID, func(f *BookFile) error { f.Title = "Part One"; return nil })
			require.NoError(t, err)
		}, []string{"Title"}},
		"repoint": {func(t *testing.T, e env) {
			_, err := e.s.ModifyBookFileUnlessPathHeld(e.bookID, e.row.ID, func(f *BookFile) error {
				f.FilePath, f.Missing = moved, false
				return nil
			})
			require.NoError(t, err)
		}, []string{"FilePath", "Missing"}},
		"row read from memory and written back": {func(t *testing.T, e env) {
			rows, err := e.s.GetAllBookFilesCore()
			require.NoError(t, err)
			i := slices.IndexFunc(rows, func(c BookFileCore) bool { return c.ID == e.row.ID })
			require.GreaterOrEqual(t, i, 0)
			bf := rows[i].AsBookFile()
			bf.TrackNumber = 42
			require.NoError(t, e.s.UpdateBookFile(bf.ID, &bf))
			// The diagnostics are not kept on such a write, before or after rows
			// became BookFileCore (TestUpdateBookFile_IntentionalClearsLand).
		}, []string{"TrackNumber", "FingerprintFailureReason", "FingerprintFailureDetail", "FingerprintDiagnosticJSON"}},
		"scan": {func(t *testing.T, e env) {
			require.NoError(t, e.s.BatchUpsertScannedBookFiles([]ScannedBookFile{{File: scannerShapedRow(e.bookID, e.row.FilePath), Present: true}}))
		}, []string{"Missing", "OriginalFilename", "Format", "FileSize", "TrackNumber", "DiscNumber", "DiscCount"}},
		"combine and undo": {func(t *testing.T, e env) {
			require.NoError(t, e.s.MoveBookFilesToBook([]string{e.row.ID}, e.bookID, e.other))
			requireSameInMemory(t, e.s, e.other, e.row.ID)
			require.NoError(t, e.s.MoveBookFilesToBook([]string{e.row.ID}, e.other, e.bookID))
		}, nil},
		"duplicate row removed": {func(t *testing.T, e env) {
			dup := &BookFile{BookID: e.bookID, FilePath: moved}
			require.NoError(t, e.s.CreateBookFile(dup))
			_, err := e.s.DeleteBookFilesByIDs([]BookFileRef{{BookID: e.bookID, FileID: dup.ID}})
			require.NoError(t, err)
			for _, c := range memRows(t, e.s) {
				require.NotEqual(t, dup.ID, c.ID, "the deleted row is still in memory")
			}
		}, nil},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			s, err := NewPebbleStoreInMemory("db")
			require.NoError(t, err)
			defer s.Close()
			row, bookID := seedFullyPopulatedBookFile(t, s)
			other, err := s.CreateBook(&Book{Title: "Second Book"})
			require.NoError(t, err)
			requireSameInMemory(t, s, bookID, row.ID)

			tc.write(t, env{s, row, bookID, other.ID})

			after := requireSameInMemory(t, s, bookID, row.ID)
			var got []string
			bv, av := reflect.ValueOf(*row), reflect.ValueOf(*after)
			for i := range bv.NumField() {
				f := bv.Type().Field(i).Name
				if f != "UpdatedAt" && !slices.Contains(tc.changes, f) && !reflect.DeepEqual(bv.Field(i).Interface(), av.Field(i).Interface()) {
					got = append(got, f)
				}
			}
			require.Empty(t, got, "the write changed fields it was not asked to change")
		})
	}
}

// requireSameInMemory returns the stored row after checking that the memdb holds
// exactly it, minus the heavy fields.
func requireSameInMemory(t *testing.T, s *PebbleStore, bookID, fileID string) *BookFile {
	t.Helper()
	stored, err := s.getBookFileByID(bookID, fileID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	for _, c := range memRows(t, s) {
		if c.ID == fileID {
			// As JSON: the same UpdatedAt instant keeps its clock reading in memory.
			want, err := json.Marshal(stored.Core())
			require.NoError(t, err)
			have, err := json.Marshal(c)
			require.NoError(t, err)
			require.JSONEq(t, string(want), string(have), "the memdb row differs from the stored row")
			return stored
		}
	}
	t.Fatalf("file %s is not in the memdb", fileID)
	return nil
}

func memRows(t *testing.T, s *PebbleStore) []BookFileCore {
	t.Helper()
	require.True(t, s.IsMemReady())
	rows, err := s.mem().GetAllBookFilesCoreComplete()
	require.NoError(t, err)
	return rows
}
