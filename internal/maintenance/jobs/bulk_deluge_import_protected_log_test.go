// file: internal/maintenance/jobs/bulk_deluge_import_protected_log_test.go
// version: 0.1.0
// guid: 7c2f90a3-5e18-4b6d-a4d1-9b03e8f2c617
// last-edited: 2026-11-28

package jobs

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger/logtest"
	"github.com/falkcorp/audiobook-organizer/internal/tagger"
)

// TestBulkDelugeImportJob_ProtectedFileLeftPendingIsLogged: a live run that
// leaves a protected file pending logs one Warn line naming the book, the file
// and why it is protected. That line is the only record besides the Result of
// which file was skipped (bdiFullList), so the Result growing past the run
// record's limit must not lose it. A preview skips nothing and logs none.
func TestBulkDelugeImportJob_ProtectedFileLeftPendingIsLogged(t *testing.T) {
	_, ps, store := bdiPebbleWorld(t)
	srcDir := t.TempDir()
	config.SetForTest(func(c *config.Config) { c.ProtectedPaths = []string{srcDir} })
	src := filepath.Join(srcDir, "01.mp3")
	require.NoError(t, os.WriteFile(src, []byte("audio"), 0o644))
	book, err := ps.CreateBook(&database.Book{Title: "Year One", FilePath: srcDir})
	require.NoError(t, err)
	row := &database.BookFile{BookID: book.ID, FilePath: src, DelugeHash: "0123456789abcdef0123456789abcdef01234567"}
	require.NoError(t, ps.CreateBookFile(row))

	ctx := bdiCtxInto(t, &store.results)
	j := &bulkDelugeImportJob{}
	buf := logtest.Capture(t, slog.LevelWarn)

	require.NoError(t, j.Run(ctx, store, &bdiReporter{}, true))
	require.Empty(t, buf.Lines("protected, left pending"), "a preview skips nothing and logs no skip")

	store.results = nil
	require.NoError(t, j.Run(ctx, store, &bdiReporter{}, false))
	require.Len(t, store.results, 1)
	require.Equal(t, bdiStatusProtected, store.results[0].Status)

	lines := buf.Lines("protected, left pending")
	require.Len(t, lines, 1, "one line per protected file, got:\n%s", buf.String())
	line := lines[0]
	require.Contains(t, line, "WARN", "at the level of the failed-file lines")
	require.Contains(t, line, "book "+book.ID)
	require.Contains(t, line, "file "+row.ID)
	require.Contains(t, line, src)
	require.Contains(t, line, tagger.ErrProtectedPathWrite.Error(), "and why: the importer's own reason")
}
