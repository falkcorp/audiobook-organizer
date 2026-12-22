// file: internal/authorevidence/decide_test.go
// guid: 9fb10edf-1e4c-4940-a5ea-63fb4b3d330a

package authorevidence

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/authority"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

func TestDecide(t *testing.T) {
	ann := Candidate{ID: 1, Name: "Ann Leckie", ASINs: []string{"B000ANN001"}}
	bob := Candidate{ID: 2, Name: "Bob Stone"}
	otherAnn := Candidate{ID: 3, Name: "Ann Leckie", ASINs: []string{"B000ANN999"}}
	list := func(as ...Listed) AppliedAuthors { return AppliedAuthors{Authors: as, Source: "the match"} }
	none := AppliedAuthors{Missing: "the book has no applied metadata"}
	one := func(string) int { return 1 }

	for name, tc := range map[string]struct {
		cands    []Candidate
		ev       Evidence
		live     func(string) int
		winner   int
		tier     Tier
		disagree bool
		why      string
	}{
		"ASIN beats the tag": {
			cands: []Candidate{ann, bob}, ev: Evidence{Applied: list(Listed{"A. Leckie", "B000ANN001"}), Tags: [][]string{{"Bob Stone"}}},
			winner: 1, tier: TierASIN, disagree: true,
		},
		"applied name beats the tag": {
			cands: []Candidate{ann, bob}, ev: Evidence{Applied: list(Listed{Name: "Bob Stone"}), Tags: [][]string{{"Ann Leckie"}}},
			winner: 2, tier: TierApplied, disagree: true,
		},
		"the first listed author wins over a co-author": {
			cands: []Candidate{ann, bob}, ev: Evidence{Applied: list(Listed{Name: "Bob Stone"}, Listed{"Ann Leckie", "B000ANN001"})},
			winner: 2, tier: TierApplied,
		},
		"the tag alone wins over nothing": {
			cands: []Candidate{ann, bob}, ev: Evidence{Applied: none, Tags: [][]string{{"bob  stone"}, {"Bob Stone"}}},
			winner: 2, tier: TierTag,
		},
		"files that disagree are no evidence": {
			cands: []Candidate{ann, bob}, ev: Evidence{Applied: none, Tags: [][]string{{"Bob Stone"}, {"Ann Leckie"}}},
			why: "more than one",
		},
		"nothing": {cands: []Candidate{ann, bob}, ev: Evidence{Applied: none}, why: "no applied metadata"},
		"metadata naming neither is not overruled by the tag": {
			cands: []Candidate{ann, bob}, ev: Evidence{Applied: list(Listed{Name: "Someone Else"}), Tags: [][]string{{"Bob Stone"}}},
			why: "Someone Else",
		},
		"a listed ASIN never matches a namesake by name": {
			cands: []Candidate{otherAnn, bob}, ev: Evidence{Applied: list(Listed{"Ann Leckie", "B000ANN001"})}, why: "another Audible author",
		},
		"two candidates of one name tie": {
			cands: []Candidate{ann, otherAnn}, ev: Evidence{Applied: list(Listed{Name: "Ann Leckie"})}, why: "2 authors",
		},
		"a name two live records carry is a tie": {
			cands: []Candidate{ann, bob}, ev: Evidence{Applied: list(Listed{Name: "Bob Stone"})}, live: func(string) int { return 2 }, why: "2 authors",
		},
		"a tag two live records carry is a tie": {
			cands: []Candidate{ann, bob}, ev: Evidence{Applied: none, Tags: [][]string{{"Bob Stone"}}}, live: func(string) int { return 2 }, why: "2 authors",
		},
		"a tag naming nobody decides nothing": {
			cands: []Candidate{{ID: 4, Name: "Audiobook"}, bob}, ev: Evidence{Applied: none, Tags: [][]string{{"Audiobook"}}}, why: "none of the candidates",
		},
		"the person after a stand-in in the tag wins": {
			cands: []Candidate{{ID: 4, Name: "Various"}, bob}, ev: Evidence{Applied: none, Tags: [][]string{{"Various", "Bob Stone"}}},
			winner: 2, tier: TierTag,
		},
		"a sort prefix in the tag names the clean record": {
			cands: []Candidate{{ID: 4, Name: "zzBob Stone"}, bob}, ev: Evidence{Applied: none, Tags: [][]string{{"zzBob Stone"}}},
			winner: 2, tier: TierTag, disagree: true, // a rescan reads "zzBob Stone" back
		},
		"applied metadata may credit a collective": {
			cands: []Candidate{{ID: 4, Name: "Various Authors"}, bob}, ev: Evidence{Applied: list(Listed{Name: "Various Authors"})},
			winner: 4, tier: TierApplied,
		},
	} {
		t.Run(name, func(t *testing.T) {
			live := tc.live
			if live == nil {
				live = one
			}
			v := Decide(tc.cands, tc.ev, live, authority.Empty())
			require.Equal(t, tc.winner, v.Winner, v.Why)
			require.Equal(t, tc.tier, v.Tier)
			require.Equal(t, tc.disagree, v.TagDisagrees)
			require.Contains(t, v.Why, tc.why)
			require.NotEmpty(t, v.Why)
		})
	}
}

func TestNamesPerson(t *testing.T) {
	for name, want := range map[string]bool{
		"Jim Butcher": true, "pirateaba": true, "J. N. Chaney": true, "Le Guin, Ursula K.": true, "ZZ Packer": true,
		"Audiobook": false, "Unknown": false, "Unknown Author": false, "Various": false, "Various Authors": false,
		"zzJim Butcher": false, "+Brandon Sanderson": false, "Charles Dickens CD2": false, "": false,
	} {
		require.Equal(t, want, NamesPerson(name), name)
	}
}

func TestRead_CollectsArtistTagsWithoutTheNarrator(t *testing.T) {
	st := newStore(t)
	narrator := "Read Er"
	b, err := st.CreateBook(&database.Book{Title: "A Book", Format: "m4b", FilePath: "/lib/a.m4b", Narrator: &narrator})
	require.NoError(t, err)
	require.NoError(t, st.CreateBookFile(&database.BookFile{BookID: b.ID, FilePath: "/lib/a.m4b", Format: "m4b",
		RawTags: database.NewFileTags(map[string]string{"artist": "Read Er", "ALBUM_ARTIST": "Ann Leckie, Bob Stone", "title": "Someone"})}))
	ev, err := Read(st, b)
	require.NoError(t, err)
	require.Equal(t, [][]string{{"Ann Leckie", "Bob Stone"}}, ev.Tags)
	require.NotEmpty(t, ev.Applied.Missing)
}
