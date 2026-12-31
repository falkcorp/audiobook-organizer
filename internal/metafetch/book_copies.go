// file: internal/metafetch/book_copies.go
// guid: d3398086-8b26-46f3-8ef2-f6e3a3243563

package metafetch

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// Which file is the book's (issue 6069).
//
// A book with one file record can have a file_path that names another file, and
// both can exist. The RECORDED file is the book's: it is what listeners are
// played and what the repairs read. The file at file_path is a second copy of
// it. Until 2026-12-30 the write-back wrote only the second copy and still
// counted the book as written, so the recorded file kept its old tags for good.
//
//   - whoever reads the book's file reads RecordedFile;
//   - whoever writes it writes every one of FilesToWrite.

// pathOwners says which books record a file.
type pathOwners interface {
	BookFilesAtPath(path string) ([]database.BookFile, error)
}

// presentRows is rows without the ones marked missing or naming no file.
func presentRows(rows []database.BookFile) []database.BookFile {
	var out []database.BookFile
	for i := range rows {
		if !rows[i].Missing && rows[i].FilePath != "" {
			out = append(out, rows[i])
		}
	}
	return out
}

// RecordedFile is the one file to read for a book: its only present record's,
// or book.FilePath when that record's file is not on disk, or when the book has
// no present record or several.
func RecordedFile(book *database.Book, rows []database.BookFile) string {
	active := presentRows(rows)
	if len(active) != 1 {
		return book.FilePath
	}
	if _, err := os.Stat(active[0].FilePath); err != nil {
		return book.FilePath
	}
	return active[0].FilePath
}

// FilesToWrite is every file a write to book must reach, the recorded one
// first. rows are all of the book's records.
//
// Several present records: those files. At most one:
//
//   - file_path is a folder: the recorded file, and nothing else in the folder.
//     Until 2026-12-22 every audio file in it got this book's tags, and two
//     books sharing a folder rewrote each other's files on every write-back.
//     With no records at all, the folder's files, less those another book or a
//     retired version records. With only missing records it is an error, because
//     which files are the book's is not known;
//   - file_path is another file than the recorded one: both, unless another
//     book or a retired version records the second. One that is gone from disk
//     is left out while the other is there.
//
// An owner lookup that fails is an error: "could not tell" is not "nobody's".
func FilesToWrite(db pathOwners, book *database.Book, rows []database.BookFile) ([]string, error) {
	active := presentRows(rows)
	if len(active) > 1 {
		out := make([]string, len(active))
		for i := range active {
			out[i] = active[i].FilePath
		}
		return out, nil
	}
	fi, statErr := os.Stat(book.FilePath)
	if statErr == nil && fi.IsDir() {
		return folderFiles(db, book, rows, active)
	}
	if len(active) == 0 || active[0].FilePath == book.FilePath {
		return []string{book.FilePath}, nil
	}
	recorded := active[0].FilePath
	if statErr != nil && os.IsNotExist(statErr) {
		return []string{recorded}, nil
	}
	if _, err := os.Stat(recorded); os.IsNotExist(err) {
		return []string{book.FilePath}, nil
	}
	if sameTarget(recorded, book.FilePath) {
		return []string{recorded}, nil
	}
	free, err := ownsOrFree(db, book, book.FilePath)
	if err != nil {
		return nil, err
	}
	if !free {
		return []string{recorded}, nil
	}
	return []string{recorded, book.FilePath}, nil
}

// folderFiles is FilesToWrite for a book whose path is a folder and that has at
// most one present record.
func folderFiles(db pathOwners, book *database.Book, rows, active []database.BookFile) ([]string, error) {
	switch {
	case len(active) == 1:
		return []string{active[0].FilePath}, nil
	case len(rows) > 0:
		return nil, fmt.Errorf("write-back for book %s: its path is a folder and all %d of its recorded files are missing", book.ID, len(rows))
	}
	var files []string
	for _, f := range AudioFilesInDir(book.FilePath) {
		free, err := ownsOrFree(db, book, f)
		if err != nil {
			return nil, err
		}
		if free {
			files = append(files, f)
		}
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("write-back for book %s: its path is a folder with no audio file of its own", book.ID)
	}
	return files, nil
}

// ownsOrFree reports whether no other book, and no retired version, records f.
func ownsOrFree(db pathOwners, book *database.Book, f string) (bool, error) {
	held, err := db.BookFilesAtPath(f)
	if err != nil {
		return false, fmt.Errorf("write-back for book %s: could not check which book owns %s: %w", book.ID, f, err)
	}
	i := slices.IndexFunc(held, func(r database.BookFile) bool { return r.Retired || r.BookID != book.ID })
	if i < 0 {
		return true, nil
	}
	writeBackLog.Info("write-back for book %s leaves %s alone: it is recorded on book %s (retired version: %t)",
		logger.SanitizeLogValue(book.ID), logger.SanitizeLogValue(f), logger.SanitizeLogValue(held[i].BookID), held[i].Retired)
	return false, nil
}

// sameTarget reports whether two paths lead to one directory entry, one being a
// symlink to the other. Two hard links are two entries: a tag write replaces
// only the one it is given.
func sameTarget(a, b string) bool {
	ra, errA := filepath.EvalSymlinks(a)
	rb, errB := filepath.EvalSymlinks(b)
	return errA == nil && errB == nil && ra == rb
}
