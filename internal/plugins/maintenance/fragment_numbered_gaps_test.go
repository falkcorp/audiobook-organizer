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
	t.Run("disc folders whose files share one name are held, never a book per disc", func(t *testing.T) {
		// Every file of a disc shares one chapter key, so no numbered set
		// forms and the disc reaches the key groups whole (deep review, #5204).
		f := newFragFixture(t)
		var discs [][]string
		for d := 1; d <= 3; d++ {
			dir := fmt.Sprintf("lib/Batman Dark Victory/%02d_dark_victory", d)
			discs = append(discs, f.chapterFragsAt(t, dir, "Dark Victory", 8, 300, 20000*d))
		}
		res := f.plan(t, "op-plan")
		require.Zero(t, res.Applicable, "no disc may be assembled into a book of its own")
		for _, ids := range discs {
			r := rowWithBooks(t, res, ids)
			require.Equal(t, fragSkipNumberedUnsure, r.Skipped, r.SkipReason)
			require.Contains(t, r.SkipReason, "is one of 3 folders of one name numbered apart")
		}
	})
	t.Run("the last disc is held when its siblings are already one book", func(t *testing.T) {
		f := newFragFixture(t)
		f.existingBook(t, "d1", "Arkham Asylum Disc One", "lib/Batman Dark Victory/01_dark_victory", 8, 300)
		f.existingBook(t, "d2", "Arkham Asylum Disc Two", "lib/Batman Dark Victory/02_dark_victory", 8, 300)
		dir := "lib/Batman Dark Victory/03_dark_victory"
		f.numberedSeed(t, dir, discStems(3), 300, nil)
		r := findRow(t, f.plan(t, "op-plan"), noParentRowID(f.path(dir), fragNumberedKey))
		require.Equal(t, fragSkipNumberedUnsure, r.Skipped, r.SkipReason)
		require.Contains(t, r.SkipReason, "is one of 3 folders of one name numbered apart")
	})
	t.Run("folders numbered at the end are discs too, volumes are not", func(t *testing.T) {
		f := newFragFixture(t)
		parts := []string{"lib/Batman Hush/Batman Hush Part 1", "lib/Batman Hush/Batman Hush Part 2"}
		books := []string{"lib/Batman/Batman Book 1", "lib/Batman/Batman Book 2"}
		for _, dir := range append(append([]string{}, parts...), books...) {
			f.numberedSeed(t, dir, hushStems, 300, nil)
		}
		res := f.plan(t, "op-plan")
		for _, dir := range parts {
			r := findRow(t, res, noParentRowID(f.path(dir), fragNumberedKey))
			require.Equal(t, fragSkipNumberedUnsure, r.Skipped, dir)
			require.Contains(t, r.SkipReason, "is one of 2 folders of one name numbered apart", dir)
		}
		for _, dir := range books {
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
	cands := []*fragCandidate{
		cand("/lib/Hush/01_batman_hush"), cand("/lib/Hush/02_batman_hush"), cand("/lib/Hush/02_batman_hush"),
		cand("/lib/Hush/03 - Batman Hush"), // the same name, another separator: the same work
		cand("/lib/Other/01_batman_hush"),  // another parent
		cand("/lib/Hush/01 - Year One"), cand("/lib/Hush/02 - The Long Halloween"),
		cand("/lib/Solo/05_killing_joke"),
		cand("/lib/Hush/04_"), // no name
		// A closing number, with or without a part word.
		cand("/lib/Victory/Dark Victory Part 1"), cand("/lib/Victory/Dark Victory - Part 2"), cand("/lib/Victory/Dark Victory 3"),
		// A volume word names separate works of a series.
		cand("/lib/Series/Batman Book 1"), cand("/lib/Series/Batman Book 2"),
		cand("/lib/Series/Gotham Vol. 1"), cand("/lib/Series/Gotham Vol. 2"),
		// Disc folders are discGroupDir's, folded into their work folder.
		cand("/lib/Knightfall/CD1"), cand("/lib/Knightfall/CD2"),
		// A year is no disc number.
		cand("/lib/Years/Batman 1989"), cand("/lib/Years/Batman 1992"),
	}
	// The first two discs of a third work are already one multi-file book:
	// only the library's file rows show them.
	lib := &fragLibrary{files: map[string][]fragFile{
		"assembled": {{Path: "/lib/Joker/01_the_killing_joke/a.mp3"}, {Path: "/lib/Joker/02_the_killing_joke/b.mp3"}},
	}}
	cands = append(cands, cand("/lib/Joker/03_the_killing_joke"))
	got := numberedDiscSiblings(lib, cands)
	for _, want := range [][]string{
		{"/lib/Hush/01_batman_hush", "/lib/Hush/02_batman_hush", "/lib/Hush/03 - Batman Hush"},
		{"/lib/Victory/Dark Victory - Part 2", "/lib/Victory/Dark Victory 3", "/lib/Victory/Dark Victory Part 1"},
		{"/lib/Joker/01_the_killing_joke", "/lib/Joker/02_the_killing_joke", "/lib/Joker/03_the_killing_joke"},
	} {
		for _, d := range want {
			require.Equal(t, want, got[d], d)
		}
	}
	require.Len(t, got, 9, "%v", got)
	require.Empty(t, numberedDiscSiblings(nil, []*fragCandidate{cand("/lib/Joker/03_the_killing_joke")}),
		"without the library's rows a lone disc has no siblings")
}

// legacyAuthorID gives an author row named name even when CreateAuthor's
// creation gate refuses it ("- Bruce Wayne": leading_punctuation). Prod holds
// such rows, minted before the gate existed, and the planner must read them;
// the rename path is not gated, so the row is created under a plausible name
// and renamed.
// Each call makes its own row: the plausible name is the first of
// legacyAuthorNames no row holds yet.
func (f *fragFixture) legacyAuthorID(t *testing.T, name string) int {
	t.Helper()
	if a, err := f.s.GetAuthorByName(name); err == nil && a != nil {
		return a.ID
	}
	for _, tmp := range legacyAuthorNames {
		if a, err := f.s.GetAuthorByName(tmp); err == nil && a != nil {
			continue
		}
		id := f.authorID(t, tmp)
		require.NoError(t, f.s.UpdateAuthorName(id, name))
		return id
	}
	t.Fatalf("legacyAuthorID: more than %d legacy names in one fixture", len(legacyAuthorNames))
	return 0
}

// legacyAuthorNames are the plausible names legacyAuthorID creates a row
// under before renaming it.
var legacyAuthorNames = []string{"Alfred Pennyworth", "Lucius Fox", "Leslie Thompkins", "Harvey Bullock", "Renee Montoya"}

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
		// No letters left: no evidence of one name (deep review, #5204).
		{"-", "...", true},
		{"?", "!", true},
		{"-", "-", true},
		// Combining marks carry the vowels: two names, not one.
		{"कमल", "कोमल", true},
		{"กิน", "กัน", true},
		{"कमल", "कमल", false},
	} {
		require.Equal(t, tc.want, fragAuthorsDiffer(tc.a, tc.b), "%q vs %q", tc.a, tc.b)
	}
}

// TestFragmentFixer_NumberedSetAuthorNameKey: a numbered set compares its
// members' authors by name, as fragAuthorsDiffer does, not by author row:
// "- Bruce Wayne" is Bruce Wayne (deep review, #5204).
func TestFragmentFixer_NumberedSetAuthorNameKey(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, other string
		applicable  bool
	}{
		{"one name in two author rows", "- Bruce Wayne", true},
		{"two names", "Selina Kyle", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFragFixture(t)
			wayne := f.authorID(t, "Bruce Wayne")
			other := f.legacyAuthorID(t, tc.other)
			ids := f.numberedSeed(t, "lib/Batman Hush", hushStems, 300, &wayne)
			for _, id := range ids[4:] {
				f.setAuthor(t, id, other)
			}
			r := findRow(t, f.plan(t, "op-plan"), noParentRowID(f.path("lib/Batman Hush"), fragNumberedKey))
			if tc.applicable {
				require.True(t, r.Applicable(), "%s: %s", r.Skipped, r.SkipReason)
				return
			}
			require.Equal(t, fragSkipNumberedUnsure, r.Skipped)
			require.Contains(t, r.SkipReason, "the files are by different authors")
		})
	}
}

// TestGroupAuthor_ReadsTheMembersOwnFolder: a junk author copied from a
// member's own folder is no author, also when the row's folder is the one
// above it (a parent set): groupAuthor reads each member's import folder,
// as fragMixedAuthors does (deep review, #5204).
func TestGroupAuthor_ReadsTheMembersOwnFolder(t *testing.T) {
	t.Parallel()
	junk, wayne := 1, 2
	lib := &fragLibrary{authors: map[int]string{junk: "Hush_Part_01", wayne: "Bruce Wayne"}}
	member := func(author *int, title, importPath string) fragGroupMember {
		return fragGroupMember{Frag: &fragCandidate{Book: fragBook{AuthorID: author, Title: title}, ImportPath: importPath}}
	}
	plan := &fragGroupPlan{Dir: "/lib/Batman Hush", Members: []fragGroupMember{
		member(&junk, "Crime Alley", "/lib/Batman Hush/Hush_Part_01/a.mp3"),
		member(&wayne, "Gotham Nights", "/lib/Batman Hush/Hush_Part_02/b.mp3"),
	}}
	require.Equal(t, "Bruce Wayne", groupAuthor(lib, plan))
	// The work folder above a disc folder is read too.
	disc := &fragGroupPlan{Dir: "/lib/Hush_Part_01", Members: []fragGroupMember{
		member(&junk, "Crime Alley", "/lib/Hush_Part_01/CD1/a.mp3"),
		member(&wayne, "Gotham Nights", "/lib/Hush_Part_01/CD2/b.mp3"),
	}}
	require.Equal(t, "Bruce Wayne", groupAuthor(lib, disc))
}
