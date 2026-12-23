// file: internal/scanner/time_range_books_test.go
// guid: 8d7f7cf1-513a-40e8-9f2c-3af7d3dae282

package scanner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// splitRecording names n pieces of min minutes each the way mp3splt does.
func splitRecording(name string, n, min int) []corpusFile {
	out := make([]corpusFile, n)
	for i := range out {
		out[i] = corpusFile{name: fmt.Sprintf("%s_%03dm_00s__%03dm_00s.mp3", name, i*min, (i+1)*min), sec: min * 60}
	}
	return out
}

// TestTimeRangeBooks_Import scans folders shaped like the ones that stood on
// prod as one book per piece (2026-12-21) and checks what a scan stores: one
// book, all its files in order, and a real title.
func TestTimeRangeBooks_Import(t *testing.T) {
	two := append(splitRecording("Hush", 2, 60), splitRecording("Zero Year", 3, 50)...)
	forceUnleashed := append(splitRecording("StarWarsTheForceUnleashedIIUnabPart1", 3, 30), splitRecording("StarWarsTheForceUnleashedIIUnabPart2", 3, 33)...)
	for _, c := range []struct {
		name, dir string
		files     []corpusFile
		want      map[string]int // title -> files
	}{
		{"the folder says only Abridged", "06 - Outbound Flight (27 BBY)/Abridged", splitRecording("Outbound Flight", 3, 63), map[string]int{"Outbound Flight": 3}},
		{"the name credits its author", "04 - Lords of the Sith (14 BBY)", splitRecording("Paul S. Kemp - Star Wars - Lords of the Sith", 3, 59), map[string]int{"Lords of the Sith": 3}},
		{"two parts, words run together", "31 - Force Unleashed II (3 BBY)", forceUnleashed, map[string]int{"Force Unleashed II": 6}},
		{"two recordings in one folder", "Batman", two, map[string]int{"Hush": 2, "Zero Year": 3}},
		{"pieces longer than three hours", "Batman", splitRecording("Dark Victory", 3, 240), map[string]int{"Dark Victory": 3}},
	} {
		t.Run(c.name, func(t *testing.T) {
			store, cleanup := setupPebbleStore(t)
			t.Cleanup(cleanup)
			store.WaitForWarmup()
			useScannerStore(t, store)
			oldExts := config.Get().SupportedExtensions
			t.Cleanup(func() { config.SetForTest(func(c *config.Config) { c.SupportedExtensions = oldExts }) })
			config.SetForTest(func(c *config.Config) { c.SupportedExtensions = []string{".mp3"} })

			dir := filepath.Join(t.TempDir(), "Star Wars", c.dir)
			require.NoError(t, os.MkdirAll(dir, 0o755))
			paths := writeCorpusDir(t, dir, c.files, nil)
			ignoreMissingAudio(t)
			perPath := map[string]int{}
			for _, f := range c.files {
				perPath[filepath.Join(dir, f.name)] = f.sec
			}
			stubChapterDurations(t, 0, perPath)

			scan := func() {
				books := groupFilesIntoBooks(context.Background(), paths)
				require.NoError(t, ProcessBooksParallel(context.Background(), books, 2, nil, logger.New("test")))
			}
			check := func() {
				got := map[string]int{}
				books, err := store.GetAllBooksCore(0, 0)
				require.NoError(t, err)
				for _, b := range books {
					rows, err := store.GetBookFiles(b.ID)
					require.NoError(t, err)
					got[b.Title] = len(rows)
					if len(c.want) > 1 {
						require.NotEqual(t, dir, b.FilePath, "a book took the folder it shares")
					}
				}
				require.Equal(t, c.want, got)
			}
			scan()
			check()
			scan() // a rescan changes nothing
			check()
		})
	}
}

func TestTimeRangeBooks_LeavesOtherFilesToTheRules(t *testing.T) {
	files := append(splitRecording("Hush", 3, 60), corpusFile{name: "The Killing Joke.mp3", sec: 7200})
	files = append(files, corpusFile{name: "Arkham Asylum.mp3", sec: 7200})
	dir := t.TempDir()
	stubChapterDurations(t, 300, nil)
	books := groupFilesIntoBooks(context.Background(), writeCorpusDir(t, dir, files, nil))
	require.Equal(t, []int{1, 1, 3}, bookShapes(books))
	for _, b := range books {
		require.Equal(t, len(b.SegmentFiles) > 1, b.sharesDirectory)
	}
}
