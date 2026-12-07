// file: internal/plugins/dedup/lsh_index_build_head_test.go
// version: 1.0.0
// guid: b1c1ac7c-367d-4c6a-9559-6ad90805bcee
// last-edited: 2026-12-07

package dedup

import (
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// headLSHReads is HEAD's reads: the capability store for the index reads and the
// main store for the hydrate (HEAD read the hydrate through p.store).
type headLSHReads struct {
	lsh   LSHIndexStore
	books interface {
		GetBookFiles(bookID string) ([]database.BookFile, error)
	}
}

func (h headLSHReads) GetAllBookFilesCore() ([]database.BookFileCore, error) {
	return h.lsh.GetAllBookFilesCore()
}
func (h headLSHReads) HasLSHIndex(id string) bool { return h.lsh.HasLSHIndex(id) }
func (h headLSHReads) GetBookFiles(bookID string) ([]database.BookFile, error) {
	return h.books.GetBookFiles(bookID)
}
