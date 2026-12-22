// file: internal/organizer/book_path.go
// guid: e9cfd9e7-bb84-4787-b9a4-71a32982d780

package organizer

import (
	"io/fs"
	"path/filepath"
	"slices"
	"strings"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"
)

var bookPathLog = logger.New("organizer.book-path")

// BookPathStore answers who else uses a folder, for BookPathForFiles.
type BookPathStore interface {
	database.BookFilePathLookup
	LiveBookIDsAtPath(path string) ([]string, error)
}

// BookPathForFiles is the Book.FilePath of a book whose files just landed at
// landed (at least one path, in play order). rows are all of the book's
// book_file rows, already carrying their new paths.
//
//   - One file: that file. A folder would claim everything beside it.
//   - Several files: their common folder, else the first file's folder, but
//     only when it is below the library root and holds no other book.
//   - Otherwise the first file, the path the scanner gives a book that shares
//     its folder (see multiFileInPlaceRows).
//
// The files have already moved, so a lookup that fails cannot stop anything:
// the folder counts as shared, because a first-file path never claims another
// book's audio and a folder path can.
func BookPathForFiles(store BookPathStore, bookID string, landed []string, rows []database.BookFile) string {
	first := landed[0]
	own := map[string]bool{}
	for _, p := range landed {
		own[filepath.Clean(p)] = true
	}
	for i := range rows {
		if rows[i].FilePath != "" {
			own[filepath.Clean(rows[i].FilePath)] = true
		}
	}
	if len(own) == 1 {
		return first
	}
	root := filepath.Clean(libroot.Dir())
	for _, dir := range slices.Compact([]string{commonDir(landed), filepath.Dir(first)}) {
		if pathutil.IsWithin(root, dir) {
			continue // the library root or a folder above it
		}
		other, err := otherBookIn(store, bookID, dir, own)
		if err != nil {
			bookPathLog.Warn("book %s: could not check whether %s holds other books, using its first file as its path: %v",
				logger.SanitizeLogValue(bookID), logger.SanitizeLogValue(dir), err)
			return first
		}
		if other == "" {
			return dir
		}
		bookPathLog.Info("book %s: %s also holds %s of another book",
			logger.SanitizeLogValue(bookID), logger.SanitizeLogValue(dir), logger.SanitizeLogValue(other))
	}
	return first
}

// otherBookIn returns dir itself when another live book's path is dir, else the
// first file under dir that belongs to another book, else "". A file belongs to
// another book when that book has a row for it, Missing and trashed books
// included, or is a live row-less book whose path is the file. A file nobody
// tracks does not count: it is usually this book's own, not yet scanned.
func otherBookIn(store BookPathStore, bookID, dir string, own map[string]bool) (string, error) {
	taken := func(path string) (bool, error) {
		ids, err := store.LiveBookIDsAtPath(path)
		return slices.ContainsFunc(ids, func(id string) bool { return id != bookID }), err
	}
	if t, err := taken(dir); err != nil {
		return "", err
	} else if t {
		return dir, nil
	}
	audio := config.SupportedExtensionSet()
	other := ""
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() || own[p] || !audio.MatchPath(p) {
			return nil
		}
		held, err := database.BookFileRowsAtPathStrict(store, p)
		if err != nil {
			return err
		}
		found := slices.ContainsFunc(held, func(r database.BookFile) bool { return r.BookID != bookID })
		if !found && len(held) == 0 {
			if found, err = taken(p); err != nil {
				return err
			}
		}
		if found {
			other = p
			return fs.SkipAll
		}
		return nil
	})
	return other, err
}

// commonDir is the deepest folder holding every path.
func commonDir(paths []string) string {
	dir := filepath.Dir(paths[0])
	for _, p := range paths[1:] {
		for !strings.HasPrefix(p, strings.TrimSuffix(dir, "/")+"/") && dir != filepath.Dir(dir) {
			dir = filepath.Dir(dir)
		}
	}
	return dir
}
