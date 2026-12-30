// file: internal/fileops/book_file_hash_recorder.go
// guid: 8e2d4b17-3c95-4f60-a1d8-6b7e9c2f0a43

package fileops

import (
	"context"
	"errors"

	"github.com/falkcorp/audiobook-organizer/internal/booklock"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/filehash"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// BookFileHashRecorder finds the book_file row that owns a path and records a
// write's hashes on it. It is what a byte-rewriting caller that knows only the
// file's path needs to keep the row's file_hash describing the bytes on disk.
type BookFileHashRecorder interface {
	database.BookFileHashUpdater
	GetBookFileByPath(filePath string) (*database.BookFile, error)
}

// BookFileRowAtPath is the row the book_file_path index names for path (nil
// when none does), live or retired.
//
// A retired version's row still names its file and still holds the path's
// single-slot index entry, and a rewrite of that file changes the bytes the row
// describes: the hash it carries is what recognises the content later (the
// scanner's retired-content check reads it), so it is kept true like a live
// row's. The live-only getter answers nil for such a path, and the rewrite would
// leave the retired row describing bytes that are gone.
//
// Recording is best effort, so a store that cannot read retired rows (one that
// does not resolve to a database.RetiredBookFileReader) falls back to the
// live-only lookup rather than failing: the live row's hashes are still
// recorded, as they were before retired rows existed. This is the one
// include-retired helper that fails open, so nothing that gates a write may call
// it.
func BookFileRowAtPath(store BookFileHashRecorder, path string) (*database.BookFile, error) {
	row, err := database.BookFileByPathIncludingRetired(store, path)
	if errors.Is(err, database.ErrRetiredReaderUnavailable) {
		return store.GetBookFileByPath(path)
	}
	return row, err
}

// HoldRewriteOwner locks the book owning path before a maintenance rewrite.
// A nil release means the owner disappeared while waiting. A nil row with
// a release means an untracked file: rewrite without any database updates.
// Look up retired versions too, and never take a book lock under a path lock.
func HoldRewriteOwner(ctx context.Context, store BookFileHashRecorder, path string) (row *database.BookFile, release func(), err error) {
	if store == nil {
		return nil, func() {}, nil
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		row, err = database.BookFileByPathIncludingRetired(store, path)
		if err != nil {
			return nil, nil, err
		}
		if row == nil {
			return nil, func() {}, nil
		}
		if row.BookID == "" {
			return nil, nil, errors.New("file row has no book owner")
		}
		release, err = booklock.Hold(ctx, row.BookID)
		if err != nil {
			return nil, nil, err
		}
		fresh, err := database.BookFileByPathIncludingRetired(store, path)
		if err != nil || fresh == nil {
			release()
			return nil, nil, err
		}
		if fresh.BookID != row.BookID {
			release()
			continue
		}
		if reader, ok := store.(interface {
			GetBookByID(string) (*database.Book, error)
		}); ok {
			b, err := reader.GetBookByID(row.BookID)
			if err != nil || b == nil {
				release()
				return nil, nil, err
			}
		}
		return fresh, release, nil
	}
}

// HashOptionsForPath returns the WriteTagsSafe options that record a write's
// hashes on the book_file row at path, or zero options when there is no row.
//
// The row is the one the book_file_path index names (BookFileRowAtPath: live or
// retired). That index holds one reference per path, and the lookup checks the
// row's FilePath against path, so a CRC collision reads as "no row" rather than
// as another file's row. It is also the index the scanner's upsert matches on,
// so the row whose hash is updated here is the row the next rescan compares
// against.
//
// A lookup error is logged at Warn and the write goes ahead without recording:
// the tag write is what the caller asked for, and a stale hash costs one
// re-read on the next scan, where the replaced-file probe keeps the audio data
// of a file whose length did not change.
func HashOptionsForPath(store BookFileHashRecorder, path string) WriteTagsSafeOptions {
	if store == nil || path == "" {
		return WriteTagsSafeOptions{}
	}
	row, err := BookFileRowAtPath(store, path)
	if err != nil {
		logger.New("fileops").Warn("book_file lookup failed; this write will not update the row's hashes: path=%s error=%v",
			logger.SanitizeLogValue(path), err)
		return WriteTagsSafeOptions{}
	}
	if row == nil {
		return WriteTagsSafeOptions{}
	}
	return WriteTagsSafeOptions{BookFileID: row.ID, Store: store}
}

// RecordRewrite runs rewrite, which replaces the file at path by some means
// other than WriteTagsSafe (an ffmpeg remux or transcode, the AtomicParsley/eyeD3/metaflac tag writers),
// and records the new bytes' hashes on the book_file row at path: the sampled
// digest before and after, the whole-file SHA-256 after and the new size --
// what WriteTagsSafe records. With no store, or no row at path, it only runs
// rewrite. A hashing or recording failure is logged at Warn and not returned:
// the rewrite has already happened, and a stale hash costs one re-read on the
// next scan.
func RecordRewrite(store BookFileHashRecorder, path string, rewrite func() error) error {
	opts := HashOptionsForPath(store, path)
	if opts.BookFileID == "" || opts.Store == nil {
		return rewrite()
	}
	pre, err := filehash.BookFileHash(path)
	if err != nil {
		pre = ""
		logger.New("fileops").Warn("pre-rewrite identity hash not computed; original_file_hash left as is: path=%s error=%v",
			logger.SanitizeLogValue(path), err)
	}
	if err := rewrite(); err != nil {
		return err
	}
	_ = recordHashes(opts.Store, opts.BookFileID, pre, path)
	return nil
}

// RecordCurrentHashes records the hashes of the bytes now at path on book_file
// id: file_hash (the sampled digest), file_size and post_metadata_hash (the
// whole-file SHA-256). original_file_hash is left as stored. It is for a write whose
// by-path lookup could not find the row because the row named another path at
// the time: the organizer tags the library copy of a protected source before
// it repoints the row to that copy. Failures are logged at Warn and returned.
func RecordCurrentHashes(store database.BookFileHashUpdater, id, path string) error {
	if store == nil || id == "" {
		return nil
	}
	return recordHashes(store, id, "", path)
}

// recordHashes hashes the bytes at path and records them on row id, with pre
// as the pre-write sampled digest ("" leaves original_file_hash as stored).
func recordHashes(store database.BookFileHashUpdater, id, pre, path string) error {
	log := logger.New("fileops")
	post, postErr := filehash.BookFileHash(path)
	if postErr != nil {
		post = ""
		log.Warn("identity hash not computed after a rewrite; file_hash left unchanged: path=%s error=%v",
			logger.SanitizeLogValue(path), postErr)
	}
	full, size, fullErr := ComputeFileHashAndSize(path)
	if fullErr != nil {
		full, size = "", 0
		log.Warn("SHA-256 not computed after a rewrite: path=%s error=%v", logger.SanitizeLogValue(path), fullErr)
	}
	if err := updateHashesAtPath(store, id, path, pre, full, post, size); err != nil {
		log.Warn("hash columns not updated after a rewrite; the file was written: book_file_id=%s path=%s error=%v",
			logger.SanitizeLogValue(id), logger.SanitizeLogValue(path), err)
		return err
	}
	return postErr
}

// updateHashesAtPath records one write's hashes on row id and on every other
// row, live or retired, that names the file at path. Several books can list the
// same file and a write changes the bytes all their rows describe, but the
// by-path index names only one row; the others used to keep the hash of bytes
// that were gone, which reads as a replaced file, and no later scan corrected
// them.
//
// The returned error is row id's. The other rows are best effort, like all
// hash recording: a store that cannot list the rows at a path, or an update
// that fails, is logged at Warn and leaves those rows as they were.
func updateHashesAtPath(store database.BookFileHashUpdater, id, path, pre, full, post string, size int64) error {
	err := store.UpdateBookFileHashes(id, pre, full, post, size)

	lister, ok := database.AsCapability[interface {
		BookFilesAtPath(path string) ([]database.BookFile, error)
	}](store)
	if !ok {
		return err
	}
	log := logger.New("fileops")
	rows, lerr := lister.BookFilesAtPath(path)
	if lerr != nil {
		log.Warn("other book_file rows of a rewritten file not listed; any keep their old hashes: book_file_id=%s path=%s error=%v",
			logger.SanitizeLogValue(id), logger.SanitizeLogValue(path), lerr)
		return err
	}
	for i := range rows {
		if rows[i].ID == id {
			continue
		}
		if uerr := store.UpdateBookFileHashes(rows[i].ID, pre, full, post, size); uerr != nil {
			log.Warn("hash columns not updated on another row of a rewritten file: book_file_id=%s path=%s error=%v",
				logger.SanitizeLogValue(rows[i].ID), logger.SanitizeLogValue(path), uerr)
		}
	}
	return err
}
