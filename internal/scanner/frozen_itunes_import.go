// file: internal/scanner/frozen_itunes_import.go
// guid: f1a2124f-2471-4e0c-a6cc-7f6b33c4be14

package scanner

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"
)

// errFrozenITunesNew is what saveBookToDatabase returns, beside an
// *ownershipSkip, for a file in the hands-off iTunes tree that no book is at,
// owns or is tagged for. See refuseNewFrozenITunesBook.
var errFrozenITunesNew = errors.New("unlisted file in the iTunes-managed tree is not imported as a new book")

// refuseNewFrozenITunesBook refuses to make a NEW book from a file in the
// hands-off iTunes tree (pathutil.UnderFrozenITunesTree).
//
// A scan reaches that tree through a book already in it that is flagged for
// rescan, and then walks the book's whole folder. The point is to re-read the
// known book. A file beside it that no book has is usually one a repair took
// off a book on purpose (dedupe-book-file-rows wrong_file removes a record that
// points at another book's audio and leaves the file in place), so importing it
// brings the wrong audio back as a book of its own. The removal journal cannot
// answer this instead: it is pruned by age, and the file outlives it.
//
// A content-hash match is refused too: the file is then a second copy of a book
// held elsewhere, and saving it would add a version to that book.
//
// An enabled import path that covers the file is the operator asking for
// imports from there, and wins.
func refuseNewFrozenITunesBook(ctx context.Context, book *Book, found *scanExisting) (*ownershipSkip, error) {
	if found.byPath != nil || found.byOwner != nil || found.byOrgID != nil ||
		!pathutil.UnderFrozenITunesTree(book.FilePath) {
		return nil, nil
	}
	covered, err := enabledImportPathCovers(ctx, book.FilePath)
	if err != nil {
		return nil, fmt.Errorf("skipping import of %s: %w", book.FilePath, err)
	}
	if covered {
		return nil, nil
	}
	return &ownershipSkip{Path: book.FilePath, frozen: true,
		Reason: "it is in the iTunes-managed tree, no book lists it, and no enabled import path covers it"}, errFrozenITunesNew
}

func enabledImportPathCovers(ctx context.Context, path string) (bool, error) {
	importPaths, err := roots.Installed().List(ctx)
	if err != nil {
		return false, fmt.Errorf("whether an import path covers it is undeterminable: %w", err)
	}
	for _, ip := range importPaths {
		if ip.Enabled && pathutil.IsWithin(path, ip.Path) {
			return true, nil
		}
	}
	return false, nil
}

// frozenITunesFolderBook reports whether a book without rows sits at a FOLDER in
// the hands-off iTunes tree that no enabled import path covers. Such a folder is
// usually an author's, shared by many books, so expanding it would give this one
// book every file there that has no row, and rewrite the positions of the rows
// other books hold. It is the same refusal as for a new book
// (refuseNewFrozenITunesBook) and for an append (errAppendFrozenITunes); a book
// that names its own file is still read.
func frozenITunesFolderBook(ctx context.Context, path string) (bool, error) {
	if !pathutil.UnderFrozenITunesTree(path) {
		return false, nil
	}
	if info, err := os.Stat(path); err != nil || !info.IsDir() {
		return false, nil
	}
	covered, err := enabledImportPathCovers(ctx, path)
	return err == nil && !covered, err
}
