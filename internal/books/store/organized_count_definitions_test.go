// file: internal/books/store/organized_count_definitions_test.go
// guid: dbd9434c-1c60-4369-876f-c15385623bc9

package store

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The library stats' organized_books and the Audiobookshelf list count
// "organized" by different rules: stats by the path being under rootDir, ABS by
// library_state (ABSLibraryFilter). A comment on the ABS filter once said a check
// compared the two; they are not meant to agree, and this pins where they part.
func TestOrganizedCount_StatsAndABSDefinitionsDiffer(t *testing.T) {
	db, cleanup := setupPebbleTestDB(t)
	defer cleanup()
	p := db.(*PebbleStore)
	p.WaitForWarmup()

	root := t.TempDir()
	p.SetRootDir(root)
	outside := t.TempDir()
	organized, imported := "organized", "imported"
	now := time.Now()

	for _, b := range []Book{
		// Both count it.
		{Title: "in root, organized", FilePath: filepath.Join(root, "a.m4b"), LibraryState: &organized},
		// Stats only.
		{Title: "in root, imported", FilePath: filepath.Join(root, "b.m4b"), LibraryState: &imported},
		{Title: "in root, no state", FilePath: filepath.Join(root, "c.m4b")},
		{Title: "in root, quarantined", FilePath: filepath.Join(root, "d.m4b"), LibraryState: &organized, QuarantinedAt: &now},
		// ABS only.
		{Title: "outside root, organized", FilePath: filepath.Join(outside, "e.m4b"), LibraryState: &organized},
	} {
		_, err := p.CreateBook(&b)
		require.NoError(t, err)
	}

	stats, err := p.computeLibraryStats()
	require.NoError(t, err)
	abs, err := p.CountBookSummariesFiltered(ABSLibraryFilter())
	require.NoError(t, err)

	assert.Equal(t, 4, stats.OrganizedBooks, "stats: under rootDir")
	assert.Equal(t, 2, abs, "ABS: library_state organized and not quarantined")
}
