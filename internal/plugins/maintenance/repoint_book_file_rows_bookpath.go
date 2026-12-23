// file: internal/plugins/maintenance/repoint_book_file_rows_bookpath.go
// guid: 6ea0954a-80de-4629-9298-2ce9658e5486

package maintenance

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"

	"github.com/oklog/ulid/v2"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
)

// The content proof and the book-path move of repoint-book-file-rows; see
// CONTENT PROOF and BOOK PATH in repoint_book_file_rows.go.

// rbfProveOldFile returns the hash of the file present at the row's path, or why
// it is not proven to be the wrong file rp.OldFileHash names.
func rbfProveOldFile(rp rbfRepoint, row *database.BookFile, old fs.FileInfo) (hash, reason string) {
	switch {
	case !old.Mode().IsRegular():
		return "", "the row's path is present and is not a regular file: " + row.FilePath
	case rp.OldFileHash == "":
		return "", "a file is present at the row's path, so new_file_hash needs old_file_hash to name it: " + row.FilePath
	case rp.OldFileHash == rp.NewFileHash:
		return "", "old_file_hash and new_file_hash are the same content; the present file is not wrong"
	}
	hash, err := rbfHash(row.FilePath)
	if err != nil {
		return "", "hash the row's file: " + err.Error()
	}
	if hash != rp.OldFileHash {
		return "", "the file at the row's path is not the one old_file_hash names: " + row.FilePath
	}
	return hash, ""
}

// rbfProveNewFile matches new_path to rp.NewFileHash in place of the row's
// recorded size and hash, which such a row does not hold for the right file.
func rbfProveNewFile(rp rbfRepoint, r *rbfResult) string {
	hash, err := rbfHash(rp.NewPath)
	if err != nil {
		r.Gates.HashMatch = rbfGateFail
		return "hash new_path: " + err.Error()
	}
	r.DiskHash = hash
	if hash != rp.NewFileHash {
		r.Gates.HashMatch = rbfGateFail
		return "new_path is not the file new_file_hash names"
	}
	r.Gates.HashMatch = rbfGatePass
	r.ContentProven = true
	return ""
}

// rbfBookPathGate returns why the book's file_path may not follow the row.
func rbfBookPathGate(book *database.Book, row *database.BookFile, newPath string) string {
	switch {
	case book == nil:
		return "move_book_path: the row's book does not exist"
	case rbfFilePathKey(book.FilePath) != rbfFilePathKey(row.FilePath):
		return "move_book_path: the book's file_path is not the row's path: " + book.FilePath
	case filepath.Clean(newPath) != newPath:
		return "move_book_path: new_path must be a clean path"
	}
	return ""
}

func rbfFilePathKey(p string) string {
	if p == "" {
		return ""
	}
	return filepath.Clean(p)
}

// errRBFBookPathChanged is returned from the ModifyBook callback when the book
// is no longer at the path it is to move from.
var errRBFBookPathChanged = errors.New("the book's file_path changed since the plan")

// rbfMoveBookPath moves the book's file_path from oldPath to newPath, journaling
// the exact stored value first. A write that provably did not happen takes its
// journal row back; any other error keeps it (see rbfApplyOne).
func rbfMoveBookPath(store rbfWriter, bookID, oldPath, newPath, opID string) error {
	changeID := ulid.Make().String()
	var journaled *database.OperationChange
	refused := false
	updated, err := store.ModifyBook(bookID, func(b *database.Book) error {
		refused = true
		if rbfFilePathKey(b.FilePath) != rbfFilePathKey(oldPath) {
			return errRBFBookPathChanged
		}
		change := &database.OperationChange{ID: changeID, OperationID: opID, BookID: b.ID,
			ChangeType: undo.ChangeTypeBookPathUpdate, FieldName: "file_path", OldValue: b.FilePath, NewValue: newPath}
		if err := database.RecordOperationChange(store, change); err != nil {
			return fmt.Errorf("journal the book's path: %w", err)
		}
		journaled, refused = change, false
		b.FilePath = newPath
		return nil
	})
	if err == nil && updated != nil {
		return nil
	}
	if err == nil {
		err, refused = errors.New("the book vanished before the write"), true
	}
	if refused {
		err = errors.Join(err, rbfVoidJournal(store, journaled))
	}
	return err
}

// rbfJournaledBookPath returns the standing move of the book's file_path that
// went with the row change c in the same run, or nil.
func rbfJournaledBookPath(changes []*database.OperationChange, c *database.OperationChange, oldPath string) *database.OperationChange {
	for _, p := range changes {
		if p.ChangeType == undo.ChangeTypeBookPathUpdate && p.FieldName == "file_path" && !p.Voided && p.RevertedAt == nil &&
			p.BookID == c.BookID && p.NewValue == c.NewValue && rbfFilePathKey(p.OldValue) == rbfFilePathKey(oldPath) {
			return p
		}
	}
	return nil
}
