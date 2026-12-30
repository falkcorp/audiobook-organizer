// file: internal/audiobooks/restore_files_test.go
// guid: 45db0a57-e3dc-4738-9e05-1f74a410c457

package audiobooks

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

type restoreTree struct {
	t    *testing.T
	root string
}

// newRestoreTree writes files named by their paths, each holding its text.
func newRestoreTree(t *testing.T, files map[string]string) restoreTree {
	tree := restoreTree{t, t.TempDir()}
	for path, text := range files {
		require.NoError(t, os.MkdirAll(filepath.Dir(tree.at(path)), 0o755))
		require.NoError(t, os.WriteFile(tree.at(path), []byte(text), 0o644))
	}
	return tree
}

func (r restoreTree) at(path string) string {
	if path == "" {
		return ""
	}
	return filepath.Join(r.root, path)
}

func (r restoreTree) change(old, now string) database.ChangedPath {
	return database.ChangedPath{BookID: "bruce", FileID: old, Old: r.at(old), New: r.at(now)}
}

func (r restoreTree) files() map[string]string {
	out := map[string]string{}
	require.NoError(r.t, filepath.WalkDir(r.root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		text, err := os.ReadFile(path)
		out[strings.TrimPrefix(path, r.root+"/")] = string(text)
		return err
	}))
	return out
}

func TestRestoreFiles(t *testing.T) {
	for _, tc := range []struct {
		name          string
		before, after map[string]string
		changes       [][2]string
		held          bool
		sizes         []int64
		moves, copies int
		missing       []string
	}{
		{
			name:    "a renamed book goes back with its cover, and its folder is gone",
			before:  map[string]string{"new/1.mp3": "one", "new/2.mp3": "two", "new/cover.jpg": "bat"},
			changes: [][2]string{{"old/1.mp3", "new/1.mp3"}, {"old/2.mp3", "new/2.mp3"}},
			after:   map[string]string{"old/1.mp3": "one", "old/2.mp3": "two", "old/cover.jpg": "bat"}, moves: 2,
		},
		{
			name:    "a cover stays with audio that stays",
			before:  map[string]string{"new/1.mp3": "one", "new/9.mp3": "other", "new/cover.jpg": "bat"},
			changes: [][2]string{{"old/1.mp3", "new/1.mp3"}},
			after:   map[string]string{"old/1.mp3": "one", "new/9.mp3": "other", "new/cover.jpg": "bat"}, moves: 1,
		},
		{
			name:    "two files that swapped names",
			before:  map[string]string{"d/a.mp3": "B", "d/b.mp3": "A"},
			changes: [][2]string{{"d/a.mp3", "d/b.mp3"}, {"d/b.mp3", "d/a.mp3"}},
			after:   map[string]string{"d/a.mp3": "A", "d/b.mp3": "B"}, moves: 2,
		},
		{
			name:    "a swap an earlier attempt finished is left alone",
			before:  map[string]string{"d/a.mp3": "A", "d/b.mp3": "BB"},
			changes: [][2]string{{"d/a.mp3", "d/b.mp3"}, {"d/b.mp3", "d/a.mp3"}}, sizes: []int64{1, 2},
			after: map[string]string{"d/a.mp3": "A", "d/b.mp3": "BB"},
		},
		{
			name:    "renumbered chapters",
			before:  map[string]string{"d/2.mp3": "one", "d/3.mp3": "two"},
			changes: [][2]string{{"d/1.mp3", "d/2.mp3"}, {"d/2.mp3", "d/3.mp3"}},
			after:   map[string]string{"d/1.mp3": "one", "d/2.mp3": "two"}, moves: 2,
		},
		{
			name:    "an interrupted attempt is finished",
			before:  map[string]string{"d/a.mp3": "B", "d/a.mp3.restore-tmp": "A"},
			changes: [][2]string{{"d/a.mp3", "d/b.mp3"}, {"d/b.mp3", "d/a.mp3"}},
			after:   map[string]string{"d/a.mp3": "A", "d/b.mp3": "B"}, moves: 2,
		},
		{
			name:    "a copied import keeps both files",
			before:  map[string]string{"in/1.mp3": "one", "lib/1.mp3": "one"},
			changes: [][2]string{{"in/1.mp3", "lib/1.mp3"}},
			after:   map[string]string{"in/1.mp3": "one", "lib/1.mp3": "one"}, copies: 1,
		},
		{
			name:    "a later copy steps aside for the file it replaced",
			before:  map[string]string{"in/1.mp3": "copy", "lib/1.mp3": "copy", "lib/old.mp3": "one"},
			changes: [][2]string{{"lib/1.mp3", "lib/old.mp3"}, {"in/1.mp3", "lib/1.mp3"}},
			after:   map[string]string{"in/1.mp3": "copy", "lib/1.mp3": "one", "lib/1.mp3.before-restore": "copy"}, moves: 2, copies: 1,
		},
		{
			name:    "deleted and lost files",
			before:  map[string]string{"d/kept.mp3": "kept"},
			changes: [][2]string{{"d/kept.mp3", ""}, {"d/gone.mp3", ""}, {"d/lost.mp3", "e/lost.mp3"}},
			after:   map[string]string{"d/kept.mp3": "kept"}, missing: []string{"d/gone.mp3", "d/lost.mp3"},
		},
		{
			name:    "a file another book had all along is not taken",
			before:  map[string]string{"d/theirs.mp3": "theirs"},
			changes: [][2]string{{"d/mine.mp3", "d/theirs.mp3"}}, held: true,
			after: map[string]string{"d/theirs.mp3": "theirs"}, missing: []string{"d/mine.mp3"},
		},
		{
			name:    "a file two records name moves once",
			before:  map[string]string{"new/1.mp3": "one"},
			changes: [][2]string{{"old/1.mp3", "new/1.mp3"}, {"old/1.mp3", "new/1.mp3"}},
			after:   map[string]string{"old/1.mp3": "one"}, moves: 1,
		},
		{
			name:    "a book known only by its folder",
			before:  map[string]string{"new/book/1.mp3": "one"},
			changes: [][2]string{{"old/book", "new/book"}},
			after:   map[string]string{"old/book/1.mp3": "one"}, moves: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			tree := newRestoreTree(t, tc.before)
			var changes []database.ChangedPath
			for i, c := range tc.changes {
				change := tree.change(c[0], c[1])
				change.NewHeld = tc.held
				if tc.sizes != nil {
					change.OldSize = tc.sizes[i]
				}
				changes = append(changes, change)
			}
			plan, err := PlanRestoreFiles(ctx, changes)
			require.NoError(t, err)
			require.Len(t, plan.Moves, tc.moves)
			require.Equal(t, tc.copies, plan.CopiesLeft)
			var missing []string
			for _, c := range plan.Missing {
				missing = append(missing, c.FileID)
			}
			require.Equal(t, tc.missing, missing)
			require.Equal(t, tc.before, tree.files(), "planning touches nothing")

			undo, err := plan.Run(ctx)
			require.NoError(t, err)
			require.Equal(t, tc.after, tree.files())
			if tc.moves > 0 {
				again, err := PlanRestoreFiles(ctx, changes)
				require.NoError(t, err)
				if tc.name != "two files that swapped names" && tc.name != "an interrupted attempt is finished" {
					require.Empty(t, again.Moves, "a second attempt has nothing to do")
				}
			}
			require.NoError(t, undo())
			if _, interrupted := tc.before["d/a.mp3.restore-tmp"]; !interrupted {
				require.Equal(t, tc.before, tree.files())
			}
		})
	}
}

// One file that cannot move takes the others back with it.
func TestRestoreFiles_AllOrNone(t *testing.T) {
	before := map[string]string{"new/1.mp3": "one", "new/2.mp3": "two", "new/cover.jpg": "bat"}
	tree := newRestoreTree(t, before)
	plan, err := PlanRestoreFiles(context.Background(), []database.ChangedPath{
		tree.change("old/1.mp3", "new/1.mp3"), tree.change("old/2.mp3", "new/2.mp3"),
	})
	require.NoError(t, err)
	// A file lands on one destination between the plan and the run.
	require.NoError(t, os.MkdirAll(tree.at("old"), 0o755))
	require.NoError(t, os.WriteFile(tree.at("old/2.mp3"), []byte("late"), 0o644))
	before["old/2.mp3"] = "late"
	_, err = plan.Run(context.Background())
	require.ErrorIs(t, err, fs.ErrExist)
	require.Equal(t, before, tree.files())
}
