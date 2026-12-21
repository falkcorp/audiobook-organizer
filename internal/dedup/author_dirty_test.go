// file: internal/dedup/author_dirty_test.go
// guid: 5c8f2e91-3a67-4b04-9d2e-7f1a6c3b8d50

package dedup

import (
	"slices"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// TestIsDirtyAuthorName_CopyrightAndEntityShrapnel pins the C413 creation-gate
// rules. The dirty side is drawn from REAL author rows minted from artist
// tags; the clean side guards against overreach (years inside names, real
// people, the ampersand that survives entity decoding).
func TestIsDirtyAuthorName_CopyrightAndEntityShrapnel(t *testing.T) {
	dirty := []string{
		"&#169",                                 // row 46583 — entity shrapnel
		"&#169;2013 by HarperCollinsPublishers", // row 51870 — whole rights line
		"©2013 by HarperCollinsPublishers",      // decoded form is just as dirty
		"© Big Finish",
		"2013 by HarperCollinsPublishers", // leading standalone year
		"BBC Audio",                       // existing publisher rule still holds
	}
	for _, name := range dirty {
		if !IsDirtyAuthorName(name) {
			t.Errorf("IsDirtyAuthorName(%q) = false, want true", name)
		}
	}
	clean := []string{
		"Brandon Sanderson",
		"J. R. R. Tolkien",
		"Agent 47 Fan",       // year-like digits NOT leading
		"Simone de Beauvoir", // lowercase particle mid-name
	}
	for _, name := range clean {
		if IsDirtyAuthorName(name) {
			t.Errorf("IsDirtyAuthorName(%q) = true, want false", name)
		}
	}
}

// TestFindDuplicateAuthors_ExcludesPartTrackMarkers: filename shrapnel such as
// "Charles Dickens CD2" is not a person, so rows of it are never grouped; nor
// is a lone label such as "Book 2 (Unabridged)" (owner-approved 2026-10-21). Every pair below is one the code BEFORE this
// rule grouped (identical or case-only twins), so the test fails against the
// old newAuthorPrecomputed; the last pair is the positive control that real
// duplicates are still found.
func TestFindDuplicateAuthors_ExcludesPartTrackMarkers(t *testing.T) {
	authors := []database.Author{
		{ID: 1, Name: "Charles Dickens CD2"},
		{ID: 2, Name: "Charles Dickens CD2"},
		{ID: 3, Name: "Maroon 5"},
		{ID: 4, Name: "maroon 5"},
		{ID: 5, Name: "Pip Estella 2 (Unabridged)"},
		{ID: 6, Name: "Pip Estella 2 (Unabridged)"},
		{ID: 9, Name: "Book 2 (Unabridged)"},
		{ID: 10, Name: "Book 2 (Unabridged)"},
		{ID: 11, Name: "[Track 003] 2"},
		{ID: 12, Name: "[Track 003] 2"},
		{ID: 7, Name: "Charles Dickens"},
		{ID: 8, Name: "Charles  Dickens"},
	}
	groups := FindDuplicateAuthors(authors, 0.9, func(int) int { return 1 })
	control := false
	for _, g := range groups {
		ids := []int{g.Canonical.ID}
		for _, v := range g.Variants {
			ids = append(ids, v.ID)
		}
		for _, id := range ids {
			if id <= 6 || id >= 9 {
				t.Errorf("junk author id %d grouped: canonical=%d ids=%v", id, g.Canonical.ID, ids)
			}
		}
		if g.Canonical.ID == 7 || g.Canonical.ID == 8 {
			control = true
		}
	}
	if !control {
		t.Errorf("positive control: real duplicate pair 7/8 not grouped: %+v", groups)
	}
}

// TestFindDuplicateAuthors_ExcludesNonPeople: subtitles, series names and
// studios stored as authors are not grouped as people (owner screenshot
// 2026-12-21: the page offered to merge "A Sci-Fi LitRPG Adventure" into "A
// Slice-of-Life LitRPG Adventure"). Real authors still group.
func TestFindDuplicateAuthors_ExcludesNonPeople(t *testing.T) {
	authors := []database.Author{
		{ID: 1, Name: "A Slice-of-Life LitRPG Adventure"},
		{ID: 2, Name: "A Sci-Fi LitRPG Adventure"},
		{ID: 3, Name: "A. Sci-Fi LitRPG Adventure"},
		{ID: 4, Name: "Brandon Sanderson (GraphicAudio)"},
		{ID: 5, Name: "Brandon Sanderson"},
		{ID: 6, Name: "Sanderson, Brandon"},
		{ID: 7, Name: "Demon Cycle"},
		{ID: 8, Name: "Demon Cycle"},
	}
	groups := FindDuplicateAuthors(authors, 0.9, func(id int) int { return 10 - id })
	if len(groups) != 1 {
		t.Fatalf("want only the Sanderson group, got %+v", groups)
	}
	ids := []int{groups[0].Canonical.ID}
	for _, v := range groups[0].Variants {
		ids = append(ids, v.ID)
	}
	slices.Sort(ids)
	if !slices.Equal(ids, []int{5, 6}) {
		t.Fatalf("Sanderson group = %v, want [5 6]", ids)
	}
}
