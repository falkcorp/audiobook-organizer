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
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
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

			assertReadingTagsMode(t, spy, tc.want)
		})
	}
}

// TestProcessPending_ReadingTagsNamesTheScanMode: a queued folder comes from a
// sweep or from a one-folder rescan and the batch cannot tell which, so its
// label must not claim a sweep.
func TestProcessPending_ReadingTagsNamesTheScanMode(t *testing.T) {
	prevExt := config.Get().SupportedExtensions
	config.SetForTest(func(c *config.Config) { c.SupportedExtensions = []string{".mp3"} })
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { c.SupportedExtensions = prevExt }) })
	prevSave := saveBook
	saveBook = func(context.Context, *Book) (*ownershipSkip, error) { return nil, nil }
	t.Cleanup(func() { saveBook = prevSave })

	for _, tc := range []struct {
		name  string
		force bool // runPending sets ForceUpdate for a FullSweep row
		want  string
	}{
		{name: "incremental", want: "incremental scan"},
		{name: "forced", force: true, want: "full rescan"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, cleanup := setupPebbleStore(t)
			defer cleanup()
			SetStore(store)
			t.Cleanup(func() { SetStore(nil) })
			folder := t.TempDir()
			old := time.Now().AddDate(-1, 0, 0).Truncate(time.Second)
			row := database.ScanPending{Folder: folder, Root: filepath.Dir(folder), FullSweep: tc.force}
			for i := range scanProgressEvery * 2 {
				path := filepath.Join(folder, fmt.Sprintf("track-%03d.mp3", i))
				require.NoError(t, os.WriteFile(path, []byte("x"), 0o644))
				require.NoError(t, os.Chtimes(path, old, old))
				row.Files = append(row.Files, database.ScanPendingFile{Path: path, Size: 1, Mtime: old.Unix()})
			}

			spy := &progressSpy{Logger: logger.New("test")}
			batch := PendingBatch{Rows: []database.ScanPending{row}, Finish: func(_ database.ScanPending, _ bool, cause error) error { return cause }}
			require.NoError(t, NewScanService(store).ProcessPending(context.Background(),
				&ScanRequest{ForceUpdate: &tc.force}, spy, batch))

			assertReadingTagsMode(t, spy, tc.want)
		})
	}
}

func assertReadingTagsMode(t *testing.T, spy *progressSpy, want string) {
	t.Helper()
	var lines []string
	for _, e := range spy.snapshot() {
		if strings.Contains(e.message, "Reading tags:") {
			lines = append(lines, e.message)
		}
	}
	require.NotEmpty(t, lines, "no Reading tags checkpoint: %v", spy.snapshot())
	for _, line := range lines {
		assert.Contains(t, line, "Reading tags: "+want+", ")
	}
}
