// file: internal/plugins/maintenance/version_group_primary_broken_test.go
// guid: f9ea114f-a8bc-485a-ab21-9e7f16e2dd25

package maintenance

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

// A group with one main copy looks right, but the copy's files may be gone while
// a hidden one is whole.
func TestVGPrimaryFixer_ReplacesAMainCopyWhoseFilesAreGone(t *testing.T) {
	f := newVGRepairFixture(t)
	withRoot(t, f.root)
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	hour := 3600
	// copyOf makes a book of parts one-hour files; the first gone of them are
	// marked missing, or only deleted from the disk.
	copyOf := func(gid, id, state, primary string, parts, gone int, marked bool) {
		f.book(t, id, gid, state, primary, 0, true, now, func(b *database.Book) {
			sec := parts * hour
			b.Duration = &sec
		})
		for i := range parts {
			path := filepath.Join(f.root, "Author", id, fmt.Sprintf("%02d.mp3", i))
			if i >= gone {
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				require.NoError(t, os.WriteFile(path, []byte("mp3"), 0o644))
			}
			require.NoError(t, f.s.CreateBookFile(&database.BookFile{ID: fmt.Sprintf("bf-%s-%d", id, i), BookID: id,
				FilePath: path, TrackNumber: i + 1, Duration: &hour, Missing: marked && i < gone}))
		}
	}
	// main copy, hidden copy
	copyOf("most", "MOST1", "organized", "true", 10, 8, true)
	copyOf("most", "MOST2", "organized", "false", 10, 0, true)
	copyOf("all", "ALL1", "organized", "true", 10, 10, true)
	copyOf("all", "ALL2", "organized", "false", 10, 0, true)
	copyOf("disk", "DISK1", "organized", "true", 10, 9, false)
	copyOf("disk", "DISK2", "organized", "false", 10, 0, true)
	copyOf("fine", "FINE1", "organized", "true", 10, 0, true)
	copyOf("fine", "FINE2", "organized", "false", 10, 0, true)
	// Marked missing, but the files are there.
	copyOf("marks", "MARKS1", "organized", "true", 10, 8, true)
	copyOf("marks", "MARKS2", "organized", "false", 10, 0, true)
	for i := range 8 {
		require.NoError(t, os.WriteFile(filepath.Join(f.root, "Author", "MARKS1", fmt.Sprintf("%02d.mp3", i)), []byte("mp3"), 0o644))
	}
	// Both lost files, or the whole one is outside the library.
	copyOf("both", "BOTH1", "organized", "true", 10, 8, true)
	copyOf("both", "BOTH2", "organized", "false", 10, 8, true)
	copyOf("source", "SOURCE1", "organized", "true", 10, 8, true)
	copyOf("source", "SOURCE2", "organized_source", "false", 10, 0, true)
	// The lost files don't add up to the hidden copy: a person decides.
	copyOf("unsure", "UNSURE1", "organized", "true", 6, 3, true)
	copyOf("unsure", "UNSURE2", "organized", "false", 11, 0, true)
	_, err := f.s.ModifyBook("UNSURE1", func(b *database.Book) error {
		b.Description, b.Narrator = new("a description"), new("a narrator")
		return nil
	})
	require.NoError(t, err)

	fx := f.fixer(f.plugin(fakeDeps{store: f.s}))
	rows, err := fx.Plan(context.Background(), nil, &opIDReporter{id: "op-plan"})
	require.NoError(t, err)
	got := map[string]repairs.Row{}
	for _, r := range rows {
		got[r.RowID] = r
	}
	require.Len(t, got, 4, "fine, marks, both and source stay as they are: %v", got)
	for gid, winner := range map[string]string{"most": "MOST2", "all": "ALL2", "disk": "DISK2", "unsure": "UNSURE2"} {
		r := got[gid]
		require.Empty(t, r.Skipped, gid)
		require.Equal(t, winner, r.Proposed["primary"], gid)
		require.Equal(t, gid == "unsure", r.Risk == repairs.RiskReview, "%s: %s %v", gid, r.Reason, r.Evidence)
		require.Contains(t, r.Reason, winner[:len(winner)-1]+"1", gid)
		again, err := fx.Replan(context.Background(), nil, r, &opIDReporter{id: "op-replan"})
		require.NoError(t, err)
		require.Equal(t, r.Fingerprint, again.Fingerprint, gid)
	}
}
