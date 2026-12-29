// file: internal/scanner/replaced_trash.go
// guid: c6b3196b-68ab-4503-98fe-f1e4f4d8b2d0

package scanner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/falkcorp/audiobook-organizer/internal/bookfileaudio"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// A trashed book keeps its file rows until it is purged, so a different file put
// at such a path later was held back for as long as the book lay in the trash
// (issue 5903). A scan imports it when it is certainly other audio: a tag write
// changes a file's size, hash and time, never its length.

// otherAudioSeconds is the least difference in length that makes two files
// different audio. Two readings of one file can differ a little: a length in a
// header that a tagger rewrote, or a variable bit rate file read by another tool.
func otherAudioSeconds(recorded int) int { return max(30, recorded/100) }

func knownSeconds(d *int) int {
	if d == nil {
		return 0
	}
	return max(*d, 0)
}

// onlyTrashed reports a book in the trash that was not merged into another. The
// records of a merged one say where its audio went, so they stay as they are.
func onlyTrashed(b *database.Book) bool {
	return database.IsInTrash(b) && (b.MergedIntoBookID == nil || *b.MergedIntoBookID == "")
}

// releaseReplacedPaths takes the scanned paths of v from the trashed books that
// recorded them, when every file there is certainly other audio than recorded.
// The files are then nobody's, and the scan imports them as any new book.
//
// Each trashed book's row keeps its data and points at a path that does not
// exist, in a folder named after the book beside the old one: its audio is gone.
// So a restore brings back a book whose files are missing, not one that plays
// the new audio, and a purge deletes nothing.
//
// It is all or nothing. With one file that may be the recorded one, or a book
// with other files on disk, the files stay with the trash.
func releaseReplacedPaths(ctx context.Context, store scannerStore, v fileOwnershipVerdict) (bool, error) {
	if len(v.claims) == 0 || len(v.changedFiles) != len(v.claims) || len(v.claims) != v.trashedFiles {
		return false, nil
	}
	books := map[string]*database.Book{}
	rows := map[string][]database.BookFile{}
	for _, claims := range v.claims {
		for _, c := range claims {
			if c.duration == 0 {
				return false, nil
			}
			if _, seen := books[c.bookID]; seen {
				continue
			}
			b, err := store.GetBookByID(c.bookID)
			if err != nil {
				return false, fmt.Errorf("trashed book %s: %w", c.bookID, err)
			}
			if !onlyTrashed(b) {
				return false, nil
			}
			if rows[b.ID], err = store.GetBookFiles(b.ID); err != nil {
				return false, fmt.Errorf("files of trashed book %s: %w", b.ID, err)
			}
			for _, r := range rows[b.ID] {
				if _, scanned := v.claims[r.FilePath]; scanned || r.FilePath == "" {
					continue
				}
				if gone, err := pathGone(r.FilePath); err != nil || !gone {
					return false, err
				}
			}
			books[b.ID] = b
		}
	}
	// Measured last: it is the only costly step.
	for f, claims := range v.claims {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		now := database.BookFile{FilePath: f}
		bookfileaudio.EnsureDuration(&now, bookfileaudio.Known{}, defaultLog)
		length, known := now.DurationSec()
		if !known {
			return false, nil
		}
		for _, c := range claims {
			if diff := max(length-c.duration, c.duration-length); diff < otherAudioSeconds(c.duration) {
				return false, nil
			}
		}
	}
	for id, b := range books {
		if err := releasePaths(store, b, rows[id], v.claims); err != nil {
			return false, err
		}
		defaultLog.Info("scan: the files of trashed book %s were replaced by other audio, which is imported as a new book; the trashed book's files are marked missing", id)
	}
	return true, nil
}

var errNoLongerTrashed = errors.New("the book left the trash while its files were read; the next scan looks again")

// releasePaths moves b and its rows off the files. The book goes first, so a
// restore that comes in between is seen; the rows of a run that stops half way
// are moved by the next one.
func releasePaths(store scannerStore, b *database.Book, rows []database.BookFile, files map[string][]trashedClaim) error {
	aside := func(path string) string {
		return filepath.Join(filepath.Dir(path), ".replaced-"+b.ID, filepath.Base(path))
	}
	_, err := store.ModifyBook(b.ID, func(cur *database.Book) error {
		if !onlyTrashed(cur) {
			return errNoLongerTrashed
		}
		if _, scanned := files[cur.FilePath]; scanned {
			cur.FilePath = aside(cur.FilePath)
			return nil
		}
		// A book stored at its folder: the folder is the new book's now.
		for f := range files {
			if fi, err := os.Stat(cur.FilePath); err == nil && fi.IsDir() && filepath.Dir(f) == filepath.Clean(cur.FilePath) {
				cur.FilePath = filepath.Join(cur.FilePath, ".replaced-"+b.ID)
				return nil
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("trashed book %s: %w", b.ID, err)
	}
	for _, r := range rows {
		if _, scanned := files[r.FilePath]; !scanned {
			continue
		}
		_, err := store.ModifyBookFile(b.ID, r.ID, func(cur *database.BookFile) error {
			if cur.FilePath == r.FilePath {
				cur.FilePath, cur.Missing = aside(cur.FilePath), true
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("file %s of trashed book %s: %w", r.ID, b.ID, err)
		}
	}
	return nil
}
