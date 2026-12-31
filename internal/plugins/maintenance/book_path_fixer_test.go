// file: internal/plugins/maintenance/book_path_fixer_test.go
// guid: f9eb5f56-5d59-46c9-b8c2-034f4358e880

package maintenance

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/repairrun"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
)

func TestBookPathFixer(t *testing.T) {
	l := newBFSLibrary(t)
	f := newBookPathFixer(&Plugin{deps: fakeDeps{store: l.st}})
	at := func(path string) string { return filepath.Join(l.root, path) }
	write := func(path string) string {
		require.NoError(t, os.MkdirAll(filepath.Dir(at(path)), 0o755))
		require.NoError(t, os.WriteFile(at(path), []byte("audio"), 0o600))
		return at(path)
	}
	// add makes a book stored at path with a record of each file, in the order given.
	add := func(title, path string, files ...string) string {
		b, err := l.st.CreateBook(&database.Book{Title: title, FilePath: at(path), Format: "mp3"})
		require.NoError(t, err)
		for i, file := range files {
			sec := 600
			require.NoError(t, l.st.CreateBookFile(&database.BookFile{BookID: b.ID, FilePath: at(file), FileSize: bfsSize(i),
				TrackNumber: i + 1, Duration: &sec, Format: "mp3"}))
		}
		return b.ID
	}
	type w struct{ class, skipped, path, review string }
	want := map[string]w{}

	// Right as they are.
	write("Hush/Hush 01.mp3")
	write("Hush/Hush 02.mp3")
	add("Hush", "Hush", "Hush/Hush 01.mp3", "Hush/Hush 02.mp3")
	write("Ego.mp3")
	add("Ego", "Ego.mp3", "Ego.mp3")
	add("Nothing left", "Nowhere", "Nowhere/1.mp3")

	// Books stored at their author's folder.
	write("Author/One.mp3")
	write("Author/Two.mp3")
	write("Author/Three/1.mp3")
	write("Author/Three/2.mp3")
	one := add("One", "Author", "Author/One.mp3")
	two := add("Two", "Author", "Author/Two.mp3")
	three := add("Three", "Author", "Author/Three/1.mp3", "Author/Three/2.mp3")
	want[one] = w{class: bpClassShared, path: "Author/One.mp3"}
	want[two] = w{class: bpClassShared, path: "Author/Two.mp3"}
	want[three] = w{class: bpClassShared, path: "Author/Three"}

	// The path is gone.
	write("New/Robin 1.mp3")
	write("New/Robin 2.mp3")
	want[add("Robin", "Old", "New/Robin 1.mp3", "New/Robin 2.mp3")] = w{class: bpClassGone, path: "New"}
	write("Part/1.mp3")
	want[add("Part", "Old part", "Part/1.mp3", "Part/2.mp3")] = w{class: bpClassGone, path: "Part", review: "not on disk"}
	write("CD A/1.mp3")
	write("Else/Where/2.mp3")
	write("stranger.mp3")
	add("Stranger", "stranger.mp3", "stranger.mp3")
	want[add("Scattered", "Old scattered", "CD A/1.mp3", "Else/Where/2.mp3")] = w{class: bpClassGone, path: "CD A", review: "several folders"}

	// The folder is there and the files are not in it.
	require.NoError(t, os.MkdirAll(at("Empty"), 0o755))
	write("Moved/Bane.mp3")
	want[add("Bane", "Empty", "Moved/Bane.mp3")] = w{class: bpClassElsewhere, path: "Moved/Bane.mp3"}
	write("Full/Joker.mp3")
	write("Downloads/Joker.mp3")
	want[add("Joker", "Full", "Downloads/Joker.mp3")] = w{class: bpClassElsewhere, path: "Downloads/Joker.mp3", review: "no record of"}

	// The path is another file, or the right path is another book's.
	write("Library.mp3")
	write("Copy.mp3")
	want[add("Two copies", "Library.mp3", "Copy.mp3")] = w{skipped: bpSkipFile}
	want[add("Ego again", "Old ego", "Ego.mp3")] = w{class: bpClassGone, skipped: bpSkipTaken}

	// Another book has a record of the file too.
	write("Both/Ivy 1.mp3")
	write("Both/Ivy 2.mp3")
	add("Ivy", "Both", "Both/Ivy 1.mp3", "Both/Ivy 2.mp3")
	want[add("Ivy 2", "Old ivy", "Both/Ivy 2.mp3")] = w{class: bpClassGone, path: "Both/Ivy 2.mp3", review: "another book has a record"}

	res, rows := func() (*repairs.PlanResult, map[string]repairs.Row) {
		res, err := repairrun.Plan(context.Background(), f, nil, repairrun.Deps{Guard: l.st})
		require.NoError(t, err)
		rows := map[string]repairs.Row{}
		for _, r := range res.Rows {
			rows[r.RowID] = r
		}
		return res, rows
	}()
	var low []string
	for id, tc := range want {
		r, ok := rows[id]
		require.True(t, ok, "not listed: %+v", tc)
		require.Equal(t, tc.skipped, r.Skipped, "%s: %s", r.Title, r.SkipReason)
		require.Equal(t, tc.class, r.Class, r.Title)
		if tc.skipped != "" {
			continue
		}
		require.Equal(t, at(tc.path), r.Proposed["file_path"], r.Title)
		if tc.review == "" {
			require.Equal(t, repairs.RiskLow, r.Risk, "%s: %v", r.Title, r.Evidence)
			low = append(low, id)
			continue
		}
		require.Equal(t, repairs.RiskReview, r.Risk, r.Title)
		require.Contains(t, r.Reason, tc.review)
	}
	require.Len(t, rows, len(want), "a book that is right was listed")

	const opID = "op-bp"
	writer := repairs.NewWriter(l.st, l.st, f.ID(), "bulk_update", "repairs-").WithJournal(l.st, l.st, opID)
	out, err := repairrun.Apply(context.Background(), f, res, "plan-1", low, repairrun.Deps{Guard: l.st, Writer: writer, OpID: opID})
	require.NoError(t, err)
	// The last of the three at the author's folder leaves it too.
	for _, id := range low {
		b, err := l.st.GetBookByID(id)
		require.NoError(t, err)
		require.Equal(t, at(want[id].path), b.FilePath, "%s: %v", b.Title, out.ByOutcome)
	}
	changes, err := l.st.GetOperationChanges(opID)
	require.NoError(t, err)
	require.Len(t, changes, len(low))
	for _, c := range changes {
		require.Equal(t, undo.ChangeTypeBookPathUpdate, c.ChangeType)
	}
}
