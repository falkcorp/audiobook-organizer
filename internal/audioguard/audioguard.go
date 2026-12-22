// file: internal/audioguard/audioguard.go
// guid: 7eeaf8c0-fdd6-4815-8388-76868ad661d6

// Package audioguard holds the two questions every job that merges, trashes or
// combines books must ask before it retires one, so each job does not answer
// them (or forget them) on its own:
//
//   - Is this book long enough to be a whole book? A chapter or a leftover may be
//     folded into another book; a novel may not. (MaybeWholeBook)
//   - Would its audio still be findable afterwards? (Unrecorded, NotHeldBy, and
//     NotOnDisk for the copy that is kept)
//
// They exist because of what jobs without them did: on 2026-10-08 and
// 2026-12-16 a repair folded hundreds of novels into rows that were an author's
// whole folder, and on 2026-12-22 about 7,000 live books turned out to have file
// records naming only old paths while their audio sat at the book's own path. A
// job that looks at file records alone sees such a book as empty.
package audioguard

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"github.com/falkcorp/audiobook-organizer/internal/audioext"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// UnknownBytesPerSec sizes up audio whose length was never recorded: 32 kbps,
// about the lowest rate speech is sold at. Audio that would reach a limit at
// this rate may be that long. A shorter file at a high rate is held too; that
// costs a look, not a book.
const UnknownBytesPerSec = 4000

// MaybeWholeBook says why audio of sec seconds (0 or less: unknown) and size
// bytes may be a whole book given limitSec, the longest a chapter runs. ""
// means it is short enough to be a piece of one.
func MaybeWholeBook(sec int, size int64, limitSec int) string {
	switch {
	case limitSec <= 0:
		return ""
	case sec >= limitSec:
		return fmt.Sprintf("runs %s, too long for a chapter (limit %s): it may be a whole book", hours(sec), hours(limitSec))
	case sec <= 0 && size >= int64(limitSec)*UnknownBytesPerSec:
		return fmt.Sprintf("has no recorded length and is %d MB, so it may be a whole book", size/(1024*1024))
	}
	return ""
}

func hours(sec int) string { return fmt.Sprintf("%dh%02dm", sec/3600, sec%3600/60) }

// Total is the summed length and size of files. The length is 0 (unknown) when
// any of them has none: a sum over the rest would pass a book whose long files
// were never probed off as short.
func Total(files []database.BookFile) (sec int, size int64) {
	known := true
	for i := range files {
		s, ok := files[i].DurationSec()
		known = known && ok && s > 0
		sec += s
		size += files[i].FileSize
	}
	if !known {
		return 0, size
	}
	return sec, size
}

// errNoLookup: the store cannot say which rows name a path.
var errNoLookup = errors.New("the store has no book_file path lookup")

// UnrecordedAudioError refuses to retire a book whose audio is on disk with no
// book_file row naming it: retiring the book drops the only pointer to it.
type UnrecordedAudioError struct {
	BookID string
	Path   string
}

func (e *UnrecordedAudioError) Error() string {
	return fmt.Sprintf("book %s has audio at %s that no file record names, so retiring the book would lose it; reconnect the book to its file first", e.BookID, e.Path)
}

// CheckRecorded is Unrecorded as a refusal: an *UnrecordedAudioError when b's
// audio is on disk and nothing names it, the lookup's error when that cannot be
// told, else nil.
func CheckRecorded(store any, b *database.Book, rows []database.BookFile) error {
	path, err := Unrecorded(store, b, rows)
	if err != nil {
		return fmt.Errorf("could not tell whether the audio of book %s is on record: %w", b.ID, err)
	}
	if path != "" {
		return &UnrecordedAudioError{BookID: b.ID, Path: path}
	}
	return nil
}

// Unrecorded returns the path of audio that only b's own file_path leads to, or
// "" when there is none. rows are b's book_file rows.
//
//   - file_path is a file on disk and no row of any book names it.
//   - file_path is a folder, none of b's rows is on disk, and the folder holds
//     an audio file no row names. (With a row on disk the folder is only where
//     the recorded files live.)
//
// A path that is not on disk is nothing to lose. Any other stat or lookup error
// is returned, and the caller must refuse: "could not tell" is not "recorded".
// store needs database.BookFilePathLookup only when there is audio to look up.
func Unrecorded(store any, b *database.Book, rows []database.BookFile) (string, error) {
	if b == nil || b.FilePath == "" {
		return "", nil
	}
	fi, err := os.Stat(b.FilePath)
	if gone(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if fi.Mode().IsRegular() {
		return unnamed(store, b.FilePath)
	}
	if !fi.IsDir() {
		return "", nil
	}
	for i := range rows {
		if rows[i].FilePath == "" {
			continue
		}
		_, err := os.Stat(rows[i].FilePath)
		if err == nil {
			return "", nil
		}
		if !gone(err) {
			return "", err
		}
	}
	entries, err := os.ReadDir(b.FilePath)
	if err != nil {
		return "", err
	}
	exts := audioext.DefaultSet()
	for _, e := range entries {
		if !e.Type().IsRegular() || !exts.MatchPath(e.Name()) {
			continue
		}
		p, err := unnamed(store, filepath.Join(b.FilePath, e.Name()))
		if p != "" || err != nil {
			return p, err
		}
	}
	return "", nil
}

// NotOnDisk says why the audio b's records describe is not known to be what is
// on disk, or "" when every file they name is there at its recorded size. A
// record alone is not a copy: a file that is gone, or one another book's audio
// has replaced, still has a row with the old hash and length. A row with no
// recorded size is checked for presence only, and a book with no rows has
// nothing to show.
func NotOnDisk(b *database.Book, rows []database.BookFile) string {
	return NotOnDiskWithin(b, rows, 0)
}

// NotOnDiskWithin is NotOnDisk for a check that removes nothing: a file may
// differ from its recorded size by up to slack bytes, which is what a tag write
// that never updated the record leaves behind.
func NotOnDiskWithin(b *database.Book, rows []database.BookFile, slack int64) string {
	if len(rows) == 0 {
		return fmt.Sprintf("book %s has no file on record", b.ID)
	}
	for i := range rows {
		fi, err := os.Stat(rows[i].FilePath)
		switch {
		case err != nil:
			return fmt.Sprintf("a file book %s records could not be read on disk: %v", b.ID, err)
		case !fi.Mode().IsRegular():
			return fmt.Sprintf("book %s records %s, which is not a file", b.ID, rows[i].FilePath)
		case rows[i].FileSize > 0 && max(fi.Size()-rows[i].FileSize, rows[i].FileSize-fi.Size()) > slack:
			return fmt.Sprintf("%s is %d bytes on disk and %d on record, so it may hold other audio", rows[i].FilePath, fi.Size(), rows[i].FileSize)
		}
	}
	return ""
}

func unnamed(store any, path string) (string, error) {
	lk, ok := database.AsCapability[database.BookFilePathLookup](store)
	if !ok {
		return "", errNoLookup
	}
	at, err := database.BookFileRowsAtPathForWrite(lk, path)
	if err != nil || len(at) > 0 {
		return "", err
	}
	return path, nil
}

func gone(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// NotHeldBy says which audio of b the book keep does not hold, or "" when keep
// holds all of it. Held means keep or a row of it names the same path, or a row
// carries the same content hash. Every row of b counts, also one marked missing (a volume
// that is down is not a file that is gone), and so does b's own file_path when
// it is a file on disk that none of b's rows names.
func NotHeldBy(b *database.Book, rows []database.BookFile, keep *database.Book, keepRows []database.BookFile) string {
	paths := map[string]bool{}
	hashes := map[string]bool{}
	if keep != nil && keep.FilePath != "" {
		paths[keep.FilePath] = true
	}
	for i := range keepRows {
		paths[keepRows[i].FilePath] = true
		for _, h := range contentHashes(&keepRows[i]) {
			hashes[h] = true
		}
	}
	own := map[string]bool{}
	for i := range rows {
		own[rows[i].FilePath] = true
		held := paths[rows[i].FilePath]
		for _, h := range contentHashes(&rows[i]) {
			held = held || hashes[h]
		}
		if !held {
			return rows[i].FilePath
		}
	}
	if b != nil && b.FilePath != "" && !own[b.FilePath] && !paths[b.FilePath] && isFile(b.FilePath) {
		return b.FilePath
	}
	return ""
}

func isFile(p string) bool {
	if p == "" {
		return false
	}
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular()
}

func contentHashes(f *database.BookFile) []string {
	var out []string
	for _, h := range []string{f.FileHash, f.OriginalFileHash} {
		if h != "" {
			out = append(out, h)
		}
	}
	return out
}
