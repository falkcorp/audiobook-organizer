// file: internal/scanner/file_description_test.go
// guid: 73c9ba67-5da2-4b3a-b59e-73144544b71b

package scanner

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
)

// The description a file carries gives a new book its first one, and fills an
// existing book that has none. It never replaces a stored one.
func TestSaveBookToDatabase_FileDescriptionFillsOnlyAGap(t *testing.T) {
	store, cleanup := setupPebbleStore(t)
	defer cleanup()
	prevStore := database.GetGlobalStore()
	database.SetGlobalStore(store)
	SetStore(store)
	t.Cleanup(func() { database.SetGlobalStore(prevStore); SetStore(nil) })
	prevConfig := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(prevConfig) })
	root := t.TempDir()
	config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(root) })

	path := filepath.Join(root, "book.m4b")
	require.NoError(t, os.WriteFile(path, []byte("audio"), 0o644))
	save := func(desc string) *database.Book {
		t.Helper()
		_, err := saveBookToDatabase(context.Background(), &Book{
			FilePath: path, Title: "Fair Princess", Author: "Ann Writer", Format: ".m4b", Duration: 100, Description: desc})
		require.NoError(t, err)
		got, err := store.GetBookByFilePath(path)
		require.NoError(t, err)
		require.NotNil(t, got)
		return got
	}

	require.Equal(t, "From the file.", *save("From the file.").Description)
	require.Equal(t, "From the file.", *save("").Description, "a file without one must not clear it")

	stored := save("")
	stored.Description = new("From Audible.")
	_, err := store.UpdateBook(stored.ID, stored)
	require.NoError(t, err)
	require.Equal(t, "From Audible.", *save("Another text in the file.").Description)
}

func TestApplyScannerFields_FileDescriptionHonorsLockAndGap(t *testing.T) {
	scanned := &database.Book{Description: new("From the file.")}

	gap := &database.Book{Description: new("  ")}
	applyScannerFields(gap, scanned, map[string]bool{})
	require.Equal(t, "From the file.", *gap.Description)

	cleared := &database.Book{}
	applyScannerFields(cleared, scanned, map[string]bool{database.FieldKeyDescription: true})
	require.Nil(t, cleared.Description, "a description a person cleared and locked stays empty")

	snap := snapOf(&database.Book{Description: new("Old.")})
	raced := &database.Book{}
	mergeScannedKeepingForeignEdits(raced, scanned, nil, &snap)
	require.Nil(t, raced.Description, "another writer emptied it during the scan")
}
