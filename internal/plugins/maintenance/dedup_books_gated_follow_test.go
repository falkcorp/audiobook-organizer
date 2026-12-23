// file: internal/plugins/maintenance/dedup_books_gated_follow_test.go
// guid: 6bc4371b-397f-4c0d-aba9-2e1027a64042

package maintenance

import (
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/mediacore/tasks"
)

// TestDedupBooksLive_DupStateFollowsThroughTheGatedJobsStore runs the
// dedup-books kind live over its production deps (newJobsDeps: every write
// is gated by the run's declared rows, and the ones with no row are
// refused). A listened duplicate's position and its ABS item id reach the
// keeper and the duplicate is retired, which needs every write of the follow
// and of its journal to pass the gate: a refused one keeps the duplicate.
func TestDedupBooksLive_DupStateFollowsThroughTheGatedJobsStore(t *testing.T) {
	s := newRepairPebble(t)
	const shared = "/lib/Author/Book/book.m4b"
	keeper := previewCreateBook(t, s, &database.Book{Title: "Book", FilePath: shared})
	dup := previewCreateBook(t, s, &database.Book{Title: "Book", FilePath: shared})
	for _, id := range []string{keeper.ID, dup.ID} {
		f := &database.BookFile{BookID: id, FilePath: shared, FileSize: 400 << 20, Duration: database.Secs(8 * 3600)}
		require.NoError(t, s.CreateBookFile(f))
	}
	u, err := s.CreateUser("reader", "reader@example.com", "bcrypt", "x", []string{"user"}, "active")
	require.NoError(t, err)
	require.NoError(t, s.SetUserPosition(u.ID, dup.ID, "seg-1", 1234))
	dupSync, err := s.MintOrGetSyncID(dup.ID)
	require.NoError(t, err)

	f := previewFixture{st: s, def: previewJob(t, s, "dedup-books")}
	run, err := tryMaintenancePreviewDef(t, f, tasks.ModeLive, "")
	require.NoError(t, err, run.text)

	// Phase 2 keeps the first-created book, so the listened one is retired
	// and its state has to follow.
	retired, err := s.GetBookByID(dup.ID)
	require.NoError(t, err)
	require.True(t, retired.IsSoftDeleted(), "the duplicate is retired:\n%s", run.text)
	kept, err := s.GetBookByID(keeper.ID)
	require.NoError(t, err)
	require.False(t, kept.IsSoftDeleted())
	pos, err := s.ListUserPositionsForBook(u.ID, keeper.ID)
	require.NoError(t, err)
	require.Len(t, pos, 1, "the reader's position followed to the keeper:\n%s", run.text)
	require.InDelta(t, 1234, pos[0].PositionSeconds, 0.01)
	item, err := s.ResolveSyncItem(dupSync)
	require.NoError(t, err)
	require.Equal(t, keeper.ID, item.CurrentBookID, "the duplicate's ABS item id resolves to the keeper")
}
