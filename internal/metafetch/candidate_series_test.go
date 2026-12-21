// file: internal/metafetch/candidate_series_test.go
// guid: 2018185e-4dec-49b5-8c7e-3fc937f40e19

package metafetch

import (
	"encoding/json"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/metadata"
)

func TestSplitCandidateSeries(t *testing.T) {
	cases := []struct {
		name, series, pos, wantSeries, wantPos string
	}{
		{"comma book", "Mistborn, Book 3", "", "Mistborn", "3"},
		{"hash", "Nameless Sovereign #5", "", "Nameless Sovereign", "5"},
		{"padded bare", "Discworld 05", "", "Discworld", "5"},
		{"provider position wins", "Mistborn, Book 3", "3.5", "Mistborn", "3.5"},
		{"clean name untouched", "The Expanse", "4", "The Expanse", "4"},
		{"junk base left alone", "Disc 3", "", "Disc 3", ""},
		{"bracketed drops number, no position", "Dragon Born [04]", "", "Dragon Born", ""},
		{"empty", "", "2", "", "2"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, p := splitCandidateSeries(tc.series, tc.pos, "")
			if s != tc.wantSeries || p != tc.wantPos {
				t.Fatalf("splitCandidateSeries(%q, %q) = %q, %q; want %q, %q", tc.series, tc.pos, s, p, tc.wantSeries, tc.wantPos)
			}
		})
	}
}

// A series that is the candidate's own title keeps its number in the apply
// dialog: "Fahrenheit 451" is not book 451 of a series called "Fahrenheit".
func TestSplitCandidateSeries_TitleKeepsItsNumber(t *testing.T) {
	if s, p := splitCandidateSeries("Fahrenheit 451", "", "Fahrenheit 451"); s != "Fahrenheit 451" || p != "" {
		t.Fatalf("got %q, %q; want the title kept whole with no position", s, p)
	}
	if s, p := splitCandidateSeries("Discworld 05", "", "Sourcery"); s != "Discworld" || p != "5" {
		t.Fatalf("got %q, %q; want Discworld, 5", s, p)
	}
}

// A candidate cached before the split still reaches every screen split, and its
// hash is stable across decode → encode → decode, so the review list's
// candidate_hash and the apply's pin check agree.
func TestMetadataCandidateUnmarshalSplitsSeries(t *testing.T) {
	raw := []byte(`{"title":"The Hero of Ages","author":"Brandon Sanderson","series":"Mistborn, Book 3","series_secondary":"Cosmere #7","source":"Audible"}`)
	var c MetadataCandidate
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	if c.Series != "Mistborn" || c.SeriesPosition != "3" {
		t.Fatalf("series = %q #%q, want Mistborn #3", c.Series, c.SeriesPosition)
	}
	if c.SeriesSecondary != "Cosmere" || c.SeriesSecondaryPosition != "7" {
		t.Fatalf("secondary = %q #%q, want Cosmere #7", c.SeriesSecondary, c.SeriesSecondaryPosition)
	}
	if c.Title != "The Hero of Ages" {
		t.Fatalf("title changed to %q", c.Title)
	}
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	var again MetadataCandidate
	if err := json.Unmarshal(b, &again); err != nil {
		t.Fatal(err)
	}
	if CandidateHash(c) != CandidateHash(again) {
		t.Fatal("hash changed across a second decode")
	}
}

func TestNewSearchCandidateSplitsSeries(t *testing.T) {
	c := newSearchCandidate(metadata.BookMetadata{Title: "Hero of Ages", Series: "Mistborn, Book 3"}, "Audible", 0.9, nil, localRuntime{}, false)
	if c.Series != "Mistborn" || c.SeriesPosition != "3" {
		t.Fatalf("series = %q #%q, want Mistborn #3", c.Series, c.SeriesPosition)
	}
}
