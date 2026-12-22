// file: internal/merge/combine_unrecorded_audio_test.go
// guid: 3173c597-111b-4283-9ee0-c50f2eb8f33e

package merge

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// A combine moves the absorbed book's file rows and clears its path. When those
// rows name old paths and the audio sits at the book's own path, on no row, that
// loses the audio: the combine refuses before it writes anything.
func TestCombineBooks_AbsorbedBookWithUnrecordedAudioIsRefused(t *testing.T) {
	store := setupTestStore(t)
	dir := t.TempDir()
	real := filepath.Join(dir, "real.m4b")
	require.NoError(t, os.WriteFile(real, []byte("audio"), 0o644))
	for id, p := range map[string]string{"KEEP": filepath.Join(dir, "k.m4b"), "LOST": real} {
		_, err := store.CreateBook(&database.Book{ID: id, Title: id, FilePath: p})
		require.NoError(t, err)
	}
	require.NoError(t, store.CreateBookFile(&database.BookFile{BookID: "KEEP", FilePath: filepath.Join(dir, "k.m4b")}))
	require.NoError(t, store.CreateBookFile(&database.BookFile{BookID: "LOST", FilePath: filepath.Join(dir, "old.m4b")}))
	ms := NewService(store)

	require.True(t, IsRefusal(ms.PreflightCombine("KEEP", []string{"LOST"})), "the request must be declined up front")
	_, err := ms.CombineBooks([]string{"KEEP", "LOST"}, "KEEP", nil)
	require.True(t, IsRefusal(err), "err = %v, want a refusal", err)
	b, gerr := store.GetBookByID("LOST")
	require.NoError(t, gerr)
	assert.False(t, b.IsSoftDeleted())
	js, jerr := ms.ListCombineJournals(0)
	require.NoError(t, jerr)
	assert.Empty(t, js)
}
