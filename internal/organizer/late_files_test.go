// file: internal/organizer/late_files_test.go
// guid: de82f3f7-627b-4fa3-b2f1-be5e217f0648

package organizer

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// A file left out of the library copy long ago, for a reason nobody recorded,
// is not added by a scan that happens to run now.
func TestLateRows_OnlyRecentFiles(t *testing.T) {
	now := time.Now()
	got := lateRows([]database.BookFile{
		{ID: "new", FilePath: "/import/3.mp3", CreatedAt: now.Add(-time.Hour)},
		{ID: "old", FilePath: "/import/1.mp3", CreatedAt: now.Add(-30 * 24 * time.Hour)},
		{ID: "gone", FilePath: "/import/2.mp3", CreatedAt: now, Missing: true},
		{ID: "undated", FilePath: "/import/4.mp3"},
	})
	require.Len(t, got, 1)
	require.Equal(t, "new", got[0].ID)
}
