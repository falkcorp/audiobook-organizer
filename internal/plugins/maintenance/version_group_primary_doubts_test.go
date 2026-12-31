// file: internal/plugins/maintenance/version_group_primary_doubts_test.go
// guid: ca6f26c5-ed8b-4342-a213-8e0f1b4db902

package maintenance

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

// A group with no primary adds a book to the library: only one that is whole and
// not there yet is low risk.
func TestVGPrimaryFixer_DoubtsAboutABookItWouldShow(t *testing.T) {
	f := newVGRepairFixture(t)
	withRoot(t, f.root)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	pell, err := f.s.CreateAuthor("Rowan Pell")
	require.NoError(t, err)
	both, err := f.s.CreateAuthor("Ada Marsh, Rowan Pell")
	require.NoError(t, err)
	nobody, err := f.s.CreateAuthor("Unknown Author")
	require.NoError(t, err)
	book := func(id, primary, title string, minutes, provider, author int) {
		f.book(t, id, "vg-"+id, "organized", primary, 10, false, now, func(b *database.Book) {
			b.Title, b.AuthorID = title, &author
			sec := minutes * 60
			b.Duration = &sec
			if provider > 0 {
				b.AudibleRuntimeMin = &provider
			}
		})
	}
	book("SEEN1", "true", "The Harbour (Unabridged)", 700, 0, both.ID)
	book("SEEN2", "true", "Morning Star: Lantern Files, Book 4", 600, 0, pell.ID)
	book("SEEN3", "true", "Ember 1", 500, 0, pell.ID)
	// Listed under another author and title, and a merged book that is still listed.
	set := func(id string, change func(*database.Book)) {
		_, err := f.s.ModifyBook(id, func(b *database.Book) error { change(b); return nil })
		require.NoError(t, err)
	}
	asin, lower := "B0TESTASIN", "b0testasin "
	book("SEEN4", "true", "Chapter 1", 400, 0, nobody.ID)
	set("SEEN4", func(b *database.Book) { b.ASIN = &asin })
	book("SEEN5", "true", "Spring Tide", 100, 0, pell.ID)
	survivor := "SEEN1"
	set("SEEN5", func(b *database.Book) { b.MergedIntoBookID = &survivor })
	book("ASIN", "false", "The Sins", 450, 450, pell.ID)
	set("ASIN", func(b *database.Book) { b.ASIN = &lower })
	book("MERGED", "false", "Spring Tide", 300, 300, pell.ID)
	want := map[string]string{
		"ASIN": "has the same ASIN", "MERGED": "has the same title",
		"WHOLE": "", "OTHER": "", "SAME": "has the same title", "HELD": "has a matching title and the same length",
		"HALF": "has a matching title and is twice as long", "SHORT": "the provider says 600", "PLAIN": "no provider's length",
		"TWIN1": "another group would show", "TWIN2": "another group would show", "NOBODY": "no author", "CUT": "cut off",
	}
	book("WHOLE", "false", "Low Tide", 600, 605, pell.ID)
	book("OTHER", "false", "Ember 2", 500, 500, pell.ID)
	book("SAME", "false", "Harbour", 300, 300, pell.ID)
	book("HELD", "false", "Morning Star", 602, 602, pell.ID)
	book("HALF", "false", "Lantern Files 4", 290, 290, pell.ID)
	book("SHORT", "false", "High Tide", 200, 600, pell.ID)
	book("PLAIN", "false", "Opening Moves", 1, 0, pell.ID)
	book("TWIN1", "false", "Dusk", 400, 400, pell.ID)
	book("TWIN2", "false", "Dusk", 400, 400, pell.ID)
	book("NOBODY", "false", "Ash", 400, 400, nobody.ID)
	book("CUT", "false", "Night Falls (Lantern", 400, 400, pell.ID)

	rows, err := f.fixer(f.plugin(fakeDeps{store: f.s})).Plan(context.Background(), nil, &opIDReporter{id: "op-plan"})
	require.NoError(t, err)
	got := map[string]repairs.Row{}
	for _, r := range rows {
		got[r.RowID] = r
	}
	for id, why := range want {
		r, ok := got["vg-"+id]
		require.True(t, ok && r.Applicable(), "%s: %+v", id, r)
		if why == "" {
			require.Equal(t, repairs.RiskLow, r.Risk, "%s: %v", id, r.Evidence)
			continue
		}
		require.Equal(t, repairs.RiskReview, r.Risk, id)
		require.Contains(t, r.Reason, "check first", id)
		require.Regexp(t, why, r.Evidence, id)
	}
}

// A new main copy that looks worse than the one it replaces is for review.
func TestVGPrimaryFixer_DoubtsAboutASwap(t *testing.T) {
	f := newVGRepairFixture(t)
	withRoot(t, f.root)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	copyOf := func(id, gid string, chapters, minutes, provider int, asin string) {
		f.book(t, id, gid, "organized", "true", chapters, false, now, func(b *database.Book) {
			sec := minutes * 60
			b.Title, b.Duration = "Low Tide", &sec
			if provider > 0 {
				b.AudibleRuntimeMin = &provider
			}
			if asin != "" {
				b.ASIN = &asin
			}
		})
	}
	for gid, tc := range map[string]struct {
		length, provider, oldLength, oldProvider int
		asin, oldASIN                            string
		want                                     string
	}{
		"fine":              {600, 602, 600, 602, "B0TESTAAA1", "B0TESTAAA1", ""},
		"fine, no provider": {600, 0, 610, 0, "", "", ""},
		"twice":             {1200, 0, 600, 600, "B0TESTAAA2", "B0TESTAAA2", "the provider says 600"},
		"a part":            {72, 0, 650, 0, "", "", "the present one"},
		"no details":        {600, 0, 600, 0, "", "B0TESTAAA3", "has no ASIN"},
	} {
		t.Run(gid, func(t *testing.T) {
			copyOf("NEW-"+gid, gid, 10, tc.length, tc.provider, tc.asin)
			copyOf("OLD-"+gid, gid, 1, tc.oldLength, tc.oldProvider, tc.oldASIN)
			raw, err := json.Marshal(vgFixerParams{GroupIDs: []string{gid}})
			require.NoError(t, err)
			rows, err := f.fixer(f.plugin(fakeDeps{store: f.s})).Plan(context.Background(), raw, &opIDReporter{id: "op-plan"})
			require.NoError(t, err)
			require.Len(t, rows, 1)
			require.Equal(t, "NEW-"+gid, rows[0].Proposed["primary"])
			if tc.want == "" {
				require.NotContains(t, rows[0].Reason, "check first", rows[0].Evidence)
				return
			}
			require.Equal(t, repairs.RiskReview, rows[0].Risk)
			require.Contains(t, rows[0].Reason, tc.want)
		})
	}
}

// A record can be marked missing while its file is on the disk, where a player
// finds it.
func TestVGPrimaryFixer_DoubtsAboutASwapGoByTheDisk(t *testing.T) {
	f := newVGRepairFixture(t)
	withRoot(t, f.root)
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	sec, asin := 600*60, "B0TESTAAA4"
	mark := func(id string) {
		files, err := f.s.GetBookFiles(id)
		require.NoError(t, err)
		files[0].Missing = true
		require.NoError(t, f.s.UpdateBookFile(files[0].ID, &files[0]))
	}
	for _, gid := range []string{"twice", "asin"} {
		for i, id := range []string{"NEW-" + gid, "OLD-" + gid} {
			f.book(t, id, gid, "organized", "true", 10-9*i, false, now, func(b *database.Book) {
				b.Title, b.Duration = "Low Tide", &sec
				if gid == "asin" && i == 1 {
					b.ASIN = &asin
				}
			})
		}
	}
	mark("OLD-asin")
	path := filepath.Join(f.root, "Author", "NEW-twice", "second.m4b")
	require.NoError(t, os.WriteFile(path, []byte("m4b"), 0o644))
	files, err := f.s.GetBookFiles("NEW-twice")
	require.NoError(t, err)
	files[0].Duration = &sec
	require.NoError(t, f.s.UpdateBookFile(files[0].ID, &files[0]))
	require.NoError(t, f.s.CreateBookFile(&database.BookFile{ID: "bf-second", BookID: "NEW-twice", FilePath: path, Duration: &sec, Missing: true}))
	_, err = f.s.ModifyBook("NEW-twice", func(b *database.Book) error { b.Duration = &sec; return nil })
	require.NoError(t, err)

	rows, err := f.fixer(f.plugin(fakeDeps{store: f.s})).Plan(context.Background(), nil, &opIDReporter{id: "op-plan"})
	require.NoError(t, err)
	require.Len(t, rows, 2)
	for _, r := range rows {
		require.Equal(t, "NEW-"+r.RowID, r.Proposed["primary"])
		require.Equal(t, repairs.RiskReview, r.Risk, r.RowID)
		require.Contains(t, r.Reason, map[string]string{"twice": "it may play twice", "asin": "has no ASIN"}[r.RowID])
	}
}
