// file: internal/plugins/maintenance/fragment_whole_book_guard_test.go
// guid: 54da55f2-7bb3-4b24-8073-abd9104d3a4a

package maintenance

import (
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// The library that lost its books: an author's folder imported as one row that
// lists every novel, and each novel as a book of its own.
func TestFragmentFixer_WholeBooksAreNeverFragments(t *testing.T) {
	const h = 3600
	cases := []struct {
		name, parentTitle, author, fragTitle, file string
		dur                                        int
		size                                       int64
		gone                                       bool
		skip                                       string // "" = still folded
	}{
		{name: "novel whose name ends in a number", parentTitle: "Collected Files", fragTitle: "Blood Mage 2", file: "Blood Mage 2.mp3", dur: 9 * h, skip: fragSkipWholeBook},
		{name: "novel with a plain name", parentTitle: "Collected Files", fragTitle: "Blood Mage", file: "Blood Mage.mp3", dur: 9 * h, skip: fragSkipWholeBook},
		{name: "novel sharing its parent's words", parentTitle: "Blood Mage Collection", fragTitle: "Blood Mage 2", file: "Blood Mage 2.mp3", dur: 9 * h, skip: fragSkipWholeBook},
		{name: "novel whose own file is gone", parentTitle: "Collected Files", fragTitle: "Blood Mage 2", file: "Blood Mage 2.mp3", dur: 9 * h, gone: true, skip: fragSkipWholeBook},
		{name: "unknown length, a book's size", parentTitle: "Blood Mage", fragTitle: "02", file: "02.mp3", size: 120 << 20, skip: fragSkipWholeBook},
		{name: "novella in an author's folder", parentTitle: "Logan Jacobs", author: "Logan Jacobs", fragTitle: "Logan Jacobs - 02", file: "02.mp3", dur: h, skip: fragSkipAuthorFolder},
		{name: "chapter", parentTitle: "Blood Mage", author: "Logan Jacobs", fragTitle: "02", file: "02.mp3", dur: 600},
		{name: "chapter of unknown length", parentTitle: "Blood Mage", fragTitle: "02", file: "02.mp3"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := newDCFixture(t)
			p := d.copyBook(t, "P", tc.parentTitle, "lib/P", dcRow{track: 1, dur: 600, hash: "h1"}, dcRow{track: 2, dur: tc.dur, hash: "h2"})
			if tc.author != "" {
				d.setAuthor(t, p, tc.author)
			}
			fp := d.path("lib/F/" + tc.file)
			if !tc.gone {
				d.file(t, "lib/F/"+tc.file, 101) // the size of the parent's second file
			}
			frag := d.book(t, "frag", tc.fragTitle, fp, nil)
			d.organized(t, frag)
			size := max(tc.size, 101)
			require.NoError(t, d.s.CreateBookFile(&database.BookFile{BookID: frag, FilePath: fp, OriginalFilename: tc.file,
				FileSize: size, Duration: database.Secs(tc.dur), FileHash: "h2", Missing: tc.gone}))

			res := d.planFor(t, fragFixerID, "op-plan", nil)
			if tc.skip == "" {
				r := findParentRow(t, res, p)
				require.True(t, r.Applicable(), "%s: %s", r.Skipped, r.SkipReason)
				return
			}
			for _, r := range res.Rows {
				require.False(t, r.Applicable(), "%s would fold it away", r.RowID)
			}
			require.Equal(t, tc.skip, findRow(t, res, "not-a-fragment:"+frag).Skipped)
		})
	}
}

// A plan made before the length was known must not be applied once it is.
func TestFragmentFixer_WholeBookIsDecidedAgainAtApply(t *testing.T) {
	d := newDCFixture(t)
	p := d.copyBook(t, "P", "Blood Mage", "lib/P", dcRow{track: 1, dur: 600, hash: "h1"}, dcRow{track: 2, hash: "h2"})
	fp := d.file(t, "lib/F/02.mp3", 101)
	frag := d.book(t, "frag", "02", fp, nil)
	row := &database.BookFile{BookID: frag, FilePath: fp, OriginalFilename: "02.mp3", FileSize: 101, FileHash: "h2"}
	require.NoError(t, d.s.CreateBookFile(row))
	r := findParentRow(t, d.planFor(t, fragFixerID, "op-plan", nil), p)
	require.True(t, r.Applicable(), r.SkipReason)

	d.updateRow(t, frag, row.ID, func(b *database.BookFile) { b.Duration = database.Secs(9 * 3600) })
	require.Zero(t, d.applyFor(t, fragFixerID, "op-plan", "op-apply", []string{r.RowID}).Applied)
	require.True(t, d.live(t, "frag"))
}
