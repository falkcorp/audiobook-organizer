// file: internal/books/store/pebble_store_book_path_owner.go
// guid: 5d8a2f41-7c3e-4b96-a1d0-9e6b3c7f2a18

package store

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/cockroachdb/pebble/v2"

	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

var bookPathOwnerLog = logger.New("database.book-path-owner")

// bookPathKey is the single-valued book:path:<path> lookup key that
// GetBookByFilePath reads.
func bookPathKey(path string) []byte {
	return []byte("book:path:" + path)
}

// bookPathKeyHeldByOther reports the id of a book other than id that
// book:path:<path> currently names and that still owns it: its row exists,
// is not retired (trashed, or merged into another book), and its FilePath is
// still path. A key naming a gone, retired or moved-away book is stale and does
// not hold the path. Until 2026-12-27 a merged-away book held it, so a live book
// moved onto that path was never what GetBookByFilePath returned.
//
// A row that cannot be decoded is treated as a live owner: the caller then
// leaves the key alone, which loses nothing, where overwriting it would take
// another book's lookup key on a guess.
func (p *PebbleStore) bookPathKeyHeldByOther(path, id string) (string, error) {
	value, closer, err := p.db.Get(bookPathKey(path))
	if errors.Is(err, pebble.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read path key %q: %w", path, err)
	}
	owner := string(value)
	closer.Close()
	if owner == id || owner == "" {
		return "", nil
	}
	row, closer, err := p.db.Get([]byte("book:" + owner))
	if errors.Is(err, pebble.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read book %s holding path key %q: %w", owner, path, err)
	}
	var r bookAtPathRow
	decErr := json.Unmarshal(row, &r)
	closer.Close()
	if decErr != nil {
		return owner, nil
	}
	if r.FilePath != path || retiredRow(r.MarkedForDeletion, r.MergedIntoBookID) {
		return "", nil
	}
	return owner, nil
}

// setBookPathKeyIfFree stages book:path:<path> -> id unless another live
// book owns that key (bookPathKeyHeldByOther). The key is single-valued, so
// before this check the last writer took it, and a create or move onto an
// occupied path silently re-pointed every GetBookByFilePath caller (scanner,
// organizer collision checks, iTunes import, autoscan) at the newcomer.
//
// When the key is held, nothing is staged and the newcomer is reachable only
// through the multi-valued book_atpath index (LiveBookIDsAtPath), which the
// caller writes unconditionally. The alternative, refusing the write, was not
// chosen: CreateBook and UpdateBook are called by every scan and import, and
// a refused create loses the book where a skipped key loses only a shortcut.
//
// Check-then-set, not atomic: two writers racing onto one free path can still
// both see it free. Closing that needs a store-wide path lock.
func (p *PebbleStore) setBookPathKeyIfFree(batch *GatedBatch, path, id string) error {
	owner, err := p.bookPathKeyHeldByOther(path, id)
	if err != nil {
		return err
	}
	if owner != "" {
		bookPathOwnerLog.Warn("book %s moved onto path %q, whose lookup key belongs to live book %s; key left with %s",
			id, logger.SanitizeLogValue(path), owner, owner)
		return nil
	}
	return batch.Set(bookPathKey(path), []byte(id), nil)
}

// currentBookAtPath returns the first visible book, in id order, that sits at
// path and is not retired, else the first hidden one, or nil. It serves
// GetBookByFilePath when the single-valued key does not name a visible book: the
// key keeps naming a book that was hidden, merged away or trashed after it took
// the path, and it is deleted when its owner leaves a path another book also
// sits at.
//
// It answers only from the book_atpath index. Before that index is built the
// alternative is a scan of every book row, which a per-file lookup cannot pay,
// so the result is nil and the caller keeps the key's answer.
func (p *PebbleStore) currentBookAtPath(path string) (*Book, error) {
	built, err := p.bookAtPathIndexBuilt()
	if err != nil || !built {
		return nil, err
	}
	ids, err := p.bookIDsAtPathIndex(path, false)
	if err != nil {
		return nil, err
	}
	var hidden *Book
	for _, id := range ids {
		b, err := p.GetBookByID(id)
		if err != nil {
			return nil, fmt.Errorf("read book %s at path %q: %w", id, path, err)
		}
		if b == nil || b.IsRetired() || b.FilePath != path {
			continue
		}
		if EffectiveIsPrimaryVersion(b.IsPrimaryVersion) {
			return b, nil
		}
		if hidden == nil {
			hidden = b
		}
	}
	return hidden, nil
}

// deleteBookPathKeyIfOwned stages a delete of book:path:<path> only when the
// key still names id (compare-and-delete). A book leaving a path, by a move
// or a delete, used to delete the key unconditionally, so leaving a path that
// another book had since taken erased that book's lookup key.
func (p *PebbleStore) deleteBookPathKeyIfOwned(batch *GatedBatch, path, id string) error {
	if err := p.deleteKeyIfValueIs(batch, bookPathKey(path), id); err != nil {
		return fmt.Errorf("path key %q: %w", path, err)
	}
	return nil
}

// deleteKeyIfValueIs stages a delete of the single-valued index key only when
// it still holds id (compare-and-delete). The path index keeps ONE owner per
// key, last writer wins, so two books at one path share a key, and a book
// leaving it by a move or a delete must not erase the lookup key of the other
// book that now owns it. (The file-hash indexes had the same shape and were
// replaced by per-book keys, pebble_store_book_hash_index.go, because a
// compare-and-delete cannot fix a key that can only name one of its holders.)
//
// Check-then-delete, not atomic: a writer that takes the key between the read
// and the commit still loses its entry. Closing that needs a store-wide lock
// on the key.
func (p *PebbleStore) deleteKeyIfValueIs(batch *GatedBatch, key []byte, id string) error {
	value, closer, err := p.db.Get(key)
	if errors.Is(err, pebble.ErrNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read index key %q: %w", key, err)
	}
	owned := string(value) == id
	closer.Close()
	if !owned {
		return nil
	}
	return batch.Delete(key, nil)
}
