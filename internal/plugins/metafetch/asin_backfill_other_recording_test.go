// file: internal/plugins/metafetch/asin_backfill_other_recording_test.go
// guid: 89ba89be-9dd0-4043-9039-dbc7547d974e

package metafetch

import (
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
)

// The gate proves the book; an ASIN names one recording of it.
func TestASINBackfill_RefusesAnotherRecording(t *testing.T) {
	const asin = "B00I2VWW5U"
	for _, tc := range []struct {
		name     string
		narrator string // the book's
		minutes  int    // the book's; Audible's is 972
		reader   string // Audible's
		cached   bool   // the search answer lacks the narrators
		reason   string // "" when the ASIN is written
	}{
		{name: "same narrator and length", narrator: "Tim Reynolds", minutes: 970, reader: "Tim Reynolds"},
		{name: "no narrator on the book", minutes: 970, reader: "Tim Reynolds"},
		{name: "the author as narrator says nothing", narrator: "Pierce Brown", minutes: 970, reader: "Tim Reynolds"},
		{name: "length unknown", narrator: "Tim Reynolds", reader: "Tim Reynolds"},
		{name: "another narrator", narrator: "Ann Reader", minutes: 970, reader: "Tim Reynolds", reason: rejectOtherNarrator},
		{name: "another narrator, asked for", narrator: "Ann Reader", minutes: 970, reader: "Tim Reynolds", cached: true, reason: rejectOtherNarrator},
		{name: "ten minutes shorter", narrator: "Tim Reynolds", minutes: 962, reader: "Tim Reynolds", reason: rejectOtherLength},
	} {
		t.Run(tc.name, func(t *testing.T) {
			full := rrProduct()
			full.Narrators = []string{tc.reader}
			found := full
			if tc.cached {
				found.Narrators = nil
			}
			fa := &fakeAudible{byTitle: map[string][]metadata.AudibleIdentity{"red rising": {found}},
				byKW: map[string][]metadata.AudibleIdentity{isbnRR: {found}}, byASIN: map[string]*metadata.AudibleIdentity{asin: &full}}
			p, s := newASINTestPlugin(t, fa)
			aid := mkAuthor(t, s, "Pierce Brown")
			b := &database.Book{Title: "Red Rising", AuthorID: &aid, ISBN13: new(isbnRR), FilePath: "/x/rr.m4b"}
			if tc.narrator != "" {
				b.Narrator = &tc.narrator
			}
			if tc.minutes > 0 {
				b.Duration = new(tc.minutes * 60)
			}
			id := mkBook(t, s, b).ID

			want := asin
			if tc.reason != "" {
				want = ""
			}
			preview := runASIN(t, p, "{}").res(t)
			live := runASIN(t, p, `{"dry_run":false}`).res(t)
			require.Equal(t, want, asinOf(t, s, id))
			require.Equal(t, preview.MatchedWritten, live.MatchedWritten)
			if tc.reason == "" {
				require.EqualValues(t, 1, live.MatchedWritten)
				return
			}
			require.EqualValues(t, 1, live.NoMatch)
			require.EqualValues(t, 1, live.RejectReasons[tc.reason])
			calls := fa.calls.Load()
			runASIN(t, p, `{"dry_run":false}`)
			require.Equal(t, calls, fa.calls.Load(), "remembered like any miss")
		})
	}
}
