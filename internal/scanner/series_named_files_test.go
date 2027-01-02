// file: internal/scanner/series_named_files_test.go
// guid: 2f6b0c94-7d1e-4a58-9b36-c04e8f71d2a5

package scanner

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// An untagged book below a folder named for its series, whose files repeat that
// name: a scan takes the series neither for the title nor for the author.
func TestScan_UntaggedFilesNamedForTheirSeries(t *testing.T) {
	const full = "Lantern Files - Harbour Wing - Low Tide"
	encoderOnly := append([]byte("ID3\x03\x00\x00\x00\x00\x00\x13TSSE\x00\x00\x00\x09\x00\x00\x00Lavf60.1"), make([]byte, 512)...)
	for name, files := range map[string][]string{
		"number behind":      {full + " - 01.mp3", full + " - 02.mp3", full + " - 03.mp3"},
		"bare number behind": {full + " 01.mp3", full + " 02.mp3", full + " 03.mp3"},
		"number in front":    {"01 - " + full + ".mp3", "02 - " + full + ".mp3", "03 - " + full + ".mp3"},
		"series and number":  {"Lantern Files 01.mp3", "Lantern Files 02.mp3", "Lantern Files 03.mp3"},
		"one file":           {full + ".mp3"},
		"numbers only":       {"01.mp3", "02.mp3", "03.mp3"},
	} {
		for kind, body := range map[string][]byte{"no tags": make([]byte, 600), "encoder tag": encoderOnly} {
			if len(files) == 1 && kind == "no tags" {
				continue // no audio and no tags: the scan waits for such a file
			}
			t.Run(name+"/"+kind, func(t *testing.T) {
				stubChapterDurations(t, 1800, nil)
				store, cleanup := setupPebbleStore(t)
				defer cleanup()
				SetStore(store)
				defer SetStore(nil)
				resetFolderEvidenceCache(t)
				t.Cleanup(func() { resetFolderEvidenceCache(t) })
				old := config.Get()
				exts, minSize := old.SupportedExtensions, old.MinBookSizeBytes
				t.Cleanup(func() {
					config.SetForTest(func(c *config.Config) { c.SupportedExtensions, c.MinBookSizeBytes = exts, minSize })
				})
				config.SetForTest(func(c *config.Config) { c.SupportedExtensions, c.MinBookSizeBytes = []string{".mp3"}, 0 })
				_, err := store.CreateSeries("Lantern Files", nil)
				require.NoError(t, err)

				root := t.TempDir()
				dir := filepath.Join(root, "Lantern Files", full)
				require.NoError(t, os.MkdirAll(dir, 0o755))
				for i, f := range files {
					require.NoError(t, os.WriteFile(filepath.Join(dir, f), append(body, byte(i)), 0o644))
				}
				log := logger.New("test")
				books, err := ScanDirectory(context.Background(), root, log)
				require.NoError(t, err)
				require.NoError(t, ProcessBooksParallel(context.Background(), books, 1, nil, log))
				all, err := store.GetAllBooksCore(0, 0)
				require.NoError(t, err)
				require.Len(t, all, 1)
				author := ""
				if all[0].AuthorID != nil {
					a, err := store.GetAuthorByID(*all[0].AuthorID)
					require.NoError(t, err)
					author = a.Name
				}
				require.Empty(t, author)
				require.Contains(t, []string{full, "Low Tide"}, all[0].Title)
			})
		}
	}
}
