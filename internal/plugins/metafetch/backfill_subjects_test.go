// file: internal/plugins/metafetch/backfill_subjects_test.go
// guid: 67867caa-8232-4082-ab1a-0cbbb5855b19

package metafetch

import (
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	"github.com/falkcorp/mediacore/tasks"
)

// A running library-walk backfill must not hold other book writers in the
// queue: each backfill's dispatch write set is only the backfills' own claim,
// while Effects.Writes keeps every table the run writes for the write fence.
func TestBackfillKinds_DispatchOnlyOnTheirOwnClaim(t *testing.T) {
	claim := tasks.Res("books", string(bookres.MetafetchBackfill))
	deps := booksDeps(t, nil)
	for _, k := range []tasks.Kind{asinBackfillKind, descBackfillKind, genreBackfillKind, explicitBackfillKind, audibleFillKind} {
		c := tasks.CommonOf(kindByName(t, deps, k))
		if c.Subjects == nil {
			t.Errorf("%s: no Subjects; its dispatch write set would be every table it writes", k)
			continue
		}
		got, err := c.Subjects(nil)
		if err != nil || len(got) != 1 || got[0] != claim {
			t.Errorf("%s: subjects = %v, %v; want only %v", k, got, err, claim)
		}
		declared := c.Effects.WriteSet()
		if !tasks.Covers(declared, claim) {
			t.Errorf("%s: Effects.Writes %v does not cover its subject", k, declared)
		}
		if !tasks.Covers(declared, tasks.Res("books", string(bookres.Books))) {
			t.Errorf("%s: Effects.Writes lost books: the write fence would refuse its own writes", k)
		}
		// A book writer beside it (an apply, a merge) does not overlap.
		for _, r := range []bookres.Resource{bookres.Books, bookres.Authors, bookres.MetadataCache, bookres.Indexes} {
			if tasks.Covers(got, tasks.Res("books", string(r))) {
				t.Errorf("%s: dispatch set covers %s", k, r)
			}
		}
	}
}
