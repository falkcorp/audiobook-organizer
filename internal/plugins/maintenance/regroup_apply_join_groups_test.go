// file: internal/plugins/maintenance/regroup_apply_join_groups_test.go
// guid: 5d9a788a-b00b-43a7-8773-5c55710e4252

package maintenance

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/itunesguard"
	"github.com/falkcorp/audiobook-organizer/internal/versionprimary"
	"github.com/falkcorp/audiobook-organizer/internal/versionprimary/vptest"
)

const tenHours = 36000

// copyOf seeds a version-group member that is a copy of the book title, sec long.
func copyOf(t *testing.T, f *vptest.Fixture, sp vptest.Spec, title string, sec int) string {
	t.Helper()
	id := f.Book(t, sp)
	_, err := f.S.ModifyBook(id, func(b *database.Book) error { b.Title = title; return nil })
	require.NoError(t, err)
	files, err := f.S.GetBookFiles(id)
	require.NoError(t, err)
	require.Len(t, files, 1)
	files[0].Title, files[0].Duration, files[0].FileSize = title, &sec, int64(sec)*8000
	require.NoError(t, f.S.UpdateBookFile(files[0].ID, &files[0]))
	return id
}

func requireGroup(t *testing.T, f *vptest.Fixture, want string, ids ...string) {
	t.Helper()
	for _, id := range ids {
		b, err := f.S.GetBookByID(id)
		require.NoError(t, err)
		require.NotNil(t, b.VersionGroupID, id)
		require.Equal(t, want, *b.VersionGroupID, id)
	}
}

// Two copies, each the main version of its own group: the groups become one, versions
// that are not on the card come along, and the only copy still listed is the one whose
// file is in the library.
func TestApplyVersionGroup_JoinsWholeGroupsOfOneBook(t *testing.T) {
	f := vptest.New(t)
	withLibraryRoot(t, f.Root)
	a := copyOf(t, f, vptest.Spec{ID: "a", Group: "g1", Primary: "true", State: "imported", Outside: true}, "Mickey7", tenHours)
	hidden := copyOf(t, f, vptest.Spec{ID: "a2", Group: "g1", Primary: "false", State: "imported", Outside: true}, "Mickey7", tenHours+1)
	b := copyOf(t, f, vptest.Spec{ID: "b", Group: "g2", Primary: "true"}, "Mickey7", tenHours+2)

	item := versionGroupItem(t, "/lib/vg", []string{a, b})
	require.NoError(t, ApplyVersionGroup(f.S)(context.Background(), item))
	requireGroup(t, f, "g2", a, hidden, b)
	f.RequireSinglePrimary(t, "g2", b)
	require.Equal(t, "false", f.Flag(t, a))
	left, err := f.S.GetBooksByVersionGroup("g1")
	require.NoError(t, err)
	require.Empty(t, left)

	require.NoError(t, ApplyVersionGroup(f.S)(context.Background(), item), "applying again changes nothing")
	f.RequireSinglePrimary(t, "g2", b)
}

// The copy with the best details is not the one its group lists, or is in no group yet.
// The join lists it: neither old main copy may stay on top because it was there first.
func TestApplyVersionGroup_JoinListsTheBestCopy(t *testing.T) {
	for name, group := range map[string]string{"hidden in the surviving group": "g1", "in no group": ""} {
		t.Run(name, func(t *testing.T) {
			f := vptest.New(t)
			withLibraryRoot(t, f.Root)
			a := copyOf(t, f, vptest.Spec{ID: "a", Group: "g1", Primary: "true"}, "Mickey7", tenHours)
			b := copyOf(t, f, vptest.Spec{ID: "b", Group: "g2", Primary: "true"}, "Mickey7", tenHours)
			best := copyOf(t, f, vptest.Spec{ID: "c", Group: group, Primary: "false"}, "Mickey7", tenHours)
			_, err := f.S.ModifyBook(best, func(bk *database.Book) error {
				author, about := 1, "A colonist who can be replaced."
				bk.AuthorID, bk.Description = &author, &about
				return nil
			})
			require.NoError(t, err)

			item := versionGroupItem(t, "/lib/vg", []string{a, b, best})
			for range 2 { // approving again changes nothing
				require.NoError(t, ApplyVersionGroup(f.S)(context.Background(), item))
				requireGroup(t, f, "g1", a, b, best)
				f.RequireSinglePrimary(t, "g1", best)
			}
		})
	}
}

func TestApplyVersionGroup_RefusesToJoinGroups(t *testing.T) {
	outside := vptest.Spec{State: "imported", Outside: true}
	for name, tc := range map[string]struct {
		title string
		sec   int
		spec  vptest.Spec
		third bool
	}{
		"the other group also holds another book": {title: "Valens Legacy 3", sec: tenHours + 7000, third: true},
		"the copies differ in length":             {title: "Mickey7", sec: tenHours + 4000},
		"no copy is in the library":               {title: "Mickey7", sec: tenHours, spec: outside},
	} {
		t.Run(name, func(t *testing.T) {
			f := vptest.New(t)
			withLibraryRoot(t, f.Root)
			sa, sb, sc := tc.spec, tc.spec, tc.spec
			sa.ID, sa.Group, sa.Primary = "a", "g1", "true"
			sb.ID, sb.Group, sb.Primary = "b", "g2", "true"
			sc.ID, sc.Group, sc.Primary = "c", "g2", "false"
			a := copyOf(t, f, sa, "Mickey7", tenHours)
			b := ""
			if tc.third {
				b = copyOf(t, f, sb, "Mickey7", tenHours)
				copyOf(t, f, sc, tc.title, tc.sec)
			} else {
				b = copyOf(t, f, sb, tc.title, tc.sec)
			}

			err := ApplyVersionGroup(f.S)(context.Background(), versionGroupItem(t, "/lib/vg", []string{a, b}))
			require.ErrorContains(t, err, "refusing to join")
			var nothing *database.NothingWrittenError
			require.True(t, errors.As(err, &nothing), "a refusal releases the card: %v", err)
			requireGroup(t, f, "g1", a)
			requireGroup(t, f, "g2", b)
			require.Equal(t, "true", f.Flag(t, a))
			require.Equal(t, "true", f.Flag(t, b))
		})
	}
}

// A version that arrives after the groups were judged was never checked.
func TestCheckJoinedMembership_NewcomerIsRefused(t *testing.T) {
	f := vptest.New(t)
	a := f.Book(t, vptest.Spec{ID: "a", Group: "g1", Primary: "true"})
	f.Book(t, vptest.Spec{ID: "late", Group: "g1", Primary: "false"})
	err := checkJoinedMembership(f.S, map[string][]string{"g1": {a}}, map[string]string{a: "g1"})
	require.ErrorIs(t, err, versionprimary.ErrMembershipChanged)
	require.NoError(t, checkJoinedMembership(f.S, map[string][]string{"g1": {a}}, map[string]string{a: "g1", "late": "g1"}))
}

// A stored iTunes path on the file row does not stop a join. An iTunes id does when the
// book's flag would change, and does not when the book is hidden already.
func TestApplyVersionGroup_JoinAndITunes(t *testing.T) {
	seed := func(t *testing.T, loserFlag string) (*vptest.Fixture, string, string) {
		f := vptest.New(t)
		withLibraryRoot(t, f.Root)
		win := copyOf(t, f, vptest.Spec{ID: "win", Group: "g1", Primary: "true"}, "Mickey7", tenHours)
		lose := copyOf(t, f, vptest.Spec{ID: "lose", Group: "g2", Primary: loserFlag, State: "imported"}, "Mickey7", tenHours)
		return f, win, lose
	}
	apply := func(t *testing.T, f *vptest.Fixture, ids ...string) error {
		return ApplyVersionGroup(f.S)(context.Background(), versionGroupItem(t, "/lib/vg", ids))
	}

	t.Run("path reference only", func(t *testing.T) {
		f, win, lose := seed(t, "true")
		files, err := f.S.GetBookFiles(lose)
		require.NoError(t, err)
		files[0].ITunesPath = "/import/mickey7.m4b"
		require.NoError(t, f.S.UpdateBookFile(files[0].ID, &files[0]))
		require.NoError(t, apply(t, f, win, lose))
		f.RequireSinglePrimary(t, "g1", win)
		requireGroup(t, f, "g1", win, lose)
	})
	t.Run("iTunes id on a listed copy", func(t *testing.T) {
		f, win, lose := seed(t, "true")
		markITunes(t, f, lose)
		require.ErrorIs(t, apply(t, f, win, lose), itunesguard.ErrITunesMember)
		requireGroup(t, f, "g2", lose)
	})
	t.Run("iTunes id on a hidden copy", func(t *testing.T) {
		f, win, lose := seed(t, "false")
		markITunes(t, f, lose)
		require.NoError(t, apply(t, f, win, lose))
		f.RequireSinglePrimary(t, "g1", win)
		requireGroup(t, f, "g1", win, lose)
	})
}

// One copy has no group yet, so no groups are joined, but the group it would enter also
// holds another book.
func TestApplyVersionGroup_ReusedGroupMustHoldOnlyCopies(t *testing.T) {
	for name, tc := range map[string]struct {
		sec    int
		refuse bool
	}{"another book": {tenHours * 2, true}, "a third copy": {tenHours, false}} {
		t.Run(name, func(t *testing.T) {
			f := vptest.New(t)
			withLibraryRoot(t, f.Root)
			a := copyOf(t, f, vptest.Spec{ID: "a", Group: "g", Primary: "true"}, "Mickey7", tenHours)
			copyOf(t, f, vptest.Spec{ID: "c", Group: "g", Primary: "false"}, "Mickey7", tc.sec)
			b := copyOf(t, f, vptest.Spec{ID: "b", Primary: "true"}, "Mickey7", tenHours)
			err := ApplyVersionGroup(f.S)(context.Background(), versionGroupItem(t, "/lib/vg", []string{a, b}))
			if !tc.refuse {
				require.NoError(t, err)
				f.RequireSinglePrimary(t, "g", a)
				return
			}
			require.ErrorContains(t, err, "not a copy")
			var nothing *database.NothingWrittenError
			require.True(t, errors.As(err, &nothing))
			require.Equal(t, "true", f.Flag(t, b))
		})
	}
}

// The primary rule never demotes a book with a merge mark, so linking it would report
// success and leave both copies listed.
func TestApplyVersionGroup_RefusesAListedBookWithAMergeMark(t *testing.T) {
	f := vptest.New(t)
	withLibraryRoot(t, f.Root)
	a := copyOf(t, f, vptest.Spec{ID: "a", Group: "g", Primary: "true"}, "Homesteading", tenHours)
	b := copyOf(t, f, vptest.Spec{ID: "b", Group: "g", Primary: "true"}, "Homesteading", tenHours)
	_, err := f.S.ModifyBook(b, func(row *database.Book) error { row.MergedIntoBookID = &a; return nil })
	require.NoError(t, err)
	err = ApplyVersionGroup(f.S)(context.Background(), versionGroupItem(t, "/lib/vg", []string{a, b}))
	require.ErrorContains(t, err, "would list two copies")
}

// A linked, hidden copy that runs to the same second is the same book under a longer or
// broken title. On the card itself, titles still have to agree.
func TestApplyVersionGroup_LinkedCopyMayHaveAnotherTitle(t *testing.T) {
	seed := func(t *testing.T) (*vptest.Fixture, string, string, string) {
		f := vptest.New(t)
		withLibraryRoot(t, f.Root)
		a := copyOf(t, f, vptest.Spec{ID: "a", Group: "g1", Primary: "true"}, "Eden's Gate", tenHours)
		h := copyOf(t, f, vptest.Spec{ID: "h", Group: "g2", Primary: "false"}, "read by narrator", tenHours+1)
		b := copyOf(t, f, vptest.Spec{ID: "b", Group: "g2", Primary: "true", State: "imported", Outside: true}, "Eden's Gate", tenHours)
		return f, a, b, h
	}
	t.Run("linked", func(t *testing.T) {
		f, a, b, h := seed(t)
		require.NoError(t, ApplyVersionGroup(f.S)(context.Background(), versionGroupItem(t, "/lib/vg", []string{a, b})))
		b1, err := f.S.GetBookByID(a)
		require.NoError(t, err)
		requireGroup(t, f, *b1.VersionGroupID, a, b, h)
		f.RequireSinglePrimary(t, *b1.VersionGroupID, "")
	})
	t.Run("on the card", func(t *testing.T) {
		f, a, _, h := seed(t)
		require.ErrorContains(t, ApplyVersionGroup(f.S)(context.Background(), versionGroupItem(t, "/lib/vg", []string{a, h})), "refusing to join")
	})
}
