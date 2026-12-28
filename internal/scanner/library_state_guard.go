// file: internal/scanner/library_state_guard.go
// guid: 146e0696-abbc-4b4c-a3fd-889a292ad957

package scanner

import (
	"os"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
)

// LibraryStateSuspicious marks a book whose audio is under MinBookSizeBytes.
const LibraryStateSuspicious = "suspicious"

// wholeBookOverFloor reports whether existing is a full-size book after all:
// the files its records name and the files this scan holds for it, each counted
// once, add up to at least MinBookSizeBytes. The suspicious-file guard sees only
// what the scan was handed, which for a known book can be one chapter, and the
// mark hides the book from Audiobookshelf (it lists only "organized" books).
// Files that don't stat count as nothing. ok is false when the size could not be
// worked out (no floor set, or a failed read): the caller then changes nothing.
//
// It stats every file, so call it only for a book the mark is about.
func wholeBookOverFloor(store interface {
	GetBookFiles(bookID string) ([]database.BookFile, error)
}, existing *database.Book, book *Book) (over, ok bool) {
	floor := config.AppConfig.MinBookSizeBytes
	if floor <= 0 {
		return false, false
	}
	rows, err := store.GetBookFiles(existing.ID)
	if err != nil {
		return false, false
	}
	scanned, err := scannedFilesOf(book)
	if err != nil {
		return false, false
	}
	paths := make(map[string]struct{}, len(rows)+len(scanned))
	for i := range rows {
		paths[rows[i].FilePath] = struct{}{}
	}
	for _, p := range scanned {
		paths[p] = struct{}{}
	}
	var total int64
	for p := range paths {
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			if total += fi.Size(); total >= floor {
				return true, true
			}
		}
	}
	return false, true
}

// isSuspicious reports whether a library_state is the scan's size mark.
func isSuspicious(state *string) bool { return state != nil && *state == LibraryStateSuspicious }

// scannerMayChangeLibraryState reports whether a scan may write dst's
// LibraryState at all. It is the one test every scan-derived state write
// consults, so a new write site has an obvious function to call.
//
// A row in the trash (database.IsInTrash: the deletion flag is set, OR a trash
// path labelled it "deleted") is not the scan's to relabel. The label alone is
// the trash for a row the batch library_state:"deleted" path made, with no
// flag to fall back on, so a scan-derived "suspicious" written over it takes
// the book out of the trash with no restore, no library.organize permission and
// no audit of a restore. For a flag-trashed row the flag keeps it hidden, but
// the overlay still destroys the label a restore reads its state back from.
//
// A scan writes nothing else to such a row either (modifyBookRecorded,
// upsertScannedRows); this is the same rule for a row that is still in memory.
func scannerMayChangeLibraryState(dst *database.Book) bool {
	return !database.IsInTrash(dst)
}

// scanDerivedLibraryState is the state the scan wants dst, a row that exists, to
// carry, or nil when it has none to impose. The "imported" creation default
// never overwrites a state already on the row (see applyScannerFields), but a
// row with no state yet still gets it.
//
// "suspicious" is for the row the scan creates (saveBookToDatabase's create) and
// is never put on one that exists: it takes a listed book out of Audiobookshelf,
// and hiding a book is a person's decision. Until 2026-12-27 a rescan did that
// to every listed book under MinBookSizeBytes, short works included.
func scanDerivedLibraryState(dst, scanned *database.Book) *string {
	if scanned.LibraryState == nil || dst.LibraryState != nil || isSuspicious(scanned.LibraryState) {
		return nil
	}
	return scanned.LibraryState
}

// applyScannerLibraryState is applyScannerFields' LibraryState overlay: the
// scan-derived state is written unless scannerMayChangeLibraryState refuses.
func applyScannerLibraryState(dst, scanned *database.Book) {
	want := scanDerivedLibraryState(dst, scanned)
	if want == nil || !scannerMayChangeLibraryState(dst) {
		return
	}
	dst.LibraryState = want
}

// libraryStateHeldForTrash reports whether the overlay of scanned onto dst
// would have changed dst's LibraryState had dst not been in the trash: the
// books the end-of-run summary counts as "left alone because they are trashed".
// A scan with nothing to impose, or one that would have written the value the
// row already carries, withheld nothing.
func libraryStateHeldForTrash(dst, scanned *database.Book) bool {
	if scannerMayChangeLibraryState(dst) {
		return false
	}
	want := scanDerivedLibraryState(dst, scanned)
	if want == nil {
		return false
	}
	return dst.LibraryState == nil || *dst.LibraryState != *want
}
