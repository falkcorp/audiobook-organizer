// file: internal/maintenance/jobs/dedup_books_follow_test.go
// guid: 4b9bd89f-5e61-44dc-8131-68307a3cc275

package jobs

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/maintenance"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
)

// ddTestOpID is the operation the merge tests journal under: an apply with
// no operation is refused (ddPlanFollow).
const ddTestOpID = "op-dedup-test"

// ddTestCtx is the context the kind shell gives a run: it carries the
// operation the merges journal under.
func ddTestCtx() context.Context {
	return maintenance.WithOperationID(context.Background(), ddTestOpID)
}

func ddReader(t *testing.T, s *database.PebbleStore) string {
	t.Helper()
	u, err := s.CreateUser("reader", "reader@example.com", "bcrypt", "x", []string{"user"}, "active")
	require.NoError(t, err)
	return u.ID
}

func ddSyncTarget(t *testing.T, s *database.PebbleStore, syncID string) string {
	t.Helper()
	item, err := s.ResolveSyncItem(syncID)
	require.NoError(t, err)
	require.NotNil(t, item, "sync id %s resolves to nothing", syncID)
	return item.CurrentBookID
}

func ddLedger(t *testing.T, s *database.PebbleStore, opID string) map[string]int {
	t.Helper()
	changes, err := s.GetOperationChanges(opID)
	require.NoError(t, err)
	out := map[string]int{}
	for _, c := range changes {
		_, classified := database.ClassifyChangeType(c.ChangeType)
		require.True(t, classified, "ledger row %s landed under a change type nobody classified", c.ChangeType)
		out[c.ChangeType]++
	}
	return out
}

// ddWholeCopy is phase 2's normal pair: keeper and dup name the same audio
// file, each with its own book_file row for it, and the file runs a whole
// book (8 h), so the dup is a copy and its state follows by the whole-book
// rule.
func ddWholeCopy(t *testing.T, s *database.PebbleStore) (keeper, dup *database.Book, keepRow, dupRow *database.BookFile) {
	t.Helper()
	const shared = "/lib/Author/Book/book.m4b"
	keeper = ddMustBook(t, s, &database.Book{Title: "Book", FilePath: shared})
	dup = ddMustBook(t, s, &database.Book{Title: "Book", FilePath: shared})
	whole := func(bookID string) *database.BookFile {
		return ddMustFile(t, s, &database.BookFile{BookID: bookID, FilePath: shared, FileSize: 400 << 20, Duration: database.Secs(8 * 3600)})
	}
	keepRow, dupRow = whole(keeper.ID), whole(dup.ID)
	return ddMustGet(t, s, keeper.ID), ddMustGet(t, s, dup.ID), keepRow, dupRow
}

func ddRowIDs(t *testing.T, s *database.PebbleStore, bookID string) []string {
	t.Helper()
	files, err := s.GetBookFiles(bookID)
	require.NoError(t, err)
	ids := make([]string, len(files))
	for i := range files {
		ids[i] = files[i].ID
	}
	return ids
}

// A dup somebody listened to: their position, finished state and ABS item id
// land on the keeper, every step is journaled, and reverting the operation
// puts the dup back as it was -- live, at its path, owning its own row (the
// keeper keeps its row for the same path), with its state and its own sync
// id -- and takes the carried state back off the keeper.
func TestDDMergeDuplicateBook_ListenedDupFollowsAndRevertRestoresIt(t *testing.T) {
	s := ddRealStore(t)
	keeper, dup, keepRow, dupRow := ddWholeCopy(t, s)
	require.NoError(t, s.CreateExternalIDMapping(&database.ExternalIDMapping{Source: "itunes", ExternalID: "PID-D", BookID: dup.ID}))
	user := ddReader(t, s)
	require.NoError(t, s.SetUserPosition(user, dup.ID, "seg-1", 1234))
	require.NoError(t, s.SetUserBookState(&database.UserBookState{UserID: user, BookID: dup.ID,
		Status: database.UserBookStatusFinished, ProgressPct: 100}))
	dupSync, err := s.MintOrGetSyncID(dup.ID)
	require.NoError(t, err)

	require.NoError(t, ddMergeDuplicateBookSim(s, nil, ddTestOpID, keeper, dup, false))

	pos, err := s.ListUserPositionsForBook(user, keeper.ID)
	require.NoError(t, err)
	require.Len(t, pos, 1, "the keeper holds the dup's position")
	require.InDelta(t, 1234, pos[0].PositionSeconds, 0.01, "a whole copy lands at the same second")
	st, err := s.GetUserBookState(user, keeper.ID)
	require.NoError(t, err)
	require.NotNil(t, st)
	require.Equal(t, database.UserBookStatusFinished, st.Status, "finished is sticky across a whole copy")
	left, err := merge.BookHasCarryableUserState(s, dup.ID)
	require.NoError(t, err)
	require.False(t, left, "nothing of the reader's is left on the retired dup")
	require.Equal(t, keeper.ID, ddSyncTarget(t, s, dupSync), "the dup's ABS item id resolves to the keeper")
	require.True(t, ddMustGet(t, s, dup.ID).IsSoftDeleted())
	require.ElementsMatch(t, []string{keepRow.ID, dupRow.ID}, ddRowIDs(t, s, keeper.ID))

	ledger := ddLedger(t, s, ddTestOpID)
	require.Equal(t, 2, ledger[undo.ChangeTypeUserStateFollow], "the before-snapshot and the follow")
	require.Equal(t, 1, ledger[undo.ChangeTypeBookFileReassign])
	require.Equal(t, 1, ledger[undo.ChangeTypeExternalIDReassign])
	require.Equal(t, 1, ledger[undo.ChangeTypeBookPathUpdate])
	require.Equal(t, 1, ledger[undo.ChangeTypeBookSoftDelete])

	rr, err := audiobooks.NewRevertService(s).RevertOperation(ddTestOpID)
	require.NoError(t, err)
	require.Zero(t, rr.Failed, "%+v", rr)
	require.Zero(t, rr.NotRestorable, "%+v", rr)

	back := ddMustGet(t, s, dup.ID)
	require.False(t, back.IsSoftDeleted(), "the revert restores the dup")
	require.Equal(t, keeper.FilePath, back.FilePath, "and its path")
	require.Equal(t, []string{dupRow.ID}, ddRowIDs(t, s, dup.ID), "the dup owns its own row again")
	require.Equal(t, []string{keepRow.ID}, ddRowIDs(t, s, keeper.ID), "the keeper keeps only its own")
	m, err := s.GetBookByExternalID("itunes", "PID-D")
	require.NoError(t, err)
	require.Equal(t, dup.ID, m, "the dup's external id is its own again")
	pos, err = s.ListUserPositionsForBook(user, dup.ID)
	require.NoError(t, err)
	require.Len(t, pos, 1, "the position is back on the dup")
	require.InDelta(t, 1234, pos[0].PositionSeconds, 0.01)
	pos, err = s.ListUserPositionsForBook(user, keeper.ID)
	require.NoError(t, err)
	require.Empty(t, pos, "the carried position is taken back off the keeper")
	require.Equal(t, dup.ID, ddSyncTarget(t, s, dupSync), "the revert clears the redirect")
}

// A dup nobody listened to still journals its follow, because the follow
// records the redirect: an ABS client that cached the dup's item id opens
// the keeper, and the revert clears it.
func TestDDMergeDuplicateBook_NeverListenedDupRedirectsAndRevertClearsIt(t *testing.T) {
	s := ddRealStore(t)
	keeper, dup, _, _ := ddWholeCopy(t, s)
	dupSync, err := s.MintOrGetSyncID(dup.ID)
	require.NoError(t, err)

	require.NoError(t, ddMergeDuplicateBookSim(s, nil, ddTestOpID, keeper, dup, false))
	require.Equal(t, keeper.ID, ddSyncTarget(t, s, dupSync))
	require.Equal(t, 1, ddLedger(t, s, ddTestOpID)[undo.ChangeTypeUserStateFollow], "one follow row, no snapshot")

	rr, err := audiobooks.NewRevertService(s).RevertOperation(ddTestOpID)
	require.NoError(t, err)
	require.Zero(t, rr.Failed, "%+v", rr)
	require.False(t, ddMustGet(t, s, dup.ID).IsSoftDeleted())
	require.Equal(t, dup.ID, ddSyncTarget(t, s, dupSync), "the revert clears the redirect")
}

// A chapter-sized dup that holds a later chapter is a slice of the keeper:
// its finished state does not finish the whole book, and its position lands
// at its chapter's offset in the keeper's timeline.
func TestDDMergeDuplicateBook_ChapterDupFollowsAsASlice(t *testing.T) {
	s := ddRealStore(t)
	keeper := ddMustBook(t, s, &database.Book{Title: "Book", FilePath: "/lib/Author/Book/01.mp3"})
	dup := ddMustBook(t, s, &database.Book{Title: "Book", FilePath: "/lib/Author/Book/02.mp3"})
	ddMustFile(t, s, &database.BookFile{BookID: keeper.ID, FilePath: "/lib/Author/Book/01.mp3", TrackNumber: 1})
	ddMustFile(t, s, &database.BookFile{BookID: dup.ID, FilePath: "/lib/Author/Book/02.mp3", TrackNumber: 2})
	user := ddReader(t, s)
	require.NoError(t, s.SetUserPosition(user, dup.ID, "seg-1", 100))
	require.NoError(t, s.SetUserBookState(&database.UserBookState{UserID: user, BookID: dup.ID,
		Status: database.UserBookStatusFinished, ProgressPct: 100}))

	require.NoError(t, ddMergeDuplicateBookSim(s, nil, ddTestOpID, ddMustGet(t, s, keeper.ID), ddMustGet(t, s, dup.ID), false))

	pos, err := s.ListUserPositionsForBook(user, keeper.ID)
	require.NoError(t, err)
	require.Len(t, pos, 1)
	require.InDelta(t, 700, pos[0].PositionSeconds, 0.01, "chapter 2 starts after the keeper's 600 s chapter 1")
	st, err := s.GetUserBookState(user, keeper.ID)
	require.NoError(t, err)
	if st != nil {
		require.NotEqual(t, database.UserBookStatusFinished, st.Status, "a finished chapter never finishes the book")
	}
}

func TestDDSliceOffset(t *testing.T) {
	row := func(track, sec int) database.BookFile {
		f := database.BookFile{TrackNumber: track}
		if sec > 0 {
			f.Duration = database.Secs(sec)
		}
		return f
	}
	keep := []database.BookFile{row(1, 300), row(2, 400)}
	require.Equal(t, merge.SliceMapping{OffsetSeconds: 700, Mappable: true}, ddSliceOffset(keep, []database.BookFile{row(3, 50)}))
	require.Equal(t, merge.SliceMapping{OffsetSeconds: 300, Mappable: true},
		ddSliceOffset([]database.BookFile{row(1, 300), row(3, 500)}, []database.BookFile{row(2, 50)}), "a dup between the keeper's tracks")
	require.False(t, ddSliceOffset(keep, []database.BookFile{row(2, 50)}).Mappable, "a track both books hold")
	require.False(t, ddSliceOffset(keep, []database.BookFile{row(0, 50)}).Mappable, "a dup with no track number")
	require.False(t, ddSliceOffset([]database.BookFile{row(1, 0), row(2, 400)}, []database.BookFile{row(3, 50)}).Mappable, "an unknown earlier duration")
}

// ddFailingPositions is a store whose user-position writes fail, so a
// follow cannot carry anybody's position.
type ddFailingPositions struct{ *database.PebbleStore }

func (ddFailingPositions) SetUserPosition(string, string, string, float64) error {
	return errors.New("simulated position write failure")
}

func (ddFailingPositions) SetUserPositionAt(string, string, string, float64, time.Time) error {
	return errors.New("simulated position write failure")
}

// A dup whose listening state cannot follow is kept: live, at its path,
// owning its files and ids, with no soft-delete row. Nothing was retired, so
// nobody's progress sits on a book the purge removes, and the failure is
// counted as one, not as a refusal.
func TestDDMergeDuplicateBook_CarryFailureKeepsTheDup(t *testing.T) {
	s := ddRealStore(t)
	keeper, dup, _, dupRow := ddWholeCopy(t, s)
	user := ddReader(t, s)
	require.NoError(t, s.SetUserPosition(user, dup.ID, "seg-1", 1234))

	err := ddMergeDuplicateBookSim(ddFailingPositions{s}, nil, ddTestOpID, keeper, dup, false)
	require.Error(t, err)
	require.False(t, errors.Is(err, errDDRefused), "the follow wrote; this is a failure, not a refusal: %v", err)
	var tally ddTally
	tally.record(err)
	require.Equal(t, 1, tally.failed)

	got := ddMustGet(t, s, dup.ID)
	require.False(t, got.IsSoftDeleted(), "the dup is kept")
	require.Equal(t, keeper.FilePath, got.FilePath)
	require.Equal(t, []string{dupRow.ID}, ddRowIDs(t, s, dup.ID), "its files never moved")
	require.Zero(t, ddLedger(t, s, ddTestOpID)[undo.ChangeTypeBookSoftDelete])
	left, err := merge.BookHasCarryableUserState(s, dup.ID)
	require.NoError(t, err)
	require.True(t, left, "the reader's state is still on the live dup (or its pending repair)")
}

// An apply with no operation to journal under is refused before it writes.
func TestDDMergeDuplicateBook_NoOperationIsRefused(t *testing.T) {
	s := ddRealStore(t)
	keeper, dup, _, dupRow := ddWholeCopy(t, s)
	err := ddMergeDuplicateBookSim(s, nil, "", keeper, dup, false)
	require.ErrorIs(t, err, errDDRefused)
	require.ErrorIs(t, err, errDDCannotCarry)
	require.False(t, ddMustGet(t, s, dup.ID).IsSoftDeleted())
	require.Equal(t, []string{dupRow.ID}, ddRowIDs(t, s, dup.ID))
	// A dry run needs no operation.
	require.NoError(t, ddMergeDuplicateBookSim(s, newDDSim(), "", keeper, dup, true))
}

// Apply holds the merge lock: a merge, combine, carry or revert that holds
// it makes the dedup wait, so the two never interleave on the same books.
// A dry run takes no lock.
func TestDDMergeDuplicateBook_ApplyWaitsForTheMergeLock(t *testing.T) {
	s := ddRealStore(t)
	keeper, dup, _, _ := ddWholeCopy(t, s)

	merge.LockMergeRMW()
	require.NoError(t, ddMergeDuplicateBookSim(s, newDDSim(), ddTestOpID, keeper, dup, true), "a dry run does not wait")
	done := make(chan error, 1)
	go func() { done <- ddMergeDuplicateBookSim(s, nil, ddTestOpID, keeper, dup, false) }()
	select {
	case err := <-done:
		merge.UnlockMergeRMW()
		t.Fatalf("the apply ran while another holder had the merge lock: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	require.False(t, ddMustGet(t, s, dup.ID).IsSoftDeleted())
	merge.UnlockMergeRMW()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("the apply did not finish after the merge lock was released")
	}
	require.True(t, ddMustGet(t, s, dup.ID).IsSoftDeleted())
}

// A dedup run beside merges that take the same locks in the documented
// order (booklock, then the merge lock): run under -race with a deadline,
// so a lock-order inversion shows as a hang and a data race as a failure.
func TestDedupBooks_RunBesideMergesDoesNotDeadlock(t *testing.T) {
	s := ddRealStore(t)
	for range 4 {
		ddWholeCopy(t, s)
	}
	others := make([][2]string, 4)
	for i := range others {
		a := ddMustBook(t, s, &database.Book{Title: "Other", FilePath: "/lib/Other/a.m4b"})
		b := ddMustBook(t, s, &database.Book{Title: "Other", FilePath: "/lib/Other/b.m4b"})
		others[i] = [2]string{a.ID, b.ID}
	}
	done := make(chan error, 2)
	go func() { done <- (&dedupBooksJob{}).Run(ddTestCtx(), s, ddJobReporter{}, false) }()
	go func() {
		for _, pair := range others {
			// Another merge-family writer: the books, then the merge lock.
			release, err := booklock.HoldGroups(context.Background(), s, pair[0], pair[1])
			if err != nil {
				done <- err
				return
			}
			merge.LockMergeRMW()
			_, _ = s.ModifyBook(pair[1], func(b *database.Book) error { b.Title = "Other (merged)"; return nil })
			merge.UnlockMergeRMW()
			release()
		}
		done <- nil
	}()
	for range 2 {
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(2 * time.Minute):
			t.Fatal("dedup-books and a merge deadlocked")
		}
	}
}
