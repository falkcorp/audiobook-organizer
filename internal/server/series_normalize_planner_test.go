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
