// file: internal/scanner/missing_paths_test.go
// guid: ca7e43cb-b2f7-4350-ad21-8d02360c6e13

package scanner

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/stretchr/testify/require"
)

type missingLines struct {
	logger.Logger
	lines []string
}

func (l *missingLines) Info(format string, args ...any) {
	if line := fmt.Sprintf(format, args...); strings.Contains(line, "newly missing") {
		l.lines = append(l.lines, line)
	}
}

func TestFastScanNamesAMissingFileOnce(t *testing.T) {
	old := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(old) })
	config.SetForTest(func(c *config.Config) { c.SupportedExtensions = []string{".mp3"} })
	root := t.TempDir()
	keep, gone := filepath.Join(root, "keep.mp3"), filepath.Join(root, "gone.mp3")
	require.NoError(t, os.WriteFile(keep, []byte("a"), 0o600))
	require.NoError(t, os.WriteFile(gone, []byte("a"), 0o600))
	f := &fastFixture{cache: map[string]database.ScanCacheEntry{keep: {}, gone: {}}}
	svc := NewScanService(f)
	scan := func() []string {
		log := &missingLines{Logger: logger.New("test")}
		_, err := svc.PerformFastScan(t.Context(), &ScanRequest{FolderPath: &root}, log)
		require.NoError(t, err)
		return log.lines
	}

	require.Empty(t, scan(), "nothing is missing")
	require.NoError(t, os.Remove(gone))
	lines := scan()
	require.Len(t, lines, 1)
	require.Contains(t, lines[0], gone)
	require.NotContains(t, lines[0], keep)
	require.Empty(t, scan(), "a file that stays missing is named once")

	require.NoError(t, os.WriteFile(gone, []byte("a"), 0o600))
	require.Empty(t, scan())
	require.NoError(t, os.Remove(gone))
	require.Len(t, scan(), 1, "a file that came back and went again is named again")

	delete(f.cache, gone)
	require.Empty(t, scan())
	f.cache[gone] = database.ScanCacheEntry{}
	require.Len(t, scan(), 1, "a path whose record went away is forgotten")
}
