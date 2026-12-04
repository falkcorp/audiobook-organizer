// file: internal/scanner/group_ownership_foreign_test.go
// version: 1.0.0
// guid: 8d3f6a21-5c7e-4b90-a2f4-71e0c9b5d386
// last-edited: 2026-12-04

package scanner

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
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

// TestHandBack_BlockedHashOnARefusedPartWritesNothing is the owned part over a
// foreign book at its path (TestHandBack_OwnedPartOverAForeignBookAtItsPath)
// whose file's content hash is on the block list. The blocked-hash branch used
// to return (nil, nil) BEFORE the handed-back refusal ran, and every caller
// reads nil as "saved": the worker then ran its by-path follow-ups -- the
// scan-cache stamp that clears NeedsRescan, the chapter synthesis -- and they
// landed on Y, a book this part was never handed to. Now the refusal comes
// first, and a blocked file is an explicit skip that no follow-up runs after.
//
// Y here has two rows elsewhere (live case) so chapter synthesis has files to
// build chapters from: a regression writes chapters onto Y, not nothing.
func TestHandBack_BlockedHashOnARefusedPartWritesNothing(t *testing.T) {
	names := []string{"01 The Joker.mp3", "02 The Riddler.mp3", "03 Two-Face.mp3", "04 The Penguin.mp3"}
	for _, tc := range []struct {
		name  string
		trash bool
	}{
		{"a live book with its rows elsewhere", false},
		{"a trashed book with no rows", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSplitFolderFixture(t)
			base := time.Now().Add(-48 * time.Hour)
			var paths []string
			for _, n := range names {
				paths = append(paths, f.write(t, n, "", "Gotham Press", base))
			}
			x := f.book(t, "Album", f.dir, paths[0])
			for i := 1; i < len(paths); i++ {
				f.book(t, names[i], paths[i], paths[i])
			}
			y := &database.Book{Title: "Alfred", FilePath: paths[0], FileHash: new("deadbeef")}
			if tc.trash {
				y.MarkedForDeletion = new(true)
			}
			yb, err := f.store.CreateBook(y)
			require.NoError(t, err)
			if !tc.trash {
				for i, n := range []string{"Alfred 1.mp3", "Alfred 2.mp3"} {
					elsewhere := filepath.Join(t.TempDir(), n)
					require.NoError(t, os.WriteFile(elsewhere, []byte("elsewhere "+n), 0o644))
					require.NoError(t, f.store.CreateBookFile(&database.BookFile{BookID: yb.ID, FilePath: elsewhere, TrackNumber: i + 1}))
				}
			}
			require.NoError(t, f.store.MarkNeedsRescan(x))
			require.NoError(t, f.store.MarkNeedsRescan(yb.ID))

			hash, err := ComputeFileHash(paths[0])
			require.NoError(t, err)
			require.NoError(t, f.store.AddBlockedHash(hash, "test"))
			require.Len(t, f.group(t), len(names), "precondition: the group is handed back")

			skipped := f.scan(t)

			require.Equal(t, 1, skipped, "the blocked, refused part is a recorded skip, not a save")
			got, err := f.store.GetBookByID(yb.ID)
			require.NoError(t, err)
			require.Equal(t, "deadbeef", ptrOrEmpty(got.FileHash), "Y took X's file hash")
			require.True(t, got.NeedsRescan != nil && *got.NeedsRescan, "a by-path follow-up cleared Y's NeedsRescan")
			require.Equal(t, tc.trash, got.IsSoftDeleted(), "Y's trash state changed")
			chapters, err := f.store.GetChaptersForBook(yb.ID)
			require.NoError(t, err)
			require.Empty(t, chapters, "chapters were written onto Y")
			rows, err := database.BookFileRowsAtPath(f.store, paths[0])
			require.NoError(t, err)
			require.Len(t, rows, 1, "01 gained a second owner")
			require.Equal(t, x, rows[0].BookID)
			require.True(t, f.needsRescan(t, x), "X keeps its flag: the skip is what reports it")
		})
	}
}

// TestSave_BlockedHashIsASkipNoFollowUpRunsAfter is the ungrouped case, on
// main's own path: a single file whose hash is blocked, at a path a rowless
// book holds. It is counted as a skip, and none of the worker's by-path
// follow-ups runs for it (no book_file row minted at the path, the flag the
// book carries left as it was).
func TestSave_BlockedHashIsASkipNoFollowUpRunsAfter(t *testing.T) {
	f := newSplitFolderFixture(t)
	p := f.write(t, "01 The Joker.mp3", "", "Gotham Press", time.Now().Add(-48*time.Hour))
	z, err := f.store.CreateBook(&database.Book{Title: "Alfred", FilePath: p})
	require.NoError(t, err)
	require.NoError(t, f.store.MarkNeedsRescan(z.ID))
	hash, err := ComputeFileHash(p)
	require.NoError(t, err)
	require.NoError(t, f.store.AddBlockedHash(hash, "test"))

	skips := &OwnershipSkips{}
	ctx := withOwnershipSkips(context.Background(), skips)
	books := []Book{{FilePath: p, Title: "The Joker", Author: "Gotham Press", Format: ".mp3"}}
	require.NoError(t, ProcessBooksParallel(ctx, books, 1, nil, logger.New("test")))

	require.Equal(t, 1, skips.Total(), "a blocked file is a recorded skip")
	rows, err := database.BookFileRowsAtPath(f.store, p)
	require.NoError(t, err)
	require.Empty(t, rows, "a book_file row was minted for a file that was not saved")
	require.True(t, f.needsRescan(t, z.ID), "the by-path stamp cleared the flag of a book that was not saved")
	chapters, err := f.store.GetChaptersForBook(z.ID)
	require.NoError(t, err)
	require.Empty(t, chapters)
}

// TestHandBackTarget_StillHoldsRereadsTheRowlessBook pins the lock-time
// re-check of a part handed back to a ROWLESS live book (an ownerless file the
// walk read as the book at its path). That book may gain a row of its own
// elsewhere, or another book may claim the file, between the walk and the
// save; either way it is no longer the rowless book the walk saw, and the save
// must refuse rather than write the file onto it.
func TestHandBackTarget_StillHoldsRereadsTheRowlessBook(t *testing.T) {
	setup := func(t *testing.T) (*splitFolderFixture, string, string) {
		f := newSplitFolderFixture(t)
		p := f.write(t, "01 The Joker.mp3", "", "Gotham Press", time.Now().Add(-48*time.Hour))
		z, err := f.store.CreateBook(&database.Book{Title: "Alfred", FilePath: p})
		require.NoError(t, err)
		target := handBackTarget{bookID: z.ID, rowless: true}
		why, err := target.stillHolds(f.store, p)
		require.NoError(t, err)
		require.Empty(t, why, "precondition: Z is the rowless live book at the path")
		return f, p, z.ID
	}
	save := func(t *testing.T, p, z string) (*ownershipSkip, error) {
		book := &Book{FilePath: p, Title: "The Joker", Author: "Gotham Press", Format: ".mp3",
			handBack: handBackTarget{bookID: z, rowless: true}}
		return saveBookToDatabase(context.Background(), book)
	}

	t.Run("the book gains a row elsewhere", func(t *testing.T) {
		f, p, z := setup(t)
		elsewhere := filepath.Join(t.TempDir(), "Alfred.mp3")
		require.NoError(t, os.WriteFile(elsewhere, []byte("elsewhere"), 0o644))
		require.NoError(t, f.store.CreateBookFile(&database.BookFile{BookID: z, FilePath: elsewhere, TrackNumber: 1}))

		why, err := handBackTarget{bookID: z, rowless: true}.stillHolds(f.store, p)
		require.NoError(t, err)
		require.NotEmpty(t, why, "a book with a row of its own is not the rowless book it was read as")

		skip, err := save(t, p, z)
		require.ErrorIs(t, err, errFileOwnedByOtherBook)
		require.NotNil(t, skip)
		require.Equal(t, []string{z}, skip.Owners)
		rows, err := database.BookFileRowsAtPath(f.store, p)
		require.NoError(t, err)
		require.Empty(t, rows, "the refused save minted a row on the file")
	})

	t.Run("another book claims the file", func(t *testing.T) {
		f, p, z := setup(t)
		w, err := f.store.CreateBook(&database.Book{Title: "Robin", FilePath: filepath.Join(t.TempDir(), "Robin.mp3")})
		require.NoError(t, err)
		require.NoError(t, f.store.CreateBookFile(&database.BookFile{BookID: w.ID, FilePath: p, TrackNumber: 1}))

		why, err := handBackTarget{bookID: z, rowless: true}.stillHolds(f.store, p)
		require.NoError(t, err)
		require.NotEmpty(t, why, "a file another book claims is not the rowless book's")

		// The save is refused here by the ownership check (the file has an
		// owner) before the hand-back check; either refusal is the outcome.
		_, err = save(t, p, z)
		require.ErrorIs(t, err, errFileOwnedByOtherBook)
		rows, err := database.BookFileRowsAtPath(f.store, p)
		require.NoError(t, err)
		require.Len(t, rows, 1, "the refused save minted a row beside the claim")
		require.Equal(t, w.ID, rows[0].BookID)
	})

	t.Run("the book holds only the row its own scan of the file minted", func(t *testing.T) {
		f, p, z := setup(t)
		require.NoError(t, f.store.CreateBookFile(&database.BookFile{BookID: z, FilePath: p, TrackNumber: 1}))
		why, err := handBackTarget{bookID: z, rowless: true}.stillHolds(f.store, p)
		require.NoError(t, err)
		require.Empty(t, why, "the part's own row is not a reason to refuse its second save")

		// With a row of another file beside it the book is no longer that book.
		elsewhere := filepath.Join(t.TempDir(), "Alfred.mp3")
		require.NoError(t, os.WriteFile(elsewhere, []byte("elsewhere"), 0o644))
		require.NoError(t, f.store.CreateBookFile(&database.BookFile{BookID: z, FilePath: elsewhere, TrackNumber: 2}))
		why, err = handBackTarget{bookID: z, rowless: true}.stillHolds(f.store, p)
		require.NoError(t, err)
		require.NotEmpty(t, why)
	})

	t.Run("the book left the path", func(t *testing.T) {
		f, p, z := setup(t)
		moved := filepath.Join(t.TempDir(), "Alfred.mp3")
		b, err := f.store.GetBookByID(z)
		require.NoError(t, err)
		b.FilePath = moved
		_, err = f.store.UpdateBook(z, b)
		require.NoError(t, err)

		why, err := handBackTarget{bookID: z, rowless: true}.stillHolds(f.store, p)
		require.NoError(t, err)
		require.NotEmpty(t, why)
	})
}

// TestSave_HandedBackRefusalPrecedesTheBlockedHashSkip pins the order of the
// save's checks, which TestHandBack_BlockedHashOnARefusedPartWritesNothing
// cannot (there either check alone stops the writes): a part handed back to X
// over a foreign book Y is refused as a hand-back refusal naming X, before the
// file is hashed, so the walk's verdict and the save's agree even when the file
// is also on the block list. The blocked-hash skip carries no owner and would
// report the wrong reason.
func TestSave_HandedBackRefusalPrecedesTheBlockedHashSkip(t *testing.T) {
	f := newSplitFolderFixture(t)
	p := f.write(t, "01 The Joker.mp3", "", "Gotham Press", time.Now().Add(-48*time.Hour))
	x := f.book(t, "Album", f.dir, p)
	y, err := f.store.CreateBook(&database.Book{Title: "Alfred", FilePath: p})
	require.NoError(t, err)
	trashed := true
	y.MarkedForDeletion = &trashed
	_, err = f.store.UpdateBook(y.ID, y)
	require.NoError(t, err)
	hash, err := ComputeFileHash(p)
	require.NoError(t, err)
	require.NoError(t, f.store.AddBlockedHash(hash, "test"))

	book := &Book{FilePath: p, Title: "The Joker", Author: "Gotham Press", Format: ".mp3",
		handBack: handBackTarget{bookID: x}}
	skip, err := saveBookToDatabase(context.Background(), book)

	require.ErrorIs(t, err, errFileOwnedByOtherBook, "the blocked-hash skip pre-empted the hand-back refusal")
	require.NotErrorIs(t, err, errFileHashBlocked)
	require.NotNil(t, skip)
	require.Equal(t, []string{x}, skip.Owners)
	require.Contains(t, skip.Reason, "handed back to book "+x)
}

// TestSaveBookAndReportPath_SecondSaveOfARowlessBoundPart is the inline AI
// phase's second save (saveBookAndReportPath) of a part handed back to a
// ROWLESS book. The worker's first save and createSingleFileBookFile have given
// that book the row of the part's own file by then; the second save must not
// read that row as the book having stopped being rowless, or the AI phase
// reports nothing saved and its scan-cache stamp is never written.
//
// A row of the book for another file, or another book's claim on the file,
// still refuses the second save (TestHandBackTarget_StillHoldsRereadsTheRowlessBook).
func TestSaveBookAndReportPath_SecondSaveOfARowlessBoundPart(t *testing.T) {
	f := newSplitFolderFixture(t)
	p := f.write(t, "01 The Joker.mp3", "", "Gotham Press", time.Now().Add(-48*time.Hour))
	z, err := f.store.CreateBook(&database.Book{Title: "Alfred", FilePath: p})
	require.NoError(t, err)
	book := &Book{FilePath: p, Title: "The Joker", Author: "Gotham Press", Format: ".mp3",
		handBack: handBackTarget{bookID: z.ID, rowless: true}}
	ctx := context.Background()

	// The worker's first save, then its by-path follow-up that mints the row.
	saved, err := saveBookUnderScanLock(ctx, book, saveBook)
	require.NoError(t, err)
	require.True(t, saved, "precondition: the first save is not refused")
	createSingleFileBookFile(book, logger.New("test"))
	rows, err := f.store.GetBookFiles(z.ID)
	require.NoError(t, err)
	require.Len(t, rows, 1, "precondition: the part's own row is minted")
	require.Equal(t, p, rows[0].FilePath)

	reported, err := saveBookAndReportPath(ctx, book)

	require.NoError(t, err)
	require.Equal(t, p, reported, "the second save was refused: the AI phase has nothing to stamp")
	rows, err = f.store.GetBookFiles(z.ID)
	require.NoError(t, err)
	require.Len(t, rows, 1, "the second save left the book with one row")
	all, err := database.BookFileRowsAtPath(f.store, p)
	require.NoError(t, err)
	require.Len(t, all, 1)
}
