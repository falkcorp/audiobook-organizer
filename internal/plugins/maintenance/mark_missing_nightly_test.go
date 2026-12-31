// file: internal/plugins/maintenance/mark_missing_nightly_test.go
// guid: 9afa14be-b285-49bf-bea8-f5b33e126a38

package maintenance

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// More newly missing files than refuseAbove is a disk that is not connected:
// the nightly run writes nothing and fails. At the limit it writes.
func TestMarkMissing_RefuseAbove(t *testing.T) {
	for _, tc := range []struct {
		name  string
		limit int
		live  bool
		fails bool
	}{
		{"over the limit", 2, true, true},
		{"at the limit", 3, true, false},
		{"no limit", 0, true, false},
		{"a preview only reports", 2, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			store := &markFakeStore{full: map[string][]database.BookFile{}}
			for i := range 3 {
				f := database.BookFile{ID: fmt.Sprintf("f%d", i), BookID: fmt.Sprintf("b%d", i), FilePath: filepath.Join(dir, fmt.Sprintf("gone%d.mp3", i))}
				store.cores = append(store.cores, database.BookFileCore{ID: f.ID, BookID: f.BookID, FilePath: f.FilePath})
				store.full[f.BookID] = []database.BookFile{f}
			}
			params := markMissingParams{Apply: tc.live, RefuseAbove: tc.limit}
			plan, err := planMarkMissingFilesVia(context.Background(), store, store, params, t6g5MarkEnv(context.Background(), tc.live, nil, &fakeReporter{}))
			require.Equal(t, 3, plan.WouldMarkMissing)
			switch {
			case tc.fails:
				require.ErrorContains(t, err, "nothing written")
				require.Empty(t, store.updates)
			case tc.live:
				require.NoError(t, err)
				require.Len(t, store.updates, 3)
			default:
				require.NoError(t, err)
				require.Empty(t, store.updates)
			}
		})
	}
}

// An apply over an empty library root (the share is not mounted) marks nothing.
func TestMarkMissing_RefusesAnUnmountedRoot(t *testing.T) {
	s := newRepairPebble(t)
	root := t.TempDir()
	const book = "01BATMAN00000000000000MM03"
	_, err := s.CreateBook(&database.Book{ID: book, Title: "Hush", FilePath: root})
	require.NoError(t, err)
	require.NoError(t, s.CreateBookFile(&database.BookFile{ID: "01ROWMM0000000000000000003", BookID: book, FilePath: filepath.Join(root, "gone.mp3")}))

	err = New(fakeDeps{store: s, root: root}).markMissingFilesDef().Run(context.Background(), []byte(`{"apply":true}`), &resultReporter{})
	require.ErrorContains(t, err, "refusing to write")
	files, err := s.GetBookFiles(book)
	require.NoError(t, err)
	require.False(t, files[0].Missing)
}
