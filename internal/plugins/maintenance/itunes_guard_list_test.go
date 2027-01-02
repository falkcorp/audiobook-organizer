// file: internal/plugins/maintenance/itunes_guard_list_test.go
// guid: 2d27701b-74e9-4967-8150-db22a0f6e056

package maintenance

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

// Every fixer is on one side of the books/itunes guard on purpose. The files
// there are still some books' only copy, so a fixer that moves, retags,
// re-points, merges or retires anything keeps the guard; one that writes only
// database details implements repairs.ITunesDatabaseOnly.
// version-group-primary-repair does too, with its own narrower guard: it never
// writes an iTunes book, but may pick a library copy beside one. So does
// link-copies: it holds a listed iTunes copy, but moves an unlisted one to
// another version group. A new fixer fails here
// until it is placed.
func TestITunesGuard_EveryFixerIsPlaced(t *testing.T) {
	keepsGuard := []string{
		// Merge, trash, hide or pick between copies of a book.
		"consolidation-leftovers",
		"duplicate-copies",
		"maintenance.merge-cleanup",
		"maintenance.partial-download-copies",
		"maintenance.stale-merge-marks",
		"maintenance.hidden-copies",
		"retired-versions",
		// Point a book or a file record at another path.
		"reconcile.missing-files",
		"maintenance.book-folder-size",
		"maintenance.late-files",
		"maintenance.relink-pre-fix-imports",
		// Make a held-back import visible as an organized book.
		"maintenance.import-library-state",
		// Queues tag writes into the files.
		"maintenance.outdated-file-names",
		// Runs no framework guard at all: it writes book tags only
		// (repairs.BookTagsOnly).
		"maintenance.tag-franchise",
		// Nor does this one: it writes only a person's rating
		// (repairs.UserStateOnly).
		"maintenance.owner-ratings",
	}
	l := newARSLib(t)
	var got []string
	for _, f := range l.p.Repairs().List() {
		if !repairs.AllowsITunesDatabaseOnly(f) {
			got = append(got, f.ID())
		}
	}
	require.ElementsMatch(t, keepsGuard, got)
}
