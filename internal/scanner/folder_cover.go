// file: internal/scanner/folder_cover.go
// guid: 2a7c9e14-5d3b-4f60-8b21-9e4d7f1c6a38

package scanner

import (
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/foldercover"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
)

// fillFolderCover gives a newly created book without a cover the picture inside
// its audio, or else the image in its own folder (internal/foldercover holds
// the whole rule). It runs after CreateBook has returned and every stripe is
// released: the folder read, the tag read and the cover write are IO, and the
// write itself is a ModifyBook that re-checks cover_url, so a cover set by
// anything else in between is never overwritten.
//
// A failure here never fails the scan: the book is created either way and
// maintenance.folder-cover-backfill picks up whatever this missed.
func fillFolderCover(book *database.Book) {
	store := getStore()
	if store == nil || book == nil || book.ID == "" || libroot.Dir() == "" {
		return
	}
	if book.CoverURL != nil && *book.CoverURL != "" {
		return
	}
	plan := foldercover.Apply(store, book, libroot.Dir(), nil)
	switch plan.Outcome {
	case foldercover.OutcomeApplied:
		defaultLog.Info("%s cover set for %s from %s", plan.Source, book.ID, plan.From)
	case foldercover.OutcomeError, foldercover.OutcomeLocksUnavailable:
		defaultLog.Warn("cover skipped for %s (%s): %v", book.ID, plan.Outcome, plan.Err)
	}
}
