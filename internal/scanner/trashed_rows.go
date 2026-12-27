// file: internal/scanner/trashed_rows.go
// guid: b9c94fb3-ca91-4087-aafa-ddac60b07b1a

package scanner

import (
	"fmt"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// trashedOwners remembers which books are put away (isPutAway). A scan writes nothing to
// one, its file rows and their scan marks included, also when it reads those
// files for another book of the same folder.
type trashedOwners map[string]bool

// rowAt reports that the row a write to path would land on belongs to a book put away.
func (t trashedOwners) rowAt(store scannerStore, path string) (bool, error) {
	row, err := store.GetBookFileByPath(path)
	if err != nil {
		return false, fmt.Errorf("book_file lookup for %s: %w", path, err)
	}
	if row == nil {
		return false, nil
	}
	in, known := t[row.BookID]
	if !known {
		b, err := store.GetBookByID(row.BookID)
		if err != nil {
			return false, fmt.Errorf("owner lookup %s for %s: %w", row.BookID, path, err)
		}
		in = b != nil && isPutAway(b)
		t[row.BookID] = in
	}
	return in, nil
}

// upsertScannedRows is BatchUpsertScannedBookFiles without the rows that a
// book put away holds. It returns the rows it wrote.
func upsertScannedRows(store scannerStore, rows []database.ScannedBookFile) ([]database.ScannedBookFile, error) {
	trash := trashedOwners{}
	keep := make([]database.ScannedBookFile, 0, len(rows))
	for _, r := range rows {
		left, err := trash.rowAt(store, r.File.FilePath)
		if err != nil {
			return nil, err
		}
		if !left {
			keep = append(keep, r)
		}
	}
	return keep, store.BatchUpsertScannedBookFiles(keep)
}
