// file: internal/plugins/maintenance/fs_regroup_follow_test.go
// guid: 8414d362-ef3f-4494-8fde-33288d2c3fa1

package maintenance

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
)

// seedTimedDuplicates is seedDuplicates with an owner whose three rows carry
// track numbers and 600-second durations, so each shell's chapter has a known
// place in the owner's timeline (chapter n starts at (n-1)*600).
func seedTimedDuplicates(t *testing.T, s *database.PebbleStore, base string) (owner string, shells []string) {
	t.Helper()
	owner = fsSeedBook(t, s, "Metal Swarm", base+"/Metal Swarm - 1")
	for i := 1; i <= 3; i++ {
		p := fmt.Sprintf("%s/Metal Swarm - %d/103.mp3", base, i)
		f := &database.BookFile{BookID: owner, FilePath: p, TrackNumber: i}
		require.NoError(t, f.SetMeasuredDuration(600))
		require.NoError(t, s.CreateBookFile(f))
		shells = append(shells, fsSeedBook(t, s, "", p))
	}
	return owner, shells
}

func fsReader(t *testing.T, s *database.PebbleStore) string {
	t.Helper()
	u, err := s.CreateUser("reader", "reader@example.com", "bcrypt", "x", []string{"user"}, "active")
	require.NoError(t, err)
	return u.ID
}

func fsSyncTarget(t *testing.T, s *database.PebbleStore, syncID string) string {
	t.Helper()
	item, err := s.ResolveSyncItem(syncID)
	require.NoError(t, err)
	require.NotNil(t, item, "sync id %s resolves to nothing", syncID)
	return item.CurrentBookID
}

// TestFsRegroupDuplicates_RetiredShellsCarryStateAndSyncIdentity: a retired
// duplicate shell's listening state lands on the owner at the shell's
// chapter offset, a finished chapter does not finish the owner, the shell's
// ABS item id resolves to the owner, and a follow row is journaled for every
// shell (a shell nobody listened to included). The revert puts the position
// back and makes every shell's sync id resolve to the shell again.
func TestFsRegroupDuplicates_RetiredShellsCarryStateAndSyncIdentity(t *testing.T) {
	s := regroupStore(t)
	owner, shells := seedTimedDuplicates(t, s, "/lib/Kevin J. Anderson/Metal Swarm")
	user := fsReader(t, s)
	listened := shells[1] // chapter 2
	require.NoError(t, s.SetUserPosition(user, listened, "seg-1", 100))
	require.NoError(t, s.SetUserBookState(&database.UserBookState{UserID: user, BookID: listened,
		Status: database.UserBookStatusFinished, ProgressPct: 100}))
	listenedSync, err := s.MintOrGetSyncID(listened)
	require.NoError(t, err)
	quietSync, err := s.MintOrGetSyncID(shells[2]) // chapter 3: nobody listened
	require.NoError(t, err)

	plan := fsPlan(t, s)
	require.Len(t, fsGroupsOf(plan, fsCatDuplicates), 1, plan.summary())
	g := &fsGuardStore{pebbleAPI: s}
	res, err := fsApplyPlan(context.Background(), g, nil, fsQueue{}, plan, fsRegroupParams{}, &opIDReporter{id: "op-dup-follow"})
	require.NoError(t, err, res.String())
	require.Equal(t, 3, res.ShellsSoftDeleted, res.String())

	pos, err := s.ListUserPositionsForBook(user, owner)
	require.NoError(t, err)
	require.Len(t, pos, 1, "the owner holds the shell's position")
	require.InDelta(t, 700, pos[0].PositionSeconds, 0.01, "chapter 2 starts after the owner's 600 s chapter 1: 600 + 100")
	st, err := s.GetUserBookState(user, owner)
	require.NoError(t, err)
	if st != nil {
		require.NotEqual(t, database.UserBookStatusFinished, st.Status, "a finished chapter never finishes the owner")
	}
	require.Equal(t, owner, fsSyncTarget(t, s, listenedSync), "the shell's ABS item id follows to the owner")
	require.Equal(t, owner, fsSyncTarget(t, s, quietSync), "a shell nobody listened to redirects too")
	require.Equal(t, 4, fsLedgerTypes(t, s, "op-dup-follow")[undo.ChangeTypeUserStateFollow],
		"one follow row per shell, plus the listened shell's before-snapshot")

	rr, err := audiobooks.NewRevertService(s).RevertOperation("op-dup-follow")
	require.NoError(t, err)
	require.Zero(t, rr.Failed, "%+v", rr)
	for _, id := range shells {
		require.False(t, fsSoftDeleted(t, s, id), "the revert restores shell %s", id)
	}
	pos, err = s.ListUserPositionsForBook(user, listened)
	require.NoError(t, err)
	require.Len(t, pos, 1, "the revert puts the position back on the shell")
	require.InDelta(t, 100, pos[0].PositionSeconds, 0.01)
	pos, err = s.ListUserPositionsForBook(user, owner)
	require.NoError(t, err)
	require.Empty(t, pos, "the owner's carried position is taken back")
	require.Equal(t, listened, fsSyncTarget(t, s, listenedSync), "the revert clears the redirect")
	require.Equal(t, shells[2], fsSyncTarget(t, s, quietSync), "the revert clears a no-listener shell's redirect too")
}

// TestFsRegroupFragments_RetiredShellsRedirectToTheSurvivor: the fragments
// path follows too. Its rows carry no durations, so the slice is unmappable
// and no position moves, but the shell's sync id resolves to the survivor and
// each retire journals its follow row.
func TestFsRegroupFragments_RetiredShellsRedirectToTheSurvivor(t *testing.T) {
	s := regroupStore(t)
	ids := seedFragments(t, s, fsFragBase(t), "Knightfall", 3)
	syncIDs := map[string]string{}
	for _, id := range ids {
		sid, err := s.MintOrGetSyncID(id)
		require.NoError(t, err)
		syncIDs[id] = sid
	}
	g := &fsGuardStore{pebbleAPI: s}
	plan := fsPlan(t, g)
	frag := fsGroupsOf(plan, fsCatFragments)
	require.Len(t, frag, 1, plan.summary())
	survivor := frag[0].SurvivorID
	res, err := fsApplyPlan(context.Background(), g, nil, fsQueue{}, plan, fsRegroupParams{}, &opIDReporter{id: "op-frag-follow"})
	require.NoError(t, err, res.String())
	require.Equal(t, 2, res.ShellsSoftDeleted, res.String())
	for _, id := range ids {
		require.Equal(t, survivor, fsSyncTarget(t, s, syncIDs[id]), "book %s", id)
	}
	require.Equal(t, 2, fsLedgerTypes(t, s, "op-frag-follow")[undo.ChangeTypeUserStateFollow])
}

type fsFailingFollower struct{ calls int }

func (f *fsFailingFollower) FollowRetiredShell(string, string, string, merge.SliceMapping) error {
	f.calls++
	return errors.New("follow refused")
}

// TestFsRegroupApply_ShellIsKeptWhenItsStateCannotFollow: a follow that fails
// (counted as an error, so the run reports it), or a run with no follower at
// all, keeps every shell live and unjournaled (no soft-delete row), so
// nobody's progress is left on a book the purge removes.
func TestFsRegroupApply_ShellIsKeptWhenItsStateCannotFollow(t *testing.T) {
	for name, follow := range map[string]fsShellFollower{"failing": &fsFailingFollower{}, "none": nil} {
		t.Run(name, func(t *testing.T) {
			s := regroupStore(t)
			_, shells := seedDuplicates(t, s, "/lib/Kevin J. Anderson/Metal Swarm")
			plan := fsPlan(t, s)
			rep := &opIDReporter{id: "op-keep"}
			res, err := t6g4ApplyFSRepairPlan(context.Background(), &fsGuardStore{pebbleAPI: s}, follow, nil, fsQueue{},
				t6g4RunEachHEAD(rep), plan, fsRegroupParams{}, rep)
			if _, failing := follow.(*fsFailingFollower); failing {
				require.ErrorContains(t, err, "3 errors")
			} else {
				require.NoError(t, err)
			}
			require.Zero(t, res.ShellsSoftDeleted, res.String())
			require.Equal(t, 3, res.ShellsKept, res.String())
			for _, id := range shells {
				require.False(t, fsSoftDeleted(t, s, id))
			}
			require.Zero(t, fsLedgerTypes(t, s, "op-keep")[undo.ChangeTypeBookSoftDelete])
			if f, ok := follow.(*fsFailingFollower); ok {
				require.Equal(t, 3, f.calls)
			}
		})
	}
}

func TestFsShellSlice(t *testing.T) {
	row := func(path string, track, dur int) database.BookFile {
		f := database.BookFile{FilePath: path, TrackNumber: track}
		if dur > 0 {
			require.NoError(t, f.SetMeasuredDuration(dur))
		}
		return f
	}
	rows := []database.BookFile{row("/a/1.mp3", 1, 300), row("/a/2.mp3", 2, 400), row("/a/3.mp3", 3, 500)}
	require.Equal(t, merge.SliceMapping{OffsetSeconds: 700, Mappable: true}, fsShellSlice(rows, "/a/3.mp3"))
	require.Equal(t, merge.SliceMapping{OffsetSeconds: 0, Mappable: true}, fsShellSlice(rows, "/a/1.mp3"))
	require.False(t, fsShellSlice(rows, "/a/9.mp3").Mappable, "a path the book does not hold")
	require.False(t, fsShellSlice(rows, "").Mappable)
	unknown := []database.BookFile{row("/a/1.mp3", 1, 0), row("/a/2.mp3", 2, 400)}
	require.False(t, fsShellSlice(unknown, "/a/2.mp3").Mappable, "an earlier duration is unknown")
	untracked := []database.BookFile{row("/a/1.mp3", 0, 300), row("/a/2.mp3", 2, 400)}
	require.False(t, fsShellSlice(untracked, "/a/2.mp3").Mappable, "a missing track number")
}
