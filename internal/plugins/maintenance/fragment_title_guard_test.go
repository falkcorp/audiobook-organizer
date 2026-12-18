// file: internal/plugins/maintenance/fragment_title_guard_test.go
// guid: 1b7a7fe1-42e7-4490-88cc-2243226e753f

package maintenance

import (
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

func TestFragmentFixer_TitleGuard(t *testing.T) {
	cases := []struct {
		name, parentTitle, fragTitle string
		held                         bool
	}{
		{"preserve a previous hold", "Piranesi", "Adventure", true},
		{"subtitle only", "Echoes of the System: A LitRPG Adventure", "Throne of the Ancients (A LitRPG Adventure)", true},
		{"bracketed series", "Echoes [Shadow Lands]", "Throne [Shadow Lands]", true},
		{"marketing words", "Echoes Gamelit Novel", "Throne Gamelit Novel", true},
		{"another work's file in a wrong parent", "2021", "Project Hail Mary", true},
		{"wrong parent sharing only a stop word", "The Dragons of Dorcastle", "The Pirates of Pacta Servanda", true},
		{"same work, chapter-styled title", "Anansi Boys", "AB-1_02 - Anansi Boys", false},
		{"chapter-only title names no work", "Anansi Boys", "02", false},
		{"placeholder title names no work", "Anansi Boys", "read by narrator", false},
		{"boilerplate title names no work", "Anansi Boys", "Opening Credits", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := newDCFixture(t)
			p := d.copyBook(t, "P", tc.parentTitle, "lib/P", dcRow{track: 1, dur: 600, hash: "h1"}, dcRow{track: 2, dur: 600, hash: "h2"})
			fp := d.file(t, "lib/F/02.mp3", 777)
			frag := d.book(t, "frag", tc.fragTitle, fp, nil)
			require.NoError(t, d.s.CreateBookFile(&database.BookFile{BookID: frag, FilePath: fp, OriginalFilename: "02.mp3", FileSize: 777, Duration: database.Secs(600), FileHash: "h2"}))
			res := d.planFor(t, fragFixerID, "op-plan", nil)
			if tc.held {
				r := findRow(t, res, "title-mismatch:"+frag)
				require.Equal(t, fragSkipTitleMismatch, r.Skipped)
				require.False(t, r.Applicable())
				require.Contains(t, r.SkipReason, "share no word")
				return
			}
			for _, r := range res.Rows {
				require.NotEqual(t, fragSkipTitleMismatch, r.Skipped, "%s: %s", r.RowID, r.SkipReason)
			}
			r := findParentRow(t, res, p)
			require.True(t, r.Applicable(), r.SkipReason)
		})
	}
}

func TestFragmentFixer_TitleGuardIsDecidedAgainAtApply(t *testing.T) {
	d := newDCFixture(t)
	p := d.copyBook(t, "P", "Anansi Boys", "lib/P", dcRow{track: 1, dur: 600, hash: "h1"}, dcRow{track: 2, dur: 600, hash: "h2"})
	fp := d.file(t, "lib/F/02.mp3", 777)
	frag := d.book(t, "frag", "AB-1_02 - Anansi Boys", fp, nil)
	require.NoError(t, d.s.CreateBookFile(&database.BookFile{BookID: frag, FilePath: fp, OriginalFilename: "02.mp3", FileSize: 777, Duration: database.Secs(600), FileHash: "h2"}))
	r := findParentRow(t, d.planFor(t, fragFixerID, "op-plan", nil), p)
	require.True(t, r.Applicable(), r.SkipReason)
	_, err := d.s.ModifyBook(p, func(b *database.Book) error { b.Title = "2021"; return nil })
	require.NoError(t, err)
	require.Zero(t, d.applyFor(t, fragFixerID, "op-plan", "op-apply", []string{r.RowID}).Applied)
	require.True(t, d.live(t, "frag"))
}

func TestFragmentFixer_TitleGuardEvidence(t *testing.T) {
	a, b := 1, 2
	lib := &fragLibrary{books: map[string]fragBook{"p": {Title: "Piranesi", AuthorID: &a}}, authors: map[int]string{a: "Susanna Clarke", b: "Neil Gaiman"}}
	for _, tc := range []struct {
		name, album, path string
		author            *int
		held              bool
	}{
		{"conflicting album", "Jonathan Strange & Mr Norrell", "", nil, true},
		{"matching album", "Piranesi", "", nil, false},
		{"import folder", "", "/Jonathan Strange & Mr Norrell/02.mp3", nil, true},
		{"storage folder", "", "/Audio Books/02.mp3", nil, false},
		{"different author", "", "", &b, true},
		{"same author", "", "", &a, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &fragCandidate{Book: fragBook{Title: "read by narrator", AuthorID: tc.author}, File: fragFile{Album: tc.album}, ImportPath: tc.path}
			require.Equal(t, tc.held, fragTitleMismatch(lib, c, "p") != "")
		})
	}
}
