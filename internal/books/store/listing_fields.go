// file: internal/books/store/listing_fields.go
// version: 1.0.0
// guid: 3c9e5b1a-7d24-4f6a-b8e0-52a1d6c7f390
// last-edited: 2026-12-04

package store

// The fields that move ListingGeneration, in one place.
//
// ListingGeneration (pebble_store_chapters.go) tells a cache of the chapter review
// queue that a write changed something the queue derives from. It must not move for
// a write the queue cannot see: a library scan stamps a scan-cache row on every file
// it visits, and a counter that moved for each would keep that cache rebuilding for
// the whole of the scan.
//
// So the memdb write-through helpers (memdb_sync.go) compare the row they replace
// with the row they write, under the memdb write lock where both are in hand, and
// bump only when one of the fields below differs. The list is what
// chapterreview.Derive and isOnePerFile read, derived from that code:
//
//	book      ID, Title, AuthorID (resolved to the author's Name), the soft-delete
//	          flag (a soft-deleted book is not listed), and whether the row exists
//	          (ListBookSearchRows is the book list; Derive reads no other book field)
//	author    ID, Name (the name beside a book in the listing)
//	book file ID, BookID, VersionID, Retired, Duration, Title, FilePath,
//	          OriginalFilename, and whether the row exists (GetAllBookFilesCore;
//	          Derive reads these, isOnePerFile reads Title, FilePath,
//	          OriginalFilename and Duration)
//	versions  which version is active per book (the idx:bv:active: index), bumped by
//	          the three version writers in pebble_store.go
//
// Deliberately NOT in the list, because nothing the queue reads comes from them:
// book credits (book_authors, book_narrators; the listing's author is the book's
// AuthorID), series, works, narrators, import paths, author aliases, blocked
// hashes, and every other column of a book or book-file row (scan-cache stamps,
// fingerprints, hashes, sizes, tags, iTunes ids).
//
// Failing toward freshness: where the old row is not available (the write is
// buffered during warmup, memdb is off, the old row is missing from memdb, or the
// write-through failed) the helper bumps. A deletion of a book, a file, or an
// author always bumps.
//
// A new field Derive starts reading must be added here and to the field table in
// listing_generation_test.go, which fails for a field on either side that is wrong.

// bookListingChanged reports whether replacing old (nil: no row) with next changes
// what the queue lists for the book.
func bookListingChanged(old, next *Book) bool {
	if old == nil || next == nil {
		return true
	}
	return old.ID != next.ID ||
		old.Title != next.Title ||
		!sameIntPtr(old.AuthorID, next.AuthorID) ||
		bookIsSoftDeleted(old) != bookIsSoftDeleted(next)
}

// bookFileListingChanged is bookListingChanged for a book-file row.
func bookFileListingChanged(old, next *BookFile) bool {
	if old == nil || next == nil {
		return true
	}
	return old.ID != next.ID ||
		old.BookID != next.BookID ||
		old.VersionID != next.VersionID ||
		old.Retired != next.Retired ||
		!sameIntPtr(old.Duration, next.Duration) ||
		old.Title != next.Title ||
		old.FilePath != next.FilePath ||
		old.OriginalFilename != next.OriginalFilename
}

// authorListingChanged is bookListingChanged for an author row.
func authorListingChanged(old, next *Author) bool {
	if old == nil || next == nil {
		return true
	}
	return old.ID != next.ID || old.Name != next.Name
}

// sameIntPtr reports whether two optional ints are both absent or hold one value.
func sameIntPtr(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// bookFilesListingChanged reports whether replacing the memdb rows of one book with
// reloaded (what UpsertBookToMemDB reads back from Pebble) changes what the queue
// lists: a different set of files, or one differing in a listed field.
func bookFilesListingChanged(txn memTxn, bookID string, reloaded []BookFile) (bool, error) {
	it, err := txn.Get(memTableBookFiles, memIdxBookID, bookID)
	if err != nil {
		return true, err
	}
	old := make(map[string]*BookFile, len(reloaded))
	for obj := it.Next(); obj != nil; obj = it.Next() {
		if f, ok := obj.(*BookFile); ok {
			old[f.ID] = f
		}
	}
	if len(old) != len(reloaded) {
		return true, nil
	}
	for i := range reloaded {
		if bookFileListingChanged(old[reloaded[i].ID], &reloaded[i]) {
			return true, nil
		}
	}
	return false, nil
}
