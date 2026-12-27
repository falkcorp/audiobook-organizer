// file: internal/scanner/put_away.go
// guid: cff2b8d4-e351-4b15-98c9-64a898d925fc

package scanner

import database "github.com/falkcorp/audiobook-organizer/internal/books/store"

// isPutAway reports a book a scan leaves alone: one in the trash, or one merged
// into another book. Its row and its file rows are a record of what was there.
// A scan writes nothing to it, gives it no files, and does not import its files
// again as a new book.
func isPutAway(b *database.Book) bool {
	return database.IsInTrash(b) || b.IsRetired()
}
