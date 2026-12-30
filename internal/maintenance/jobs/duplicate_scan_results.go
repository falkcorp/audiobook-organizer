// file: internal/maintenance/jobs/duplicate_scan_results.go
// guid: fb26aeea-5549-4d54-8263-870fa9f814e6

package jobs

import (
	"cmp"
	"slices"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// The stored results of the two duplicate scans, as the Maintenance page's cards
// read them (web/src/services/api.ts: DuplicateFilesResult and
// MetadataHashDuplicatesResult). The totals count every group; the lists are
// capped, because a result is one stored row that the page loads whole.
const (
	dupScanMaxGroups = 100
	dupScanMaxListed = 20 // files or books listed per group
)

type duplicateFile struct {
	BookFileID    string `json:"book_file_id"`
	BookID        string `json:"book_id"`
	BookTitle     string `json:"book_title"`
	FilePath      string `json:"file_path"`
	BookPath      string `json:"book_path"`
	FileSizeBytes int64  `json:"file_size_bytes"`
}

type duplicateFileGroup struct {
	Hash           string          `json:"hash"`
	FileCount      int             `json:"file_count"`
	BookCount      int             `json:"book_count"`
	TotalSizeBytes int64           `json:"total_size_bytes"`
	Files          []duplicateFile `json:"files"`
	wasted         int64
}

type duplicateFilesResult struct {
	Groups           []duplicateFileGroup `json:"groups"`
	TotalWastedBytes int64                `json:"total_wasted_bytes"`
	TotalGroups      int                  `json:"total_groups"`
}

type metadataHashDupBook struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	FileCount int    `json:"file_count"`
}

type metadataHashDupGroup struct {
	Hash      string                `json:"hash"`
	BookCount int                   `json:"book_count"`
	Books     []metadataHashDupBook `json:"books"`
}

type metadataHashDupsResult struct {
	Groups              []metadataHashDupGroup `json:"groups"`
	TotalDuplicateBooks int                    `json:"total_duplicate_books"`
	TotalGroups         int                    `json:"total_groups"`
}

// newDuplicateFileGroup is the group of the files sharing hash, or false when
// they are all one file: two rows on one path waste nothing.
func newDuplicateFileGroup(hash string, rows []database.BookFileCore) (duplicateFileGroup, bool) {
	g := duplicateFileGroup{Hash: hash}
	paths := make(map[string]bool, len(rows))
	books := make(map[string]bool, len(rows))
	var largest int64
	for i := range rows {
		r := &rows[i]
		books[r.BookID] = true
		if paths[r.FilePath] {
			continue
		}
		paths[r.FilePath] = true
		g.TotalSizeBytes += r.FileSize
		largest = max(largest, r.FileSize)
		g.Files = append(g.Files, duplicateFile{BookFileID: r.ID, BookID: r.BookID, FilePath: r.FilePath, FileSizeBytes: r.FileSize})
	}
	g.FileCount, g.BookCount = len(g.Files), len(books)
	g.wasted = g.TotalSizeBytes - largest // one copy is not waste
	slices.SortFunc(g.Files, func(a, b duplicateFile) int { return cmp.Compare(a.FilePath, b.FilePath) })
	return g, g.FileCount > 1
}

// firstN is s cut to at most n entries.
func firstN[T any](s []T, n int) []T { return s[:min(n, len(s))] }
