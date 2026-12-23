// file: internal/scanner/scan_mode_test.go
// guid: ad67f51d-5f53-4260-8fb4-0e31041a7015

package scanner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPerformScan_ReadingTagsNamesTheScanMode: an incremental sweep, a full
// sweep and a one-folder scan all walk the same code, so their "Reading tags"
// lines say which run they belong to.
func TestPerformScan_ReadingTagsNamesTheScanMode(t *testing.T) {
	prevExt := config.Get().SupportedExtensions
	config.SetForTest(func(c *config.Config) { c.SupportedExtensions = []string{".mp3"} })
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { c.SupportedExtensions = prevExt }) })
	prevSave := saveBook
	saveBook = func(context.Context, *Book) (*ownershipSkip, error) { return nil, nil }
	t.Cleanup(func() { saveBook = prevSave })

	for _, tc := range []struct {
		name      string
		oneFolder bool
		force     bool
		want      string
	}{
		{name: "incremental sweep", want: "incremental scan"},
		{name: "full sweep", force: true, want: "full sweep"},
		{name: "one folder", oneFolder: true, want: "folder scan"},
		{name: "one folder, forced", oneFolder: true, force: true, want: "full folder rescan"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, cleanup := setupPebbleStore(t)
			defer cleanup()
			SetStore(store)
			t.Cleanup(func() { SetStore(nil) })
			root := t.TempDir()
			for i := range scanProgressEvery * 2 {
				require.NoError(t, os.WriteFile(filepath.Join(root, fmt.Sprintf("track-%03d.mp3", i)), []byte("x"), 0o644))
			}
			roots.AddImportRootForTest(t, root, "downloads")
			req := &ScanRequest{ForceUpdate: &tc.force}
			if tc.oneFolder {
				req.FolderPath = &root
			}

			spy := &progressSpy{Logger: logger.New("test")}
			require.NoError(t, NewScanService(store).PerformScan(context.Background(), req, spy))

			var lines []string
			for _, e := range spy.snapshot() {
				if strings.Contains(e.message, "Reading tags:") {
					lines = append(lines, e.message)
				}
			}
			require.NotEmpty(t, lines, "no Reading tags checkpoint: %v", spy.snapshot())
			for _, line := range lines {
				assert.Contains(t, line, "Reading tags: "+tc.want+", ")
			}
		})
	}
}
