// file: internal/scanner/whole_book_groups_test.go
// guid: a7ae1709-6d5a-4616-a8db-4f51c4c3a176

package scanner

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// deathCultivatorFolder writes the 2026-12-20 prod shape: three numbered
// nine-hour novels with one album tag, which the multi-file detector groups.
func deathCultivatorFolder(t *testing.T, size int64) []string {
	t.Helper()
	dir := t.TempDir()
	names := []string{"Death Cultivator - 01.mp3", "Death Cultivator - 02.mp3", "Death Cultivator - 03.mp3"}
	files := writeDirFixture(t, dir, names, "Death Cultivator - Eden Hudson", func(int) bool { return true })
	// Distinct sizes and lengths, as three different novels have: equal ones
	// would read as copies of one book.
	durations := map[string]int{}
	for i, f := range files {
		require.NoError(t, os.Truncate(f, size+int64(i)<<20))
		durations[f] = 9*3600 - i*600
	}
	stubChapterDurations(t, 9*3600, durations)
	prev := quickReadTitleAlbum
	t.Cleanup(func() { quickReadTitleAlbum = prev })
	quickReadTitleAlbum = func(p string) (string, string) {
		base := filepath.Base(p)
		return "Death Cultivator " + base[len("Death Cultivator - 0"):len("Death Cultivator - 0")+1], "Death Cultivator - Eden Hudson"
	}
	return files
}

func TestGroupFilesIntoBooks_WholeBooksSplitPerFile(t *testing.T) {
	files := deathCultivatorFolder(t, 300<<20)
	store, cleanup := setupPebbleStore(t)
	defer cleanup()
	store.WaitForWarmup() // an ownership lookup mid-warmup fails closed and keeps the group
	useScannerStore(t, store)

	books := groupFilesIntoBooks(context.Background(), files)

	require.Len(t, books, 3, "three whole novels must be three books")
	for _, b := range books {
		require.Empty(t, b.SegmentFiles)
		require.Empty(t, b.directoryFiles)
	}
}

func TestGroupFilesIntoBooks_WholeBooksGuardOff(t *testing.T) {
	files := deathCultivatorFolder(t, 300<<20)
	store, cleanup := setupPebbleStore(t)
	defer cleanup()
	store.WaitForWarmup() // an ownership lookup mid-warmup fails closed and keeps the group
	useScannerStore(t, store)
	disabledGroupingRules.Store(uint32(ruleWholeBooksGuard))
	t.Cleanup(func() { disabledGroupingRules.Store(0) })

	books := groupFilesIntoBooks(context.Background(), files)

	require.Len(t, books, 1, "the guard is what splits the shelf")
}

func TestGroupFilesIntoBooks_WholeBooksKeptWithoutAStore(t *testing.T) {
	files := deathCultivatorFolder(t, 300<<20)
	SetStore(nil)

	books := groupFilesIntoBooks(context.Background(), files)

	require.Len(t, books, 1, "ownership cannot be checked, so the group stands")
}

func TestGroupFilesIntoBooks_SmallFilesAreNotProbed(t *testing.T) {
	files := deathCultivatorFolder(t, 1<<20)
	store, cleanup := setupPebbleStore(t)
	defer cleanup()
	store.WaitForWarmup() // an ownership lookup mid-warmup fails closed and keeps the group
	useScannerStore(t, store)
	probes := 0
	chapterFileDurationSec = func(string) int { probes++; return 9 * 3600 }

	books := groupFilesIntoBooks(context.Background(), files)

	require.Len(t, books, 1)
	require.Zero(t, probes, "files too small to be books were probed")
}

// An existing book that owns the files is not split by a rescan: that is the
// reviewed split repair's job, with an undo.
func TestGroupFilesIntoBooks_OwnedWholeBooksAreLeftAlone(t *testing.T) {
	files := deathCultivatorFolder(t, 300<<20)
	store, cleanup := setupPebbleStore(t)
	defer cleanup()
	store.WaitForWarmup()
	useScannerStore(t, store)
	owner, err := store.CreateBook(&database.Book{Title: "Death Cultivator 1", FilePath: filepath.Dir(files[0])})
	require.NoError(t, err)
	for i, f := range files {
		require.NoError(t, store.CreateBookFile(&database.BookFile{BookID: owner.ID, FilePath: f, TrackNumber: i + 1}))
	}

	books := splitWholeBookGroups(context.Background(), []Book{{FilePath: files[0], SegmentFiles: files}})

	require.Len(t, books, 1)
}
