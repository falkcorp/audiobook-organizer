// file: internal/scanner/group_ownership_foreign_test.go
// version: 1.0.0
// guid: 8d3f6a21-5c7e-4b90-a2f4-71e0c9b5d386
// last-edited: 2026-12-04

package scanner

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/stretchr/testify/require"
)

// ptrOrEmpty is *s, or "" for nil, so a failed assertion prints a value.
func ptrOrEmpty(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// TestHandBack_OwnedPartOverAForeignBookAtItsPath is the owner's one-file part
// whose file has ANOTHER book at its path. A fragment consolidation moved the
// row of book Y on 01 to X and soft-deleted Y, or Y's FilePath is stale; the
// path index still names Y, so the save of X's part would read Y as "the book
// at this path" and write X's file hash and tags onto Y, minting a second row
// on 01 for a Y that has none. The group is refused whole on main; handing it
// back must not turn into that overwrite.
//
// The part is handed back carrying X's id and the save refuses it when the
// book it resolves is not X (saveBookToDatabase, under the scan lock). The
// three other owners' parts are still read, and the refusal is a recorded
// ownership skip: X stays flagged and the skip is the report that says why.
func TestHandBack_OwnedPartOverAForeignBookAtItsPath(t *testing.T) {
	names := []string{"01 The Joker.mp3", "02 The Riddler.mp3", "03 Two-Face.mp3", "04 The Penguin.mp3"}
	for _, tc := range []struct {
		name  string
		trash bool
	}{
		{"a live book with its row elsewhere", false},
		{"a trashed book with no rows", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSplitFolderFixture(t)
			base := time.Now().Add(-48 * time.Hour)
			var paths []string
			for _, n := range names {
				paths = append(paths, f.write(t, n, "", "Gotham Press", base))
			}
			// X owns 01 only and is keyed at the folder; B, C and D own the rest.
			x := f.book(t, "Album", f.dir, paths[0])
			others := make([]string, 0, len(paths)-1)
			for i := 1; i < len(paths); i++ {
				others = append(others, f.book(t, names[i], paths[i], paths[i]))
			}
			y := &database.Book{Title: "Alfred", FilePath: paths[0], FileHash: new("deadbeef")}
			if tc.trash {
				y.MarkedForDeletion = new(true)
			}
			yb, err := f.store.CreateBook(y)
			require.NoError(t, err)
			if !tc.trash {
				elsewhere := filepath.Join(t.TempDir(), "Alfred.mp3")
				require.NoError(t, os.WriteFile(elsewhere, []byte("elsewhere"), 0o644))
				require.NoError(t, f.store.CreateBookFile(&database.BookFile{BookID: yb.ID, FilePath: elsewhere, TrackNumber: 1}))
			}
			require.NoError(t, f.store.MarkNeedsRescan(x))
			at, err := f.store.GetBookByFilePath(paths[0])
			require.NoError(t, err)
			require.Equal(t, yb.ID, at.ID, "precondition: the path index names Y, not X")

			// The walk hands the group back: four parts, 01's carrying X's id.
			parts := f.group(t)
			require.Len(t, parts, len(names), "precondition: the group is handed back")

			refused := f.scan(t)

			require.Equal(t, 1, refused, "exactly the part over the foreign book is refused, and recorded")
			got, err := f.store.GetBookByID(yb.ID)
			require.NoError(t, err)
			require.Equal(t, "deadbeef", ptrOrEmpty(got.FileHash), "Y took X's file hash")
			require.Empty(t, f.publisher(t, yb.ID), "Y took X's file tags")
			rows, err := database.BookFileRowsAtPath(f.store, paths[0])
			require.NoError(t, err)
			require.Len(t, rows, 1, "01 gained a second owner")
			require.Equal(t, x, rows[0].BookID)
			require.Equal(t, tc.trash, got.IsSoftDeleted(), "Y's trash state changed")
			require.True(t, f.needsRescan(t, x), "the refused part's owner keeps its flag: the skip is what reports it")
			for _, id := range others {
				require.Equal(t, "Gotham Press", f.publisher(t, id), "an owner whose file has no foreign book was not read")
			}
		})
	}
}

// TestHandBack_TrashedOwnersAreNotRead is a folder whose every file belongs to
// a book in the trash. Main refuses the group (a trashed owner counts when no
// file has a live one, so a scan does not resurrect what the user deleted); the
// hand-back must not read, rewrite or revive any of them.
func TestHandBack_TrashedOwnersAreNotRead(t *testing.T) {
	names := []string{"01 The Joker.mp3", "02 The Riddler.mp3", "03 Two-Face.mp3", "04 The Penguin.mp3"}
	f := newSplitFolderFixture(t)
	base := time.Now().Add(-48 * time.Hour)
	var ids []string
	for _, n := range names {
		p := f.write(t, n, "", "Gotham Press", base)
		b, err := f.store.CreateBook(&database.Book{Title: n, FilePath: p, MarkedForDeletion: new(true), FileHash: new("deadbeef")})
		require.NoError(t, err)
		require.NoError(t, f.store.CreateBookFile(&database.BookFile{BookID: b.ID, FilePath: p, TrackNumber: 1}))
		ids = append(ids, b.ID)
	}
	f.scan(t)
	for i, id := range ids {
		b, err := f.store.GetBookByID(id)
		require.NoError(t, err)
		require.True(t, b.IsSoftDeleted(), "a trashed owner was revived")
		require.Equal(t, "deadbeef", ptrOrEmpty(b.FileHash), "a trashed owner was rewritten")
		require.Empty(t, f.publisher(t, id), "a trashed owner's file was read")
		// A book minted for a file would have taken a row on it beside the owner's.
		rows, err := database.BookFileRowsAtPath(f.store, f.paths(t)[i])
		require.NoError(t, err)
		require.Len(t, rows, 1, "a book was minted over a trashed owner's file")
		require.Equal(t, id, rows[0].BookID)
	}
}
