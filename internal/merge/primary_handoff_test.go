// file: internal/merge/primary_handoff_test.go
// guid: 4c1e8b27-6a9f-4d53-b0e2-7f3a5d91c846

package merge

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/versionprimary"
	"github.com/falkcorp/audiobook-organizer/internal/versionprimary/vptest"
)

// A loser that was its old group's primary is pulled into the keep book's
// group, and its sibling comes with it as a live, non-primary version: the
// merge unites the loser's group into the survivor's (owner decision
// 2026-10-05; MergeBooks item 6 and the resolveVersionGroup doc comment).
// The emptied group needs no new primary.
//
// Until 2026-10-05 this test (then TestMergeBooks_LeftGroupPrimaryHandsOn)
// asserted that the sibling stayed behind and inherited its group's flag.
// Before that it merged a KEEP book that had a sibling into the loser's group
// -- which was the bug: the keep book was split from its own versions. See
// TestMergeBooks_KeepBookStaysInItsOwnGroup.
func TestMergeBooks_PrimaryLoserSiblingJoinsSurvivorGroup(t *testing.T) {
	f := vptest.New(t)
	prev := libroot.Dir()
	config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(f.Root) })
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(prev) }) })

	a := f.Book(t, vptest.Spec{ID: "a", Group: "g-a", Primary: "true"})
	b := f.Book(t, vptest.Spec{ID: "b", Group: "g-b", Primary: "true"})
	bSib := f.Book(t, vptest.Spec{ID: "bsib", Group: "g-b", Primary: "false"})

	res, err := NewService(f.S).MergeBooks([]string{b, a}, a)
	require.NoError(t, err)
	require.Equal(t, "g-a", res.VersionGroupID)
	require.Equal(t, 1, res.SoftDeleted, "only the named loser is soft-deleted")

	f.RequireSinglePrimary(t, "g-a", a)
	require.Equal(t, "g-a", f.GroupOf(t, b), "the loser joins the keep book's group")
	require.Equal(t, "g-a", f.GroupOf(t, bSib), "the loser's sibling joins with it")
	require.Equal(t, "false", f.Flag(t, bSib))
	left, err := f.S.GetBooksByVersionGroup("g-b")
	require.NoError(t, err)
	require.Empty(t, left, "the loser's old group has no live members left")
}

// K in H; loser L and its siblings in G. Merging K<-L unites G into H: every
// sibling lands in H live and explicitly non-primary (G's primary sibling
// included, and a nil flag written as an explicit false), only L is
// soft-deleted, and G has no live member. Result.MovedSiblings records each
// sibling's old group and its exact old flag pointer for the undo.
func TestMergeBooks_LoserSiblingsMoveLiveAndNonPrimary(t *testing.T) {
	f := vptest.New(t)
	prev := libroot.Dir()
	config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(f.Root) })
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(prev) }) })

	k := f.Book(t, vptest.Spec{ID: "k", Group: "H", Primary: "true"})
	l := f.Book(t, vptest.Spec{ID: "l", Group: "G", Primary: "false"})
	ls := f.Book(t, vptest.Spec{ID: "ls", Group: "G", Primary: "true"})
	lsNil := f.Book(t, vptest.Spec{ID: "lsnil", Group: "G", Primary: "nil"})

	res, err := NewService(f.S).MergeBooks([]string{l, k}, k)
	require.NoError(t, err)
	require.Equal(t, k, res.PrimaryID)
	require.Equal(t, "H", res.VersionGroupID)
	require.Equal(t, 1, res.SoftDeleted)

	for _, id := range []string{ls, lsNil} {
		require.Equal(t, "H", f.GroupOf(t, id), "sibling %s joins H", id)
		require.Equal(t, "false", f.Flag(t, id), "sibling %s is stored as an explicit false", id)
		b, err := f.S.GetBookByID(id)
		require.NoError(t, err)
		require.False(t, b.IsSoftDeleted(), "sibling %s stays live", id)
	}
	require.Equal(t, "H", f.GroupOf(t, l))
	lb, err := f.S.GetBookByID(l)
	require.NoError(t, err)
	require.True(t, lb.IsSoftDeleted(), "the named loser is soft-deleted")
	f.RequireSinglePrimary(t, "H", k)

	left, err := f.S.GetBooksByVersionGroup("G")
	require.NoError(t, err)
	require.Empty(t, left, "G has no live members left")

	yes := true
	require.Equal(t, []MovedSibling{
		{BookID: ls, FromGroupID: "G", WasPrimary: &yes, WithLosers: []string{l}},
		{BookID: lsNil, FromGroupID: "G", WasPrimary: nil, WithLosers: []string{l}},
	}, res.MovedSiblings)
}

// Regression for the 2026-10-05 prod split (POST /audiobooks/link ->
// dedup.book-merge -> applyBookMergeReroute, which lists the losers BEFORE
// keep_id). The merge used to reuse the group of the first live grouped book
// in input order -- the loser's -- so the keep book left its own group (and
// its organized_source sibling) for the loser's single-member group, and the
// hand-off elected the sibling primary of the group the keep book abandoned.
// Each title ended up with two version groups.
func TestMergeBooks_KeepBookStaysInItsOwnGroup(t *testing.T) {
	f := vptest.New(t)
	prev := libroot.Dir()
	config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(f.Root) })
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(prev) }) })

	keep := f.Book(t, vptest.Spec{ID: "keep", Group: "g-keep", Primary: "true"})
	sib := f.Book(t, vptest.Spec{ID: "sib", Group: "g-keep", Primary: "false", State: "organized_source"})
	loser := f.Book(t, vptest.Spec{ID: "loser", Group: "g-loser", Primary: "true"})

	// Loser first, keep last: the exact order applyBookMergeReroute passes.
	res, err := NewService(f.S).MergeBooks([]string{loser, keep}, keep)
	require.NoError(t, err)
	require.Equal(t, keep, res.PrimaryID)
	require.Equal(t, "g-keep", res.VersionGroupID, "the keep book's group must win")

	require.Equal(t, "g-keep", f.GroupOf(t, keep))
	require.Equal(t, "g-keep", f.GroupOf(t, sib), "the keep book's sibling must not be split off")
	require.Equal(t, "false", f.Flag(t, sib))
	f.RequireSinglePrimary(t, "g-keep", keep)

	require.Equal(t, "g-keep", f.GroupOf(t, loser), "the loser joins the keep book's group")
	lb, err := f.S.GetBookByID(loser)
	require.NoError(t, err)
	require.True(t, lb.IsSoftDeleted(), "the loser is soft-deleted")
	require.Equal(t, "false", f.Flag(t, loser))

	left, err := f.S.GetBooksByVersionGroup("g-loser")
	require.NoError(t, err)
	require.Empty(t, left, "the loser's old group has no live members left")
}

// Same split with no explicit primary: the ELECTED winner's group wins
// regardless of input order. The loser has no file row, so it cannot win the
// election (a book with an audio route beats one without).
func TestMergeBooks_ElectedWinnerKeepsItsOwnGroup(t *testing.T) {
	f := vptest.New(t)
	prev := libroot.Dir()
	config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(f.Root) })
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(prev) }) })

	keep := f.Book(t, vptest.Spec{ID: "keep", Group: "g-keep", Primary: "true"})
	sib := f.Book(t, vptest.Spec{ID: "sib", Group: "g-keep", Primary: "false", State: "organized_source"})
	loser := f.Book(t, vptest.Spec{ID: "loser", Group: "g-loser", Primary: "true", NoFile: true})

	res, err := NewService(f.S).MergeBooks([]string{loser, keep}, "")
	require.NoError(t, err)
	require.Equal(t, keep, res.PrimaryID)
	require.Equal(t, "g-keep", res.VersionGroupID)
	require.Equal(t, "g-keep", f.GroupOf(t, sib))
	require.Equal(t, "g-keep", f.GroupOf(t, loser))
	f.RequireSinglePrimary(t, "g-keep", keep)
}

// A combine that absorbs its version group's primary hands that group's flag
// on; undoing the combine restores the shell as a non-primary member.
func TestCombineBooks_AbsorbedPrimaryHandsOn(t *testing.T) {
	f := vptest.New(t)
	prev := libroot.Dir()
	config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(f.Root) })
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(prev) }) })

	s := f.Book(t, vptest.Spec{ID: "s"})
	a := f.Book(t, vptest.Spec{ID: "a", Group: "g-a", Primary: "true"})
	sib := f.Book(t, vptest.Spec{ID: "sib", Group: "g-a", Primary: "false"})

	svc := NewService(f.S)
	res, err := svc.CombineBooks([]string{s, a}, s, nil)
	require.NoError(t, err)
	require.Equal(t, 1, res.BooksDeleted)
	f.RequireSinglePrimary(t, "g-a", sib)

	_, err = svc.UndoCombine(res.JournalID)
	require.NoError(t, err)
	f.RequireSinglePrimary(t, "g-a", sib)
	require.Equal(t, "false", f.Flag(t, a))
}

// An ungrouped survivor joins the live participants' group with the most live
// members, whatever the input order: the smaller group is listed first here,
// which the old first-in-input-order rule would have picked.
func TestMergeBooks_UngroupedSurvivorJoinsLargestGroup(t *testing.T) {
	f := vptest.New(t)
	prev := libroot.Dir()
	config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(f.Root) })
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(prev) }) })

	keep := f.Book(t, vptest.Spec{ID: "keep"})
	small := f.Book(t, vptest.Spec{ID: "small", Group: "g-small", Primary: "true"})
	big := f.Book(t, vptest.Spec{ID: "big", Group: "g-big", Primary: "true"})
	bigSib := f.Book(t, vptest.Spec{ID: "bigsib", Group: "g-big", Primary: "false"})

	res, err := NewService(f.S).MergeBooks([]string{small, big, keep}, keep)
	require.NoError(t, err)
	require.Equal(t, "g-big", res.VersionGroupID)
	require.Equal(t, "g-big", f.GroupOf(t, keep))
	require.Equal(t, "g-big", f.GroupOf(t, bigSib))
	f.RequireSinglePrimary(t, "g-big", keep)
}

// With an ungrouped survivor and two live groups of EQUAL live-member count,
// the smallest group ID wins in either input order (resolveVersionGroup's
// tie-break), so the outcome never depends on how the caller listed the IDs.
func TestMergeBooks_UngroupedSurvivorTieGoesToSmallestGroupID(t *testing.T) {
	for _, order := range [][]string{{"g2", "g1", "keep"}, {"g1", "g2", "keep"}, {"keep", "g2", "g1"}} {
		t.Run(fmt.Sprint(order), func(t *testing.T) {
			f := vptest.New(t)
			prev := libroot.Dir()
			config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(f.Root) })
			t.Cleanup(func() { config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(prev) }) })

			keep := f.Book(t, vptest.Spec{ID: "keep"})
			f.Book(t, vptest.Spec{ID: "g2", Group: "grp-2", Primary: "true"})
			f.Book(t, vptest.Spec{ID: "g1", Group: "grp-1", Primary: "true"})

			res, err := NewService(f.S).MergeBooks(order, keep)
			require.NoError(t, err)
			require.Equal(t, "grp-1", res.VersionGroupID, "a tie goes to the smallest group ID")
			require.Equal(t, "grp-1", f.GroupOf(t, keep))
			f.RequireSinglePrimary(t, "grp-1", keep)
		})
	}
}

// A soft-deleted loser passes the first half of the soft-deleted guard when a
// LIVE participant shares its group, but the merge resolves to the survivor's
// group: here survivor S is in H while live loser L and soft-deleted D are in
// G, so D is not a replay into the resolved group and must be refused by
// requireReplayedLosersInGroup -- before anything is written. Without that
// check D (a book some earlier merge already retired) would be pulled into H.
// Every input order is tried against the same store, which must be unchanged
// after each refusal.
func TestMergeBooks_SoftDeletedLoserNotInSurvivorGroup_Refused(t *testing.T) {
	f := vptest.New(t)
	prev := libroot.Dir()
	config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(f.Root) })
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(prev) }) })

	s := f.Book(t, vptest.Spec{ID: "s", Group: "H", Primary: "true"})
	sSib := f.Book(t, vptest.Spec{ID: "ssib", Group: "H", Primary: "false"})
	l := f.Book(t, vptest.Spec{ID: "l", Group: "G", Primary: "true"})
	d := f.Book(t, vptest.Spec{ID: "d", Group: "G", Primary: "false"})
	f.SoftDelete(t, d)

	type snap struct {
		Book  database.Book
		Files []database.BookFile
	}
	snapshot := func() map[string]snap {
		out := map[string]snap{}
		for _, id := range []string{s, sSib, l, d} {
			b, err := f.S.GetBookByID(id)
			require.NoError(t, err)
			require.NotNil(t, b, "book %s", id)
			files, err := f.S.GetBookFiles(id)
			require.NoError(t, err)
			out[id] = snap{Book: *b, Files: files}
		}
		return out
	}
	before := snapshot()

	svc := NewService(f.S)
	for _, order := range [][]string{
		{s, l, d}, {s, d, l}, {l, s, d}, {l, d, s}, {d, s, l}, {d, l, s},
	} {
		res, err := svc.MergeBooks(order, s)
		require.Nil(t, res, "order %v", order)
		var sd *SoftDeletedInputError
		require.True(t, errors.As(err, &sd), "order %v: want SoftDeletedInputError, got %v", order, err)
		require.Equal(t, d, sd.BookID, "order %v", order)
		require.False(t, sd.AsPrimary, "order %v", order)
		require.Equal(t, before, snapshot(), "order %v: a refused merge must write nothing", order)
	}
}

func combineFixture(t *testing.T) *vptest.Fixture {
	t.Helper()
	f := vptest.New(t)
	prev := libroot.Dir()
	config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(f.Root) })
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(prev) }) })
	return f
}

// loseAudio removes a member's file from disk, leaving its record.
func loseAudio(t *testing.T, f *vptest.Fixture, id string) {
	t.Helper()
	files, err := f.S.GetBookFiles(id)
	require.NoError(t, err)
	require.NotEmpty(t, files)
	for _, bf := range files {
		require.NoError(t, os.Remove(bf.FilePath))
	}
}

// The combined book is whole and its group's old main version has lost its
// audio: the combine makes the whole book the main version, or Audiobookshelf
// keeps showing the broken one. No absorbed book was in that group. Undoing
// the combine gives the flag back, since the kept book is a fragment again.
func TestCombineBooks_SurvivorTakesFlagFromBrokenPrimary(t *testing.T) {
	f := combineFixture(t)
	keep := f.Book(t, vptest.Spec{ID: "keep", Group: "g-k", Primary: "false"})
	broken := f.Book(t, vptest.Spec{ID: "broken", Group: "g-k", Primary: "true"})
	part := f.Book(t, vptest.Spec{ID: "part"})
	loseAudio(t, f, broken)

	svc := NewService(f.S)
	res, err := svc.CombineBooks([]string{keep, part}, keep, nil)
	require.NoError(t, err)
	f.RequireSinglePrimary(t, "g-k", keep)
	require.Empty(t, res.HiddenFromABS)
	require.Empty(t, res.Warnings)

	_, err = svc.UndoCombine(res.JournalID)
	require.NoError(t, err)
	f.RequireSinglePrimary(t, "g-k", broken)
}

// A user who picks another main version after the combine keeps that pick
// through an undo.
func TestUndoCombine_KeepsAMainVersionPickedSince(t *testing.T) {
	f := combineFixture(t)
	keep := f.Book(t, vptest.Spec{ID: "keep", Group: "g-k", Primary: "false"})
	broken := f.Book(t, vptest.Spec{ID: "broken", Group: "g-k", Primary: "true"})
	other := f.Book(t, vptest.Spec{ID: "other", Group: "g-k", Primary: "false"})
	part := f.Book(t, vptest.Spec{ID: "part"})
	loseAudio(t, f, broken)

	svc := NewService(f.S)
	res, err := svc.CombineBooks([]string{keep, part}, keep, nil)
	require.NoError(t, err)
	_, err = versionprimary.Crown(f.S, "g-k", other)
	require.NoError(t, err)

	_, err = svc.UndoCombine(res.JournalID)
	require.NoError(t, err)
	f.RequireSinglePrimary(t, "g-k", other)
}

// A healthy main version keeps its flag, and the combine says that
// Audiobookshelf shows that version instead of the combined book.
func TestCombineBooks_HealthyPrimaryKeptAndReported(t *testing.T) {
	f := combineFixture(t)
	keep := f.Book(t, vptest.Spec{ID: "keep", Group: "g-k", Primary: "false"})
	main := f.Book(t, vptest.Spec{ID: "main", Group: "g-k", Primary: "true"})
	part := f.Book(t, vptest.Spec{ID: "part"})

	res, err := NewService(f.S).CombineBooks([]string{keep, part}, keep, nil)
	require.NoError(t, err)
	f.RequireSinglePrimary(t, "g-k", main)
	require.Equal(t, HiddenFromABSNotPrimary, res.HiddenFromABS)
	require.Len(t, res.Warnings, 1)
	require.Contains(t, res.Warnings[0], main)
}

// The absorbed book was the main version and the combined book holds a record
// whose file is gone, so no member may be crowned: the group is left with no
// main version and the title disappears from Audiobookshelf. The combine must
// say so.
func TestCombineBooks_NoMainVersionLeftIsReported(t *testing.T) {
	f := combineFixture(t)
	keep := f.Book(t, vptest.Spec{ID: "keep", Group: "g-k", Primary: "false"})
	part := f.Book(t, vptest.Spec{ID: "part", Group: "g-k", Primary: "true"})
	require.NoError(t, f.S.CreateBookFile(&database.BookFile{
		ID: "bf-dead", BookID: keep, FilePath: filepath.Join(f.Root, "gone.mp3"),
	}))

	res, err := NewService(f.S).CombineBooks([]string{keep, part}, keep, nil)
	require.NoError(t, err)
	require.Empty(t, f.LivePrimaries(t, "g-k"))
	require.Equal(t, HiddenFromABSNotPrimary, res.HiddenFromABS)
	require.Len(t, res.Warnings, 1)
	require.Contains(t, res.Warnings[0], "no main version")
}

// A dead record the kept book had before the combine (its file is gone) can be
// removed afterwards without losing the undo: there is nothing to put back.
// A trashed book naming the same missing file changes nothing.
func TestUndoCombine_KeptBooksDeadRecordRemovedSince(t *testing.T) {
	f := combineFixture(t)
	keep := f.Book(t, vptest.Spec{ID: "keep"})
	part := f.Book(t, vptest.Spec{ID: "part"})
	require.NoError(t, f.S.CreateBookFile(&database.BookFile{
		ID: "bf-dead", BookID: keep, FilePath: filepath.Join(f.Root, "gone.mp3"),
	}))
	trashed := f.Book(t, vptest.Spec{ID: "trashed"})
	require.NoError(t, f.S.CreateBookFile(&database.BookFile{
		ID: "bf-trashed", BookID: trashed, FilePath: filepath.Join(f.Root, "gone.mp3"),
	}))
	f.SoftDelete(t, trashed)
	svc := NewService(f.S)
	res, err := svc.CombineBooks([]string{keep, part}, keep, nil)
	require.NoError(t, err)
	require.NoError(t, f.S.DeleteBookFile("bf-dead"))

	undo, err := svc.UndoCombine(res.JournalID)
	require.NoError(t, err)
	require.Equal(t, []string{part}, undo.RestoredBooks)
	require.Contains(t, fmt.Sprint(undo.Warnings), "bf-dead")
	files, err := f.S.GetBookFiles(part)
	require.NoError(t, err)
	require.Len(t, files, 1)
}

// The same record still refuses the undo when its audio exists, or when the
// record itself now belongs to another book: it was taken, not cleaned up.
func TestUndoCombine_KeptBooksOwnRecordTakenStillRefuses(t *testing.T) {
	for _, c := range []string{"file on disk", "moved to another book"} {
		t.Run(c, func(t *testing.T) {
			f := combineFixture(t)
			keep := f.Book(t, vptest.Spec{ID: "keep"})
			part := f.Book(t, vptest.Spec{ID: "part"})
			other := f.Book(t, vptest.Spec{ID: "other"})
			path := filepath.Join(f.Root, "own.mp3")
			require.NoError(t, f.S.CreateBookFile(&database.BookFile{ID: "bf-own", BookID: keep, FilePath: path}))
			svc := NewService(f.S)
			res, err := svc.CombineBooks([]string{keep, part}, keep, nil)
			require.NoError(t, err)
			if c == "file on disk" {
				require.NoError(t, f.S.DeleteBookFile("bf-own"))
				require.NoError(t, os.WriteFile(path, []byte("mp3"), 0o644))
			} else {
				require.NoError(t, f.S.MoveBookFilesToBook([]string{"bf-own"}, keep, other))
			}
			_, err = svc.UndoCombine(res.JournalID)
			var refused *CombineUndoRefusedError
			require.ErrorAs(t, err, &refused)
			require.Contains(t, fmt.Sprint(refused.Reasons), "bf-own")
		})
	}
}
