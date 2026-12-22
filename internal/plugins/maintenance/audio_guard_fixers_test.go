// file: internal/plugins/maintenance/audio_guard_fixers_test.go
// guid: b0d1e34b-e24f-463c-b843-c9e7857f292f

package maintenance

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

// lfSetRowDuration sets the length of one seeded row.
func (f *lfFixture) lfSetRowDuration(t *testing.T, bookID, rowID string, sec int) {
	t.Helper()
	rows, err := f.s.GetBookFiles(bookID)
	require.NoError(t, err)
	for i := range rows {
		if rows[i].ID == rowID {
			rows[i].Duration = database.Secs(sec)
			require.NoError(t, f.s.UpdateBookFile(rowID, &rows[i]))
			return
		}
	}
	t.Fatalf("no row %s on %s", rowID, bookID)
}

// The leftover repair retires a book into the book that owns its file. A novel
// whose file is one of a many-file row's is not a leftover of that row: the row
// is an author's folder or a series.
func TestConsolidationLeftovers_WholeBookIsHeld(t *testing.T) {
	f := newLFFixture(t)
	// The sizes match the lengths, or the store's duration check rewrites them.
	id := f.leftover(t, "Novel", "lib/A2/S2/03 - Two/03 - Two.mp3", 210000, "hh")
	f.combined(t, "Shelf", "lib/A2/S2/Two", map[string]int{"Two - 03.mp3": 210000, "Two - 04.mp3": 2300}, map[string]string{"Two - 03.mp3": "hh"})
	row, ok := lfRow(f.planLF(t, "op-short"), id)
	require.True(t, ok)
	require.Empty(t, row.Skipped, "control: a 10 minute leftover is retired")

	f.lfSetRowDuration(t, id, f.rowIDs["Novel"], 0)
	rows, err := f.s.GetBookFiles(id)
	require.NoError(t, err)
	rows[0].FileSize = 300 << 20
	rows[0].Duration = database.Secs(32400)
	require.NoError(t, f.s.UpdateBookFile(rows[0].ID, &rows[0]))
	crow, err := f.s.GetBookFiles(f.ids["Shelf"])
	require.NoError(t, err)
	for i := range crow {
		if crow[i].ID == f.rowIDs["Shelf/Two - 03.mp3"] {
			require.NoError(t, os.Truncate(crow[i].FilePath, 300<<20))
			crow[i].FileSize, crow[i].Duration = 300<<20, database.Secs(32400)
			require.NoError(t, f.s.UpdateBookFile(crow[i].ID, &crow[i]))
		}
	}
	row, ok = lfRow(f.planLF(t, "op-long"), id)
	require.True(t, ok)
	require.Equal(t, "held_whole_book", row.Skipped, row.SkipReason)
}

func TestConsolidationLeftovers_AuthorFolderIsHeld(t *testing.T) {
	f := newLFFixture(t)
	id := f.leftover(t, "Short", "lib/A2/S2/03 - Two/03 - Two.mp3", 2100, "hh")
	combined := f.combined(t, "Jane Author", "lib/A2/S2/Two", map[string]int{"Two - 03.mp3": 2100, "Two - 04.mp3": 2300}, map[string]string{"Two - 03.mp3": "hh"})
	a, err := f.s.CreateAuthor("Jane Author")
	require.NoError(t, err)
	f.setAuthor(t, combined, a.ID)
	row, ok := lfRow(f.planLF(t, "op-folder"), id)
	require.True(t, ok)
	require.Equal(t, "held_author_folder", row.Skipped, row.SkipReason)
}

// The shared retire clears the book's path, so a book whose path is the only
// pointer to audio on disk is refused before anything is written.
func TestRetireInto_UnrecordedAudioIsRefused(t *testing.T) {
	d := newDCFixture(t)
	s, l := d.dune(t)
	p := d.file(t, "lib/Dune copy/real.m4b", 999)
	_, err := d.s.ModifyBook(l, func(b *database.Book) error { b.FilePath = p; return nil })
	require.NoError(t, err)

	w := repairs.NewWriter(d.s, d.s, dcFixerID, "bulk_update", "repairs-").WithJournal(d.s, d.s, "op-lost")
	steps, err := retireInto(context.Background(), d.p, d.s, w, time.Now, dcFixerID, l, s, nil)
	require.ErrorIs(t, err, repairs.ErrChangedSincePlan)
	require.Zero(t, steps)
	require.True(t, d.live(t, "L"))
}

// Files named "<title> - N" of whole-book length are the books of a series, not
// the chapters of one book.
func TestFsRegroupFragments_WholeBooksRefused(t *testing.T) {
	s := regroupStore(t)
	ids := seedFragments(t, s, fsFragBase(t), "Knightfall", 3)
	require.Len(t, fsGroupsOf(fsPlan(t, s), fsCatFragments), 1, "control: short pieces are a fragments group")
	stale := fsPlan(t, s)

	nine := 32400
	_, err := s.ModifyBook(ids[1], func(b *database.Book) error { b.Duration = &nine; return nil })
	require.NoError(t, err)
	require.Empty(t, fsGroupsOf(fsPlan(t, s), fsCatFragments), "a 9 h member was planned as a chapter")

	// And a plan made before the length was known does not apply.
	_, err = fsApplyPlan(context.Background(), s, nil, fsQueue{}, stale, fsRegroupParams{}, &opIDReporter{id: "op-whole"})
	require.NoError(t, err)
	for _, id := range ids {
		b, err := s.GetBookByID(id)
		require.NoError(t, err)
		require.False(t, b.IsSoftDeleted(), "%s was folded away", id)
	}
}
