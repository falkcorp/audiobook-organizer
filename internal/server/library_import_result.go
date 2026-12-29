// file: internal/server/library_import_result.go
// guid: 1515cf9c-4b60-4615-a859-be18f4825b92

package server

import (
	"fmt"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/scanner"
)

// importHeld are files an import left out for one reason. The reason's own words
// can name other books, so only the Review page, which knows who asks, shows them.
type importHeld struct {
	Folder    string   `json:"folder"`
	Kind      string   `json:"kind"`
	Files     []string `json:"files,omitempty"`
	FileCount int      `json:"file_count"`
}

// addImportOutcome puts what a manual import came to into its result.
func addImportOutcome(out map[string]any, o scanner.ScanOutcome) {
	held := []importHeld{}
	for _, h := range o.Held {
		for _, n := range h.Notes {
			held = append(held, importHeld{Folder: h.Folder, Kind: n.Kind, Files: n.Files, FileCount: n.FileCount})
		}
	}
	books := o.Books
	if books == nil {
		books = []scanner.CreatedBook{}
	}
	out["found"], out["imported"], out["already_in_library"] = o.Found, o.Created, o.Known
	out["books"], out["left_out"], out["files_left_out"] = books, held, o.HeldFiles
}

// importRunSummary is the line under a finished import.
func importRunSummary(out map[string]any) string {
	parts := []string{fmt.Sprintf("%d books found, %d imported", count(out, "found"), count(out, "imported"))}
	// A copy of a listed book is in the library as far as the person is concerned.
	if n := count(out, "already_in_library") + count(out, "books_not_imported_copy"); n > 0 {
		parts = append(parts, fmt.Sprintf("%d already in the library", n))
	}
	if n := count(out, "files_left_out"); n > 0 {
		parts = append(parts, fmt.Sprintf("%d files left out", n))
	}
	if n := count(out, "failed"); n > 0 {
		parts = append(parts, fmt.Sprintf("%d files failed", n))
	}
	return strings.Join(parts, ", ")
}
