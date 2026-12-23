// file: internal/maintenance/jobs/dedup_books_follow_test.go
// guid: 4b9bd89f-5e61-44dc-8131-68307a3cc275

package jobs

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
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
	return ddWholeCopyAt(t, s, "/lib/Author/Book/book.m4b")
}

func ddWholeCopyAt(t *testing.T, s *database.PebbleStore, shared string) (keeper, dup *database.Book, keepRow, dupRow *database.BookFile) {
	t.Helper()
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
	ino, err := s.MintOrGetSyncFileID(dup.ID, dupRow.ID)
	require.NoError(t, err)

	require.NoError(t, ddMergeDuplicateBookSim(s, nil, ddTestOpID, keeper, dup, false))

	moved, found, err := s.GetSyncFileID(keeper.ID, dupRow.ID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, ino, moved, "the moved file keeps its ABS ino under the keeper")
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
	// Known gap, pinned: the book_file_reassign revert moves the row back but
	// not its sync_file id, so the file's ABS ino stays under the keeper and
	// the restored dup's file gets a new one when it is next listed.
	_, found, err = s.GetSyncFileID(dup.ID, dupRow.ID)
	require.NoError(t, err)
	require.False(t, found, "if this fails the revert now carries the ino back: update the report and the comment in dedup_books_follow.go")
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
	dupSync, err := s.MintOrGetSyncID(dup.ID)
	require.NoError(t, err)

	err = ddMergeDuplicateBookSim(ddFailingPositions{s}, nil, ddTestOpID, keeper, dup, false)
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
	require.Equal(t, dup.ID, ddSyncTarget(t, s, dupSync), "a kept dup's ABS item id opens the dup, not the keeper")
}

// ddFailingFollow is a store whose position writes and pending-repair
// record both fail, so the follow itself returns an error: with the record
// written, the merge package returns nil and leaves the rest to its sweep
// (merge.followOneLoser), as it does for CombineBooks.
type ddFailingFollow struct{ ddFailingPositions }

func (f ddFailingFollow) SetRaw(key string, value []byte) error {
	if strings.HasPrefix(key, merge.PendingUserStateRepairPrefix) {
		return errors.New("simulated pending-record failure")
	}
	return f.PebbleStore.SetRaw(key, value)
}

// A follow that errors keeps the dup live and opening itself.
func TestDDMergeDuplicateBook_FollowErrorKeepsTheDupAndItsIdentity(t *testing.T) {
	s := ddRealStore(t)
	keeper, dup, _, dupRow := ddWholeCopy(t, s)
	user := ddReader(t, s)
	require.NoError(t, s.SetUserPosition(user, dup.ID, "seg-1", 1234))
	dupSync, err := s.MintOrGetSyncID(dup.ID)
	require.NoError(t, err)

	err = ddMergeDuplicateBookSim(ddFailingFollow{ddFailingPositions{s}}, nil, ddTestOpID, keeper, dup, false)
	require.Error(t, err)
	require.False(t, ddMustGet(t, s, dup.ID).IsSoftDeleted())
	require.Equal(t, []string{dupRow.ID}, ddRowIDs(t, s, dup.ID))
	require.Equal(t, dup.ID, ddSyncTarget(t, s, dupSync))
	require.Zero(t, ddLedger(t, s, ddTestOpID)[undo.ChangeTypeBookSoftDelete])
}

// A listened dup that is a piece of the keeper with no known place in it
// (both rows say track 1) is refused before anything is written: followed,
// its position would land nowhere and be gone from both books. The same dup
// nobody listened to is merged.
func TestDDMergeDuplicateBook_UnmappableListenedDupIsRefused(t *testing.T) {
	seed := func(t *testing.T, s *database.PebbleStore) (keeper, dup *database.Book) {
		keeper = ddMustBook(t, s, &database.Book{Title: "Book", FilePath: "/lib/Author/Book/a.mp3"})
		dup = ddMustBook(t, s, &database.Book{Title: "Book", FilePath: "/lib/Author/Book/b.mp3"})
		ddMustFile(t, s, &database.BookFile{BookID: keeper.ID, FilePath: "/lib/Author/Book/a.mp3", TrackNumber: 1})
		ddMustFile(t, s, &database.BookFile{BookID: dup.ID, FilePath: "/lib/Author/Book/b.mp3", TrackNumber: 1})
		return ddMustGet(t, s, keeper.ID), ddMustGet(t, s, dup.ID)
	}
	t.Run("listened", func(t *testing.T) {
		s := ddRealStore(t)
		keeper, dup := seed(t, s)
		user := ddReader(t, s)
		require.NoError(t, s.SetUserPosition(user, dup.ID, "seg-1", 100))
		dupSync, err := s.MintOrGetSyncID(dup.ID)
		require.NoError(t, err)

		dryErr := ddMergeDuplicateBookSim(s, newDDSim(), "", keeper, dup, true)
		require.ErrorIs(t, dryErr, errDDRefused, "the dry run counts it refused too")
		err = ddMergeDuplicateBookSim(s, nil, ddTestOpID, keeper, dup, false)
		require.ErrorIs(t, err, errDDRefused)
		require.ErrorIs(t, err, errDDCannotCarry)
		require.False(t, ddMustGet(t, s, dup.ID).IsSoftDeleted())
		pos, err := s.ListUserPositionsForBook(user, dup.ID)
		require.NoError(t, err)
		require.Len(t, pos, 1, "the position stays on the dup")
		require.Equal(t, dup.ID, ddSyncTarget(t, s, dupSync))
		require.Empty(t, ddLedger(t, s, ddTestOpID), "nothing was written")
	})
	t.Run("never listened", func(t *testing.T) {
		s := ddRealStore(t)
		keeper, dup := seed(t, s)
		require.NoError(t, ddMergeDuplicateBookSim(s, nil, ddTestOpID, keeper, dup, false))
		require.True(t, ddMustGet(t, s, dup.ID).IsSoftDeleted())
	})
}

func ddLivePrimaries(t *testing.T, s *database.PebbleStore, gid string) []string {
	t.Helper()
	members, err := s.GetBooksByVersionGroup(gid)
	require.NoError(t, err)
	var out []string
	for _, m := range members {
		if !m.IsSoftDeleted() && m.IsPrimaryVersion != nil && *m.IsPrimaryVersion {
			out = append(out, m.ID)
		}
	}
	return out
}

// The dup is G's primary and the keeper a non-primary member: the merge
// hands primary to the keeper and journals the demote and the hand-off note,
// and the revert makes the dup G's only live primary again.
func TestDDMergeDuplicateBook_PrimaryDupHandOffRevertsCleanly(t *testing.T) {
	s := ddRealStore(t)
	keeper, dup, _, _ := ddWholeCopy(t, s)
	yes, no := true, false
	ddSetGroup(t, s, dup.ID, "G", &yes)
	ddSetGroup(t, s, keeper.ID, "G", &no)

	require.NoError(t, ddMergeDuplicateBookSim(s, nil, ddTestOpID, ddMustGet(t, s, keeper.ID), ddMustGet(t, s, dup.ID), false))
	require.Equal(t, []string{keeper.ID}, ddLivePrimaries(t, s, "G"))
	ledger := ddLedger(t, s, ddTestOpID)
	require.Equal(t, 1, ledger[undo.ChangeTypeBookPrimaryDemote])
	require.Equal(t, 1, ledger[undo.ChangeTypeBookPrimaryHandoff])

	rr, err := audiobooks.NewRevertService(s).RevertOperation(ddTestOpID)
	require.NoError(t, err)
	require.Zero(t, rr.Failed, "%+v", rr)
	require.Zero(t, rr.NotRestorable, "%+v", rr)
	require.Equal(t, []string{dup.ID}, ddLivePrimaries(t, s, "G"), "the dup is G's only live primary again")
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

// A dedup run beside real merges (merge.Service.MergeBooksWithOptions) on
// the same keepers. Run under -race with a deadline: a lock-order inversion
// between the job (booklock, then the merge lock) and the merge service
// shows as a hang, a race as a failure. Whatever order they land in, every
// dup ends retired and owning nothing, and every keeper stays live.
func TestDedupBooks_RunBesideMergesDoesNotDeadlock(t *testing.T) {
	s := ddRealStore(t)
	type pair struct{ keeper, dup, other string }
	var pairs []pair
	for i := range 4 {
		k, d, _, _ := ddWholeCopyAt(t, s, fmt.Sprintf("/lib/Author/Book %d/book.m4b", i))
		o := ddMustBook(t, s, &database.Book{Title: fmt.Sprintf("Other %d", i), FilePath: fmt.Sprintf("/lib/Other %d/o.m4b", i)})
		pairs = append(pairs, pair{k.ID, d.ID, o.ID})
	}
	done := make(chan error, 2)
	go func() { done <- (&dedupBooksJob{}).Run(ddTestCtx(), s, ddJobReporter{}, false) }()
	go func() {
		ms := merge.NewService(s)
		for _, p := range pairs {
			if _, err := ms.MergeBooksWithOptions([]string{p.keeper, p.other}, p.keeper, merge.MergeOptions{}); err != nil && !merge.IsRefusal(err) {
				done <- err
				return
			}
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
	for _, p := range pairs {
		require.False(t, ddMustGet(t, s, p.keeper).IsSoftDeleted(), "keeper %s", p.keeper)
		require.True(t, ddMustGet(t, s, p.dup).IsSoftDeleted(), "dup %s", p.dup)
		require.Empty(t, ddRowIDs(t, s, p.dup), "dup %s owns nothing", p.dup)
	}
}
