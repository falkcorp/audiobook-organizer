// file: internal/plugins/maintenance/fragment_numbered_gaps_test.go
// version: 1.0.0
// guid: f82f63f8-a147-4e5f-bd24-ffb045ffc40e
// last-edited: 2026-12-03

package maintenance

import (
	"fmt"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/stretchr/testify/require"
)

// The planner gaps measured on prod plan 01M8ZJFFGMRBVJZ7J9GQ1AFDVX
// (2026-12-03): a placeholder title held a numbered set as "a work of its
// own", disc folders named apart only by a number were judged one by one,
// and junk author fields copied from file names held chapter sets as "two
// different authors". docs/plans/2026-12-03-fragment-planner-gaps.md.

// hushStems is a serial's chapters, each with its own name.
var hushStems = []string{"001 - Crime Alley", "002 - Gotham Nights", "003 - Arkham", "004 - The Batcave",
	"005 - Wayne Manor", "006 - Ace Chemicals", "007 - Blackgate", "008 - The Narrows"}

func (f *fragFixture) retitle(t *testing.T, id, title string) {
	t.Helper()
	_, err := f.s.ModifyBook(id, func(b *database.Book) error { b.Title = title; return nil })
	require.NoError(t, err)
}

func TestFragmentFixer_NumberedSetPlaceholderTitles(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		titles     map[int]string
		applicable bool
		want       string
	}{
		{"every member titled read by narrator", map[int]string{0: "read by narrator", 1: "read by narrator", 2: "read by narrator",
			3: "read by narrator", 4: "read by narrator", 5: "read by narrator", 6: "read by narrator", 7: "read by narrator"}, true, ""},
		{"some members titled with a placeholder", map[int]string{2: "read by narrator", 5: "Unknown Title"}, true, ""},
		{"a placeholder in other case", map[int]string{3: "Read By Narrator"}, true, ""},
		{"an empty title names no work either", map[int]string{4: ""}, true, ""},
		{"a real title still holds the set", map[int]string{2: "read by narrator", 4: "The Long Halloween"}, false, `is titled "The Long Halloween"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFragFixture(t)
			ids := f.numberedSeed(t, "lib/Batman Hush", hushStems, 300, nil)
			for i, title := range tc.titles {
				f.retitle(t, ids[i], title)
			}
			r := findRow(t, f.plan(t, "op-plan"), noParentRowID(f.path("lib/Batman Hush"), fragNumberedKey))
			if !tc.applicable {
				require.False(t, r.Applicable())
				require.Equal(t, fragSkipNumberedUnsure, r.Skipped)
				require.Contains(t, r.SkipReason, tc.want)
				return
			}
			require.True(t, r.Applicable(), "%s: %s", r.Skipped, r.SkipReason)
			require.ElementsMatch(t, ids, r.BookIDs)
			require.Equal(t, "Batman Hush", r.Proposed["title"], "titled from the folder, never from a placeholder")
		})
	}
}

// discStems is one disc folder's chapters: disc-track pairs whose first
// number is the folder's own.
func discStems(disc int) []string {
	names := []string{"Crime Alley", "Gotham Nights", "Arkham", "The Batcave", "Wayne Manor", "Ace Chemicals", "Blackgate", "The Narrows"}
	var out []string
	for i, n := range names {
		out = append(out, fmt.Sprintf("%02d_%03d - %s", disc, i+1, n))
	}
	return out
}

func TestFragmentFixer_NumberedDiscSiblingFolders(t *testing.T) {
	t.Parallel()
	t.Run("disc folders named apart only by a number are held, never a book per disc", func(t *testing.T) {
		f := newFragFixture(t)
		var dirs []string
		for d := 1; d <= 3; d++ {
			dir := fmt.Sprintf("lib/Batman Dark Victory/%02d_dark_victory", d)
			f.numberedSeed(t, dir, discStems(d), 300, nil)
			dirs = append(dirs, dir)
		}
		res := f.plan(t, "op-plan")
		require.Zero(t, res.Applicable, "no disc may be assembled into a book of its own")
		for _, dir := range dirs {
			r := findRow(t, res, noParentRowID(f.path(dir), fragNumberedKey))
			require.Equal(t, fragSkipNumberedUnsure, r.Skipped, dir)
			require.Contains(t, r.SkipReason, "is one of 3 folders of one name numbered apart")
			require.Contains(t, r.SkipReason, `("01_dark_victory" … "03_dark_victory")`)
			require.Len(t, r.BookIDs, 8, "the disc is held whole, not cut into key groups")
		}
	})
	t.Run("numbered folders of different works stay works of their own", func(t *testing.T) {
		f := newFragFixture(t)
		for _, dir := range []string{"lib/Batman/01 - Year One", "lib/Batman/02 - The Long Halloween"} {
			f.numberedSeed(t, dir, hushStems, 300, nil)
		}
		res := f.plan(t, "op-plan")
		for _, dir := range []string{"lib/Batman/01 - Year One", "lib/Batman/02 - The Long Halloween"} {
			r := findRow(t, res, noParentRowID(f.path(dir), fragNumberedKey))
			require.NotContains(t, r.SkipReason, "numbered apart", dir)
		}
	})
	t.Run("one numbered folder alone is no disc set", func(t *testing.T) {
		f := newFragFixture(t)
		dir := "lib/Batman Dark Victory/01_dark_victory"
		f.numberedSeed(t, dir, discStems(1), 300, nil)
		r := findRow(t, f.plan(t, "op-plan"), noParentRowID(f.path(dir), fragNumberedKey))
		require.True(t, r.Applicable(), "%s: %s", r.Skipped, r.SkipReason)
	})
}

func TestNumberedDiscSiblings(t *testing.T) {
	t.Parallel()
	cand := func(dir string) *fragCandidate {
		return &fragCandidate{ImportPath: dir + "/01.mp3"}
	}
	got := numberedDiscSiblings([]*fragCandidate{
		cand("/lib/Hush/01_batman_hush"), cand("/lib/Hush/02_batman_hush"), cand("/lib/Hush/02_batman_hush"),
		cand("/lib/Hush/03 - Batman Hush"), // the same name, another separator: the same work
		cand("/lib/Other/01_batman_hush"),  // another parent
		cand("/lib/Hush/01 - Year One"), cand("/lib/Hush/02 - The Long Halloween"),
		cand("/lib/Solo/05_killing_joke"),
		cand("/lib/Hush/04_"), // no name
	})
	want := []string{"/lib/Hush/01_batman_hush", "/lib/Hush/02_batman_hush", "/lib/Hush/03 - Batman Hush"}
	for _, d := range want {
		require.Equal(t, want, got[d], d)
	}
	require.Len(t, got, 3)
}

// legacyAuthorID gives an author row named name even when CreateAuthor's
// creation gate refuses it ("- Bruce Wayne": leading_punctuation). Prod holds
// such rows, minted before the gate existed, and the planner must read them;
// the rename path is not gated, so the row is created under a plausible name
// and renamed.
func (f *fragFixture) legacyAuthorID(t *testing.T, name string) int {
	t.Helper()
	id := f.authorID(t, "Legacy Author "+fmt.Sprint(len(name)))
	require.NoError(t, f.s.UpdateAuthorName(id, name))
	return id
}

// hushPartStem is a one-file-per-folder chapter of a parent set.
func hushPartStem(i int) string { return fmt.Sprintf("Batman Hush %03d of 006", i) }

const hushParent = "lib/Unknown Author/Batman Hush"

func TestFragmentFixer_ParentSetJunkAuthors(t *testing.T) {
	t.Parallel()
	seed := func(t *testing.T) (*fragFixture, []string) {
		f := newFragFixture(t)
		return f, f.parentSet(t, hushParent, seq(1, 6), hushPartStem, 900, 9000)
	}
	row := func(t *testing.T, f *fragFixture) repairs.Row {
		t.Helper()
		return findRow(t, f.plan(t, "op-plan"), parentRowID(f, hushParent, "batman hush # of #"))
	}
	t.Run("one author written with a stray separator is one author", func(t *testing.T) {
		f, ids := seed(t)
		f.setAuthor(t, ids[0], f.authorID(t, "Bruce Wayne"))
		f.setAuthor(t, ids[1], f.legacyAuthorID(t, "- Bruce Wayne"))
		r := row(t, f)
		require.True(t, r.Applicable(), "%s: %s", r.Skipped, r.SkipReason)
	})
	t.Run("an author that is the file's own name is no author", func(t *testing.T) {
		f, ids := seed(t)
		f.retitle(t, ids[0], "chap-01")
		f.setAuthor(t, ids[0], f.authorID(t, "chap-01"))
		f.retitle(t, ids[1], "BAT0001_002_C001")
		f.setAuthor(t, ids[1], f.authorID(t, "BAT0001_002_C001"))
		f.setAuthor(t, ids[2], f.authorID(t, "Bruce Wayne"))
		r := row(t, f)
		require.True(t, r.Applicable(), "%s: %s", r.Skipped, r.SkipReason)
	})
	t.Run("two real authors still hold the set", func(t *testing.T) {
		f, ids := seed(t)
		f.setAuthor(t, ids[0], f.authorID(t, "Bruce Wayne"))
		f.setAuthor(t, ids[1], f.authorID(t, "Selina Kyle"))
		r := row(t, f)
		require.Equal(t, fragSkipMixedAuthors, r.Skipped, r.SkipReason)
	})
	t.Run("a person's name repeated as the title is still an author", func(t *testing.T) {
		f, ids := seed(t)
		f.retitle(t, ids[0], "Selina Kyle")
		f.setAuthor(t, ids[0], f.authorID(t, "Selina Kyle"))
		f.setAuthor(t, ids[1], f.authorID(t, "Bruce Wayne"))
		r := row(t, f)
		require.Equal(t, fragSkipMixedAuthors, r.Skipped, r.SkipReason)
	})
}

func TestFragAuthorsDiffer(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"Bruce Wayne", "- Bruce Wayne", false},
		{"Bruce Wayne", "Bruce Wayne.", false},
		{"Bruce Wayne", "Wayne, Bruce", false},
		{"Bruce Wayne", "Selina Kyle", true},
		{"Bruce Wayne", "read by narrator", false},
		{"Bruce Wayne", "", false},
	} {
		require.Equal(t, tc.want, fragAuthorsDiffer(tc.a, tc.b), "%q vs %q", tc.a, tc.b)
	}
}
