// file: internal/scanner/relink_rows.go
// guid: 6f2c9e18-b7d4-4a05-93fe-c81a5d0b7e42

package scanner

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"
)

// The organizer-ID relink: a scanned file whose AUDIOBOOK_ORGANIZER_ID tag
// names a book stored at another path. A MOVE takes the book's path and its
// book_file rows to the new place (moveRowsWithRelink). A second COPY of the
// same file changes nothing: the book stays at its own file.

// errRootUnavailable: a path is not there, but neither is anything else of the
// configured folder it lies in.
var errRootUnavailable = errors.New("its library or import folder is empty or cannot be read; it may not be mounted")

// pathGone reports whether path does not exist. Any other stat error is
// returned: a share that blinked is not a file that moved. A share that is not
// mounted leaves an empty folder behind, where every path reads as "does not
// exist", so a path under a configured folder is gone only while that folder
// has something in it.
func pathGone(path string) (bool, error) {
	_, err := os.Stat(path)
	switch {
	case err == nil:
		return false, nil
	case !errors.Is(err, fs.ErrNotExist):
		return false, err
	}
	if root := configuredRootOf(path); root != "" && !hasEntries(root) {
		return false, fmt.Errorf("%s: %w", root, errRootUnavailable)
	}
	return true, nil
}

// flaggedGone reports whether the file of a row flagged missing is gone. The
// flag alone does not say so: it stays on a row whose file is back, and a book
// then took a second copy of that file as new audio (2026-12-27, 1,592 rows). A
// path that cannot be read counts as gone, as the flag says.
func flaggedGone(missing bool, path string) bool {
	if !missing {
		return false
	}
	_, err := os.Stat(path)
	return err != nil
}

// configuredRootOf is the deepest library, iTunes or import folder path lies
// in, or "".
func configuredRootOf(path string) string {
	candidates := config.ConfiguredScanRoots()
	if svc := roots.Installed(); svc != nil {
		if paths, err := svc.List(context.Background()); err == nil {
			for _, ip := range paths {
				candidates = append(candidates, ip.Path)
			}
		}
	}
	best := ""
	for _, r := range candidates {
		if r = filepath.Clean(r); r != "." && len(r) > len(best) && pathutil.IsWithin(path, r) {
			best = r
		}
	}
	return best
}

func hasEntries(dir string) bool {
	f, err := os.Open(dir)
	if err != nil {
		return false
	}
	defer f.Close()
	names, _ := f.Readdirnames(1)
	return len(names) > 0
}

// relinkIsMove decides whether scanned, whose tag names stored, is that book's
// file at a new place (true) or a second copy of it (false). It is a move when:
//   - the stored path is empty or no longer exists;
//   - the stored path is the folder holding the scanned file, so both name the
//     same book in the same place;
//   - the book's own rows are on the scanned files and none is at the stored
//     path: an earlier scan pointed the book at a copy, and this puts it back
//     on the file its rows describe;
//   - the stored path is a folder that is still there, but every file the book
//     had in it is gone.
func relinkIsMove(store scannerStore, stored *database.Book, scanned *Book) (bool, error) {
	if stored.FilePath == "" {
		return true, nil
	}
	gone, err := pathGone(stored.FilePath)
	if err != nil {
		return false, fmt.Errorf("stored path of book %s: %w", stored.ID, err)
	}
	if gone || pathutil.IsWithin(scanned.FilePath, stored.FilePath) {
		return true, nil
	}
	files, err := scannedFilesOf(scanned)
	if err != nil {
		return false, err
	}
	rows, err := store.GetBookFiles(stored.ID)
	if err != nil {
		return false, fmt.Errorf("book_files of %s: %w", stored.ID, err)
	}
	onScanned, emptied := false, false
	for _, r := range rows {
		if r.FilePath == "" || r.Retired {
			continue
		}
		if pathutil.IsWithin(r.FilePath, stored.FilePath) {
			gone, err := pathGone(r.FilePath)
			if err != nil {
				return false, fmt.Errorf("book_file %s: %w", r.ID, err)
			}
			if !gone {
				return false, nil
			}
			emptied = true
			continue
		}
		onScanned = onScanned || slices.Contains(files, r.FilePath)
	}
	return onScanned || emptied, nil
}

// pathStays reports that a scan of the file or folder at scanned leaves the
// path of its book, stored, as it is. A folder stays while it holds the scanned
// files or a file the book has a row for; a file, while the book has a row for
// it. A file it has none for is a copy an earlier scan pointed the book at, and
// the path goes back to the recorded one (relinkIsMove).
//
// Until 2026-12-26 a folder that also held another book's files was replaced by
// the first file the scan read in it, whatever number of files the book had.
func pathStays(store scannerStore, stored *database.Book, scanned string) (bool, error) {
	if stored.FilePath == "" || stored.FilePath == scanned {
		return false, nil
	}
	info, err := os.Stat(stored.FilePath)
	if err != nil {
		if gone, gerr := pathGone(stored.FilePath); gerr != nil || !gone {
			return false, fmt.Errorf("stored path of book %s: %w", stored.ID, errors.Join(err, gerr))
		}
		return false, nil
	}
	if info.IsDir() && pathutil.IsWithin(scanned, stored.FilePath) {
		return true, nil
	}
	rows, err := store.GetBookFiles(stored.ID)
	if err != nil {
		return false, fmt.Errorf("book_files of %s: %w", stored.ID, err)
	}
	for _, r := range rows {
		if r.FilePath == "" || r.Retired || !pathutil.IsWithin(r.FilePath, stored.FilePath) {
			continue
		}
		if !info.IsDir() {
			return true, nil
		}
		if gone, err := pathGone(r.FilePath); err != nil {
			return false, fmt.Errorf("book_file %s: %w", r.ID, err)
		} else if !gone {
			return true, nil
		}
	}
	return false, nil
}

// keepFileIdentity puts back what describes the file at the stored path.
func keepFileIdentity(cur, stored *database.Book) {
	cur.FilePath, cur.Format, cur.FileHash, cur.FileSize = stored.FilePath, stored.Format, stored.FileHash, stored.FileSize
	cur.OriginalFileHash, cur.OrganizedFileHash, cur.Duration = stored.OriginalFileHash, stored.OrganizedFileHash, stored.Duration
}

// moveRowsWithRelink points bookID's rows whose file is gone at the scanned
// files the book moved to. A book with one row and one scanned file pairs them
// whatever the names; otherwise a row pairs with the one scanned file of the
// same name. A file any row already holds is never taken, and a row with no
// counterpart keeps its path. Without this the rows stay on the old path for
// good: createBookFilesForBookWithAudio stops at a book that has rows.
//
// The scan calls it before the book's own path is written, so a run cut off
// between the two leaves rows the next scan's relink still finds.
func moveRowsWithRelink(bookID string, files []string) error {
	store := getStore()
	rows, err := store.GetBookFiles(bookID)
	if err != nil {
		return fmt.Errorf("book_files of %s: %w", bookID, err)
	}
	var dead []database.BookFile
	for _, r := range rows {
		if r.FilePath == "" {
			continue
		}
		gone, err := pathGone(r.FilePath)
		if err != nil {
			return fmt.Errorf("book_file %s: %w", r.ID, err)
		}
		if gone {
			dead = append(dead, r)
		}
	}
	if len(dead) == 0 {
		return nil
	}
	deadByName := map[string][]database.BookFile{}
	for _, r := range dead {
		name := filepath.Base(r.FilePath)
		deadByName[name] = append(deadByName[name], r)
	}
	filesByName := map[string]int{}
	for _, f := range files {
		filesByName[filepath.Base(f)]++
	}
	moved := 0
	for _, f := range files {
		var row database.BookFile
		name := filepath.Base(f)
		switch {
		case len(rows) == 1 && len(files) == 1:
			row = dead[0]
		case filesByName[name] == 1 && len(deadByName[name]) == 1:
			row = deadByName[name][0]
		default:
			continue
		}
		held, err := database.BookFileRowsAtPathForWrite(store, f)
		if err != nil {
			return fmt.Errorf("book_file lookup for %s: %w", f, err)
		}
		if len(held) > 0 {
			continue
		}
		if _, err := store.ModifyBookFile(bookID, row.ID, func(cur *database.BookFile) error {
			if cur.FilePath != row.FilePath {
				return database.ErrSkipBookFileWrite
			}
			cur.FilePath, cur.Missing = f, false
			return nil
		}); err != nil {
			return fmt.Errorf("move book_file %s to %s: %w", row.ID, f, err)
		}
		moved++
	}
	if moved < len(dead) {
		defaultLog.Warn("organizer-ID relink: %d of %d book_file rows of book %s with no file on disk could not be matched to the scanned files",
			len(dead)-moved, len(dead), logger.SanitizeLogValue(bookID))
	}
	return nil
}
