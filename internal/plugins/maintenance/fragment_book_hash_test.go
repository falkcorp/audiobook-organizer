// file: internal/plugins/maintenance/fragment_book_hash_test.go
// guid: e124e34e-4ae9-4e8d-a744-103809d5f6fc

package maintenance

import (
	"fmt"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// bookHashFixture is the Gaiman organized-fragment shape (prod 2026-12-16):
// a single-file chapter book whose file row carries no hash, no original
// filename and no size, but whose BOOK recorded the hash of the file it was
// made from, which is a row of the full book P.
func bookHashFixture(t *testing.T, bookHash string) (*dcFixture, string, string) {
	t.Helper()
	d := newDCFixture(t)
	p := d.copyBook(t, "P", "Anansi Boys", "lib/Anansi Boys", dcRow{track: 1, dur: 600, hash: "h1"}, dcRow{track: 2, dur: 600, hash: "h2"})
	fp := d.file(t, "lib/Anansi Boys/1-02 Anansi Boys/AB-1_02 - Anansi Boys_copy1.m4b", 777)
	frag := d.book(t, "frag", "02", fp, nil)
	require.NoError(t, d.s.CreateBookFile(&database.BookFile{BookID: frag, FilePath: fp, Duration: database.Secs(600)}))
	_, err := d.s.ModifyBook(frag, func(b *database.Book) error {
		b.FileHash = &bookHash
		b.OrganizedFileHash = &bookHash
		return nil
	})
	require.NoError(t, err)
	return d, p, frag
}

func TestFragmentFixer_BookHashPairsAnUnhashedFragment(t *testing.T) {
	d, p, frag := bookHashFixture(t, "h2")
	res := d.planFor(t, fragFixerID, "op-plan", nil)
	r := findParentRow(t, res, p)
	require.True(t, r.Applicable(), r.SkipReason)
	require.ElementsMatch(t, []string{p, frag}, r.BookIDs)
	require.Contains(t, fmt.Sprint(r.Evidence), fragEvBookHash)

	out := d.applyFor(t, fragFixerID, "op-plan", "op-apply", []string{r.RowID})
	require.Equal(t, 1, out.Applied, "%+v", out.Rows)
	require.False(t, d.live(t, "frag"))
	files, err := d.s.GetBookFiles(p)
	require.NoError(t, err)
	require.Len(t, files, 2, "the parent keeps its own rows; nothing is repointed")
}

func TestFragmentFixer_BookHashNeverRepoints(t *testing.T) {
	d, p, frag := bookHashFixture(t, "h2")
	files, err := d.s.GetBookFiles(p)
	require.NoError(t, err)
	for _, f := range files {
		if f.FileHash == "h2" {
			require.NoError(t, os.Remove(f.FilePath))
		}
	}
	res := d.planFor(t, fragFixerID, "op-plan", nil)
	for _, r := range res.Rows {
		for _, id := range r.BookIDs {
			if id == frag {
				require.False(t, r.Applicable(), "a book-level hash names the source file, not these bytes: never a repoint (%s %s)", r.RowID, r.Class)
			}
		}
	}
}

func TestFragmentFixer_BookHashIgnoredWhenTheFileRowHasOne(t *testing.T) {
	d, p, frag := bookHashFixture(t, "h2")
	rows, err := d.s.GetBookFiles(frag)
	require.NoError(t, err)
	require.NoError(t, d.s.SetBookFileHash(rows[0].ID, "zz"))
	res := d.planFor(t, fragFixerID, "op-plan", nil)
	for _, r := range res.Rows {
		if r.RowID == "copy:"+p {
			require.NotContains(t, r.BookIDs, frag, "the file row's own hash wins over the book's")
		}
	}
}

func TestFragmentFixer_EmptyFileBookHashMatchesNothing(t *testing.T) {
	d, p, frag := bookHashFixture(t, fragEmptySHA256)
	files, err := d.s.GetBookFiles(p)
	require.NoError(t, err)
	require.NoError(t, d.s.SetBookFileHash(files[0].ID, fragEmptySHA256))
	res := d.planFor(t, fragFixerID, "op-plan", nil)
	for _, r := range res.Rows {
		if r.RowID == "copy:"+p {
			require.NotContains(t, r.BookIDs, frag)
		}
	}
}
