// file: internal/plugins/dedup/deps_books_effects_test.go
// version: 0.1.0
// guid: d1e6a3b8-2f47-4c90-8b15-7a0c9e4d5f23
// last-edited: 2026-11-28

package dedup

import (
	"path/filepath"
	"slices"
	"sort"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/writer"
	dedupengine "github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
)

// splitMergeChainCalls are the store calls MergeSplitBookClusterWithOptions makes
// that write (internal/dedup/split_book_merge.go): the undo pointer
// (RecordJournalPointerIn, an opchange row), the sources' files onto the keep
// (MoveBookFilesToBook, UpdateBookFile for the track order), the soft-delete and
// the keep's duration and title (ModifyBook), the external ids
// (ReassignExternalIDs), and the follow of listening state and sync ids
// (FollowAbsorbedJournaled, FollowFileMove: SetUserBookState, SetUserPosition,
// RecordSyncMerge). The row is what the SHARED table gives these, derived here
// from the shared rows rather than from booksKindRows, so a row retyped there
// does not agree with itself.
var splitMergeChainCalls = []string{
	"RecordOperationChange", "MoveBookFilesToBook", "UpdateBookFile", "ModifyBook",
	"ReassignExternalIDs", "SetUserBookState", "SetUserPosition", "RecordSyncMerge",
}

// The merge row is exactly the families the chain writes: no `authors` (FillEmpty
// is never set by the writer) and no `split_book_candidates` (the kind's own Delete
// call removes the candidate), and each family it does hold has a call above that
// writes it. M4 (sync_identity dropped) and a re-added authors are both a diff.
func TestBooksSplitMergeRow_IsExactlyTheFamiliesTheChainWrites(t *testing.T) {
	shared := writer.SharedRows()
	want := map[ops.Resource]bool{}
	for _, call := range splitMergeChainCalls {
		row, ok := shared[call]
		require.True(t, ok, "the shared table has no row for %s", call)
		for _, r := range row {
			want[r] = true
		}
	}
	rows, err := booksKindRows()
	require.NoError(t, err)
	var wantNames, gotNames []string
	for r := range want {
		wantNames = append(wantNames, string(r))
	}
	for _, r := range rows["MergeSplitBookClusterRechecked"] {
		gotNames = append(gotNames, string(r))
	}
	sort.Strings(wantNames)
	sort.Strings(gotNames)
	require.Equal(t, wantNames, gotNames)
	require.NotContains(t, gotNames, string(ops.ResAuthors))
	require.NotContains(t, gotNames, string(ops.ResSplitBookCandidates))
}

// authorFamilyKeys is every stored key under the authors resource: author:,
// author_* and book_authors:.
func authorFamilyKeys(t *testing.T, s *database.PebbleStore) []string {
	t.Helper()
	var keys []string
	for _, prefix := range []string{"author:", "author_", "book_authors:"} {
		end := []byte(prefix)
		end[len(end)-1]++
		iter, err := s.DB().NewIter(&pebble.IterOptions{LowerBound: []byte(prefix), UpperBound: end})
		require.NoError(t, err)
		for iter.First(); iter.Valid(); iter.Next() {
			keys = append(keys, string(slices.Clone(iter.Key())))
		}
		require.NoError(t, iter.Error())
		require.NoError(t, iter.Close())
	}
	sort.Strings(keys)
	return keys
}

// The store-side proof for the narrowed split-merge row and its kind: the real
// chain, with the options the builder's writer passes (OperationID only), over a
// keep with no credits and a source with one, writes no key in the authors family
// and leaves each book's credit list as it was.
func TestBooksSplitMerge_TheRealChainWritesNoAuthorsFamilyKey(t *testing.T) {
	s, err := database.NewPebbleStore(filepath.Join(t.TempDir(), "db"))
	require.NoError(t, err)
	s.WaitForWarmup()
	t.Cleanup(func() { _ = s.Close() })

	bruce, err := s.CreateAuthor("Bruce Wayne")
	require.NoError(t, err)
	mk := func(title, path string, track int) (bookID, fileID string) {
		b, err := s.CreateBook(&database.Book{Title: title, FilePath: path})
		require.NoError(t, err)
		f := &database.BookFile{BookID: b.ID, FilePath: path, Duration: database.Secs(300), FileSize: 1 << 20, TrackNumber: track, DiscNumber: 1}
		require.NoError(t, s.CreateBookFile(f))
		return b.ID, f.ID
	}
	keep, _ := mk("Year One 01", "/lib/Year One/01.mp3", 1)
	src, _ := mk("Year One 02", "/lib/Year One/02.mp3", 2)
	require.NoError(t, s.SetBookAuthors(src, []database.BookAuthor{{BookID: src, AuthorID: bruce.ID, Role: "author"}}))

	before := authorFamilyKeys(t, s)
	require.NotEmpty(t, before, "the fixture credits the source, so the family has keys to lose")
	keepCreditsBefore, err := s.GetBookAuthors(keep)
	require.NoError(t, err)

	res, err := dedupengine.MergeSplitBookClusterWithOptions(s, keep, []string{src}, "Year One",
		dedupengine.SplitMergeOptions{OperationID: "op"})
	require.NoError(t, err)
	require.Equal(t, 1, res.MergedSrcCount, "the merge ran")

	require.Equal(t, before, authorFamilyKeys(t, s), "the merge chain wrote an authors-family key")
	keepCreditsAfter, err := s.GetBookAuthors(keep)
	require.NoError(t, err)
	require.Equal(t, keepCreditsBefore, keepCreditsAfter, "the keep's credit list changed")
}
