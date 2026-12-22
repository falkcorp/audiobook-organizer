// file: internal/plugins/maintenance/merge_same_path_other_files_test.go
// guid: ff3128a2-6cd1-4632-b31b-4598040b1994

package maintenance

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// One shared file is not one shared book: a loser that also owns files the
// primary lacks is left for review, in a dry run and an apply alike.
func TestMergeSamePath_LoserWithOtherFilesIsHeld(t *testing.T) {
	path := "/lib/Author/Book.m4b"
	for _, apply := range []bool{false, true} {
		store := &mergeFakeStore{
			books: []database.BookCore{
				{ID: "meta", FilePath: path, MetadataReviewStatus: new("matched")},
				{ID: "many", FilePath: path},
			},
			rows: map[string][]database.BookFile{
				"meta": {{ID: "r1", BookID: "meta", FilePath: path, FileHash: "H"}},
				"many": {
					{ID: "r2", BookID: "many", FilePath: path, FileHash: "H"},
					{ID: "r3", BookID: "many", FilePath: "/lib/Author/Book 2.m4b", FileHash: "H2"},
				},
			},
		}
		m := &recordingMerge{}
		plan, err := planMergeSamePathDupesVia(context.Background(), store, m.fn, mergeSamePathParams{Apply: apply},
			t6g5MergeEnv(context.Background(), apply, &fakeReporter{}))
		require.NoError(t, err)
		require.Empty(t, m.calls, "a record owning a file the primary lacks was merged away")
		require.Equal(t, 0, plan.Mergeable)
		require.Equal(t, 1, plan.DifferentFiles)
	}
}
