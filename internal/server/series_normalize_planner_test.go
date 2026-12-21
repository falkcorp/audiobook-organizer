// file: internal/server/series_normalize_planner_test.go
// guid: 4762355a-0d99-475b-ae13-274d3088fc36

package server

import (
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
)

// plannerStore is a MockStore holding series and, per series, its books' titles.
func plannerStore(series []database.Series, titles map[int][]string, authors map[int]string) *database.MockStore {
	store := &database.MockStore{}
	store.GetAllSeriesFunc = func() ([]database.Series, error) { return series, nil }
	store.GetBooksBySeriesIDCoreFunc = func(id int) ([]database.BookCore, error) {
		var out []database.BookCore
		for i, t := range titles[id] {
			out = append(out, database.BookCore{ID: string(rune('a'+id)) + string(rune('0'+i)), Title: t})
		}
		return out, nil
	}
	store.GetAuthorByIDFunc = func(id int) (*database.Author, error) {
		return &database.Author{ID: id, Name: authors[id]}, nil
	}
	store.GetAllSeriesBookCountsFunc = func() (map[int]int, error) {
		counts := make(map[int]int, len(titles))
		for id, ts := range titles {
			counts[id] = len(ts)
		}
		return counts, nil
	}
	return store
}

func actionFor(t *testing.T, actions []seriesNormalizeAction, id int) *seriesNormalizeAction {
	t.Helper()
	for i := range actions {
		if actions[i].SeriesID == id {
			return &actions[i]
		}
	}
	return nil
}

// The prod preview made ~240 duplicate series: "Discworld 05" was renamed to
// "Discworld" beside the existing clean "Discworld". It must merge into it.
func TestComputeSeriesNormalizeActions_MergesIntoExistingCleanSeries(t *testing.T) {
	a := 7
	store := plannerStore([]database.Series{
		{ID: 1, Name: "Discworld", AuthorID: &a},
		{ID: 2, Name: "Discworld 05", AuthorID: &a},
		{ID: 3, Name: "Mort 4", AuthorID: &a}, // uncorroborated, see below
	}, map[int][]string{1: {"Guards! Guards!"}, 2: {"Sourcery"}, 3: {"Mort"}}, map[int]string{7: "Terry Pratchett"})

	actions, err := computeSeriesNormalizeActions(store)
	if err != nil {
		t.Fatal(err)
	}
	if got := actionFor(t, actions, 1); got != nil {
		t.Fatalf("the clean series got an action: %+v", got)
	}
	got := actionFor(t, actions, 2)
	if got == nil || got.Action != "merge_into" || got.MergeTargetID == nil || *got.MergeTargetID != 1 || got.NewPosition != "5" {
		t.Fatalf("Discworld 05: got %+v; want merge_into 1 at position 5", got)
	}
}

// A lone unpadded bare number with nothing backing it is flagged, not cut.
func TestComputeSeriesNormalizeActions_UncorroboratedBareNumberIsFlagged(t *testing.T) {
	a := 3
	store := plannerStore([]database.Series{
		{ID: 1, Name: "Simulacron-3", AuthorID: &a},
		{ID: 2, Name: "Station 11", AuthorID: &a},
	}, map[int][]string{1: {"Counterfeit World"}, 2: {"Some Book"}}, nil)

	actions, err := computeSeriesNormalizeActions(store)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []int{1, 2} {
		got := actionFor(t, actions, id)
		if got == nil || got.Action != "flag" || got.FlagReason != flagUncorroboratedBareNumber || got.NewName != got.OldName {
			t.Fatalf("series %d: got %+v; want an uncorroborated flag with the name unchanged", id, got)
		}
	}
	if got := actionFor(t, actions, 1); got.CandidateName != "Simulacron" || got.CandidatePosition != "3" {
		t.Fatalf("candidate not shown: %+v", got)
	}
}

// Siblings sharing a base corroborate each other: the first is renamed, the
// rest merge into it.
func TestComputeSeriesNormalizeActions_SiblingsCorroborate(t *testing.T) {
	a := 1
	store := plannerStore([]database.Series{
		{ID: 1, Name: "Court of Owls 2", AuthorID: &a},
		{ID: 2, Name: "Court of Owls 3", AuthorID: &a},
	}, map[int][]string{1: {"City of Owls"}, 2: {"Night of the Owls"}}, nil)

	actions, err := computeSeriesNormalizeActions(store)
	if err != nil {
		t.Fatal(err)
	}
	if got := actionFor(t, actions, 1); got == nil || got.Action != "rename" || got.NewName != "Court of Owls" {
		t.Fatalf("first: %+v", got)
	}
	if got := actionFor(t, actions, 2); got == nil || got.Action != "merge_into" || *got.MergeTargetID != 1 {
		t.Fatalf("second: %+v", got)
	}
}

// A number word is held to the same rule as a bare number.
func TestComputeSeriesNormalizeActions_OrdinalNeedsCorroboration(t *testing.T) {
	a := 4
	store := plannerStore([]database.Series{
		{ID: 1, Name: "Ready Player One", AuthorID: &a},
	}, map[int][]string{1: {"Ready Player Two"}}, nil)
	actions, err := computeSeriesNormalizeActions(store)
	if err != nil {
		t.Fatal(err)
	}
	if got := actionFor(t, actions, 1); got == nil || got.Action != "flag" || got.FlagReason != flagUncorroboratedBareNumber {
		t.Fatalf("Ready Player One: %+v", got)
	}
}

// A series that is its book's title keeps its number ("Fahrenheit 451"), and a
// base that is the author's surname is not made a series.
func TestComputeSeriesNormalizeActions_TitlesAndAuthorNamesAreKept(t *testing.T) {
	a := 9
	store := plannerStore([]database.Series{
		{ID: 1, Name: "Fahrenheit 451", AuthorID: &a},
		{ID: 2, Name: "Bradbury 05", AuthorID: &a},
	}, map[int][]string{1: {"Fahrenheit 451"}, 2: {"The Martian Chronicles"}}, map[int]string{9: "Ray Bradbury"})

	actions, err := computeSeriesNormalizeActions(store)
	if err != nil {
		t.Fatal(err)
	}
	if got := actionFor(t, actions, 1); got == nil || got.Action != "flag" || got.FlagReason != string(metadata.FlagNameEqualsTitle) {
		t.Fatalf("Fahrenheit 451: %+v", got)
	}
	if got := actionFor(t, actions, 2); got != nil {
		t.Fatalf("Bradbury 05 should be left alone: %+v", got)
	}
}

// Round 3 of the 2026-12-21 prod preview.

// A clean series with no books is no evidence: "Fahrenheit 451" is not book
// 451 of an empty "Fahrenheit" row, and "Dungeon Diving 101" is not #101.
func TestComputeSeriesNormalizeActions_EmptyCleanSeriesDoesNotCorroborate(t *testing.T) {
	a := 2
	store := plannerStore([]database.Series{
		{ID: 1, Name: "Fahrenheit", AuthorID: &a},
		{ID: 2, Name: "Fahrenheit 451", AuthorID: &a},
		{ID: 3, Name: "Dungeon Diving", AuthorID: &a},
		{ID: 4, Name: "Dungeon Diving 101", AuthorID: &a},
	}, map[int][]string{2: {"A Novel"}, 4: {"Floor One"}}, nil)
	actions, err := computeSeriesNormalizeActions(store)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []int{2, 4} {
		if got := actionFor(t, actions, id); got == nil || got.Action != "flag" {
			t.Fatalf("series %d: %+v; want a flag", id, got)
		}
	}
}

// A clean series that holds books still corroborates, and a contaminated row
// merges into it.
func TestComputeSeriesNormalizeActions_CleanSeriesWithBooksCorroborates(t *testing.T) {
	a := 2
	store := plannerStore([]database.Series{
		{ID: 1, Name: "Mistborn", AuthorID: &a},
		{ID: 2, Name: "Mistborn 3", AuthorID: &a},
	}, map[int][]string{1: {"The Final Empire"}, 2: {"The Hero of Ages"}}, nil)
	actions, err := computeSeriesNormalizeActions(store)
	if err != nil {
		t.Fatal(err)
	}
	if got := actionFor(t, actions, 2); got == nil || got.Action != "merge_into" || *got.MergeTargetID != 1 || got.NewPosition != "3" {
		t.Fatalf("Mistborn 3: %+v", got)
	}
}

// Positions over 99 need a series holding books to vouch for them, padded or
// not, keyword or not.
func TestComputeSeriesNormalizeActions_PositionOver99IsFlagged(t *testing.T) {
	a := 5
	store := plannerStore([]database.Series{
		{ID: 1, Name: "My Vampire System 201", AuthorID: &a},
		{ID: 2, Name: "My Vampire System 401", AuthorID: &a},
		{ID: 3, Name: "Cradle Book 101", AuthorID: &a},
	}, map[int][]string{}, nil)
	actions, err := computeSeriesNormalizeActions(store)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []int{1, 2, 3} {
		got := actionFor(t, actions, id)
		if got == nil || got.Action != "flag" || got.FlagReason != flagPositionOutOfRange {
			t.Fatalf("series %d: %+v; want %s", id, got, flagPositionOutOfRange)
		}
	}
}

// "Part N" numbers the parts of one book: no action at all.
func TestComputeSeriesNormalizeActions_PartIsNotAPosition(t *testing.T) {
	a := 6
	store := plannerStore([]database.Series{
		{ID: 1, Name: "Blood Trade Part 2", AuthorID: &a},
		{ID: 2, Name: "Kate in Waiting-Part02", AuthorID: &a},
		{ID: 3, Name: "Jonathan Strange part 4", AuthorID: &a},
		{ID: 4, Name: "La Horde Partie 3", AuthorID: &a},
	}, map[int][]string{1: {"Blood Trade"}, 2: {"Kate in Waiting"}, 3: {"Jonathan Strange"}, 4: {"La Horde"}}, nil)
	actions, err := computeSeriesNormalizeActions(store)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []int{1, 2, 3, 4} {
		if got := actionFor(t, actions, id); got != nil {
			t.Fatalf("series %d: %+v; want no action", id, got)
		}
	}
}

// Several authors' rows renamed to one name are flagged, and so is a merge
// into one of them.
func TestComputeSeriesNormalizeActions_DuplicateRenameTargetsAreFlagged(t *testing.T) {
	a, b := 1, 2
	store := plannerStore([]database.Series{
		{ID: 1, Name: "The Burning Maze 01", AuthorID: &a},
		{ID: 2, Name: "The Burning Maze 02", AuthorID: &a},
		{ID: 3, Name: "The Burning Maze 03", AuthorID: &b},
		{ID: 4, Name: "Wheel of Time 07", AuthorID: &b},
	}, map[int][]string{1: {"x"}, 2: {"y"}, 3: {"z"}, 4: {"w"}}, nil)
	actions, err := computeSeriesNormalizeActions(store)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []int{1, 2, 3} {
		got := actionFor(t, actions, id)
		if got == nil || got.Action != "flag" || got.FlagReason != flagDuplicateRenameTarget || got.NewName != got.OldName || got.MergeTargetID != nil {
			t.Fatalf("series %d: %+v; want %s", id, got, flagDuplicateRenameTarget)
		}
	}
	if got := actionFor(t, actions, 4); got == nil || got.Action != "rename" || got.NewName != "Wheel of Time" {
		t.Fatalf("Wheel of Time 07: %+v", got)
	}
}

// File-name bases and bracketed book-title debris are flagged, not created.
func TestComputeSeriesNormalizeActions_FileNameAndBracketedTitleAreFlagged(t *testing.T) {
	a := 3
	store := plannerStore([]database.Series{
		{ID: 1, Name: "Listening-to-Arcane-Kingdom-Scribd 05", AuthorID: &a},
		{ID: 2, Name: "Dragon Heart [02]", AuthorID: &a},
	}, map[int][]string{1: {"x"}, 2: {"Dragon Heart"}}, nil)
	actions, err := computeSeriesNormalizeActions(store)
	if err != nil {
		t.Fatal(err)
	}
	if got := actionFor(t, actions, 1); got == nil || got.FlagReason != flagFileNameBase {
		t.Fatalf("file name: %+v", got)
	}
	if got := actionFor(t, actions, 2); got == nil || got.FlagReason != flagBaseIsBookTitle {
		t.Fatalf("bracketed: %+v", got)
	}
}

// Round 4 (second prod preview, 2026-12-21).

// Rows at the SAME position are one book filed twice, not corroboration:
// two "Fahrenheit 451" rows still may not merge into an empty "Fahrenheit".
func TestComputeSeriesNormalizeActions_SamePositionSiblingsDoNotCorroborate(t *testing.T) {
	a := 2
	store := plannerStore([]database.Series{
		{ID: 1, Name: "Fahrenheit", AuthorID: &a},
		{ID: 2, Name: "Fahrenheit 451", AuthorID: &a},
		{ID: 3, Name: "fahrenheit 451", AuthorID: &a},
		{ID: 4, Name: "Babel-17", AuthorID: &a},
		{ID: 5, Name: "Babel 17", AuthorID: &a},
	}, map[int][]string{2: {"Fahrenheit 451 (Unabridged)"}, 3: {"F451"}, 4: {"Babel 17 Novel"}, 5: {"B17"}}, nil)
	actions, err := computeSeriesNormalizeActions(store)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []int{2, 3, 4, 5} {
		if got := actionFor(t, actions, id); got == nil || got.Action != "flag" {
			t.Fatalf("series %d: %+v; want a flag", id, got)
		}
	}
}

// "Blood Music 2" holding the book "Blood Music" is a part of that book.
func TestComputeSeriesNormalizeActions_BaseIsBookTitle(t *testing.T) {
	a := 8
	store := plannerStore([]database.Series{
		{ID: 1, Name: "Blood Music 1", AuthorID: &a},
		{ID: 2, Name: "Blood Music 2", AuthorID: &a},
	}, map[int][]string{1: {"Blood Music"}, 2: {"Blood Music"}}, nil)
	actions, err := computeSeriesNormalizeActions(store)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []int{1, 2} {
		if got := actionFor(t, actions, id); got == nil || got.FlagReason != flagBaseIsBookTitle {
			t.Fatalf("series %d: %+v", id, got)
		}
	}
}

// Every bracketed number is left to the owner in bulk.
func TestComputeSeriesNormalizeActions_BracketedIsFlagged(t *testing.T) {
	a := 8
	store := plannerStore([]database.Series{
		{ID: 1, Name: "Catalyst Gate (1)", AuthorID: &a},
		{ID: 2, Name: "Catalyst Gate (2)", AuthorID: &a},
	}, map[int][]string{1: {"Part One"}, 2: {"Part Two"}}, nil)
	actions, err := computeSeriesNormalizeActions(store)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []int{1, 2} {
		if got := actionFor(t, actions, id); got == nil || got.FlagReason != flagBracketedReview {
			t.Fatalf("series %d: %+v", id, got)
		}
	}
}

// A rename onto a name another author's clean series already has is flagged.
func TestComputeSeriesNormalizeActions_RenameBesideOtherAuthorsSeriesIsFlagged(t *testing.T) {
	a, b := 1, 2
	store := plannerStore([]database.Series{
		{ID: 1, Name: "Honor Harrington", AuthorID: &a},
		{ID: 2, Name: "Honor Harrington 07", AuthorID: &b},
	}, map[int][]string{1: {"On Basilisk Station"}, 2: {"In Enemy Hands"}}, nil)
	actions, err := computeSeriesNormalizeActions(store)
	if err != nil {
		t.Fatal(err)
	}
	if got := actionFor(t, actions, 2); got == nil || got.FlagReason != flagDuplicateRenameTarget {
		t.Fatalf("Honor Harrington 07: %+v", got)
	}
}

// A row that is several books filed as one is never renamed or merged: the
// 2026-12-21 live run moved a 1,626-file "Safehold 04" row titled "David
// Weber" into Safehold/ and tagged its files Safehold #4.
func TestComputeSeriesNormalizeActions_MemberNotOneBookIsFlagged(t *testing.T) {
	a := 4
	store := plannerStore([]database.Series{
		{ID: 1, Name: "Safehold", AuthorID: &a},
		{ID: 2, Name: "Safehold 04", AuthorID: &a},
		{ID: 3, Name: "Safehold 05", AuthorID: &a},
	}, map[int][]string{1: {"Off Armageddon Reef"}, 2: {"David Weber"}, 3: {"How Firm a Foundation"}}, map[int]string{4: "David Weber"})
	long := 100 * 3600
	base := store.GetBooksBySeriesIDCoreFunc
	store.GetBooksBySeriesIDCoreFunc = func(id int) ([]database.BookCore, error) {
		out, err := base(id)
		if id == 3 {
			for i := range out {
				out[i].Duration = &long
			}
		}
		return out, err
	}
	actions, err := computeSeriesNormalizeActions(store)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []int{2, 3} {
		if got := actionFor(t, actions, id); got == nil || got.FlagReason != flagMemberNotOneBook {
			t.Fatalf("series %d: %+v; want %s", id, got, flagMemberNotOneBook)
		}
	}
}
