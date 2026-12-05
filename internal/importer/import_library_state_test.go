// file: internal/importer/import_library_state_test.go
// version: 1.0.0
// guid: 5b0d7e14-3a8c-4c92-b1f6-9e2a40c7d813
// last-edited: 2026-12-02

package importer

import (
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
)

// THE REGRESSION. POST /api/v1/import/file created a Book with no
// library_state at all. The scanner gives every new row "imported"; the
// importer did not, and with organize off nothing ever organized the book, so
// the ABS surface (which lists only state "organized") could never show it and
// state-filtered views could not find it either.
//
// The assertion reads the row back from a real store: what the importer put in
// the struct it passed to CreateBook proves nothing about what was persisted.
func TestImportFile_NewBookGetsTheScannersImportedState(t *testing.T) {
	withSupportedExt(t)
	dir, path := stageFixture(t)

	st, err := database.NewPebbleStoreInMemory(t.TempDir())
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, err := st.CreateImportPath(dir, "staging"); err != nil {
		t.Fatalf("import path: %v", err)
	}

	resp, err := NewImportService(st).ImportFile(&ImportFileRequest{FilePath: path})
	if err != nil {
		t.Fatalf("import failed: %v", err)
	}

	got, err := st.GetBookByID(resp.ID)
	if err != nil || got == nil {
		t.Fatalf("read back the imported book: %v", err)
	}
	if got.LibraryState == nil {
		t.Fatal("an imported book has NO library_state; every state test reads it as not organized and nothing assigns one")
	}
	if *got.LibraryState != scanner.LibraryStateImported {
		t.Fatalf("library_state = %q, want %q (the state a scan gives a new row)", *got.LibraryState, scanner.LibraryStateImported)
	}
	// The ABS surface lists only "organized": an import is NOT one, and must
	// not be made one here -- organize is what moves it.
	if database.ABSLibraryFilter().Matches(got) {
		t.Fatal("an imported, unorganized book must not satisfy the ABS listing filter")
	}
}
