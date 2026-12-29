// file: internal/server/library_import_result_test.go
// guid: b193017e-d0ad-4d49-9059-b8d076dd0c59

package server

import (
	"encoding/json"
	"path/filepath"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
	"github.com/stretchr/testify/require"
)

// The stored result names the new books and the files left out by kind. A
// reason's own words and its books stay out of it: they can name a hidden book.
func TestImportResult(t *testing.T) {
	out := map[string]any{"failed": 1, "books_not_imported_copy": 1}
	addImportOutcome(out, scanner.ScanOutcome{
		Found: 4, Created: 1, Known: 2, HeldFiles: 3,
		Books: []scanner.CreatedBook{{ID: "b1", Title: "Night Falls", Path: "/in/Night Falls"}},
		Held: []database.HeldImport{{Folder: "/in/Still Coming", Notes: []database.HeldNote{
			{Kind: database.HeldDownloading, Files: []string{"01.mp3", "02.mp3"}, FileCount: 2},
			{Kind: database.HeldUnclear, Reason: "belongs to Secret Book", Books: []string{"hidden"}, FileCount: 1},
		}}},
	})
	require.Equal(t, "4 books found, 1 imported, 3 already in the library, 3 files left out, 1 files failed", importRunSummary(out))
	raw, err := json.Marshal(out)
	require.NoError(t, err)
	require.JSONEq(t, `{"found":4,"imported":1,"already_in_library":2,"books_not_imported_copy":1,"failed":1,"files_left_out":3,
		"books":[{"id":"b1","title":"Night Falls","path":"/in/Night Falls"}],
		"left_out":[{"folder":"/in/Still Coming","kind":"downloading","files":["01.mp3","02.mp3"],"file_count":2},
		            {"folder":"/in/Still Coming","kind":"unclear","file_count":1}]}`, string(raw))
}

func TestImportPath_MissingIsRefused(t *testing.T) {
	_, err := headLibraryImport{}.ValidateImportPath(filepath.Join(t.TempDir(), "not here"))
	require.Error(t, err)
}
