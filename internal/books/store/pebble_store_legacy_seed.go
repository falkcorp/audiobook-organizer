// file: internal/books/store/pebble_store_legacy_seed.go
// guid: 44f1e74c-758d-4e58-9c04-57e60cd237c6

package store

import (
	"errors"
	"testing"
)

// ErrLegacySeedOutsideTest is what SeedLegacyBookRowForTest returns when it is
// called from a binary that is not a test.
var ErrLegacySeedOutsideTest = errors.New("SeedLegacyBookRowForTest called outside a test binary")

// SeedLegacyBookRowForTest is ModifyBook for tests that need a book row in a
// shape this build no longer writes: Book.Series kept while SeriesID is nil,
// or naming a different series than SeriesID. Older builds left such rows in
// production (the stale-series relink fixer that repaired them was retired
// 2026-11-05). The normal write path
// now holds Series to SeriesID on every write (enforceSeriesInvariant, shared by CreateBook and the update path), so a test cannot build
// that state through ModifyBook or UpdateBook any more. The same goes for the
// trash stamp: every write that trashes a row now stamps it
// (enforceTrashStamp), so a row older code trashed with no stamp, or restored
// with the stamp left on, is seeded here too, with the trash columns exactly as
// fn leaves them.
//
// It is the ordinary book update with one rule skipped: Series is written as
// fn leaves it, and so are the trash columns. Everything else is the same as ModifyBook: the write stripe is
// held across the read and the write, a book_ver: snapshot is taken, the
// secondary indexes are updated, the memdb row is written through, change
// listeners are notified and the narrator junction is synced. So GetBookByID,
// GetAllBooks and the iterators see the seeded row exactly as a reader of an
// older build's row would.
//
// It returns (nil, nil) when the book does not exist, and the fn error as-is
// (ErrSkipBookWrite writes nothing and returns the row). Outside a test binary
// it writes nothing and returns ErrLegacySeedOutsideTest: no production path
// may write a row the store invariant forbids.
func (p *PebbleStore) SeedLegacyBookRowForTest(id string, fn func(*Book) error) (*Book, error) {
	if !testing.Testing() {
		return nil, ErrLegacySeedOutsideTest
	}
	updated, before, err := p.modifyBookLockedMode(id, fn, bookWriteOpts{legacySeries: true, legacyTrash: true})
	if err == nil && updated != nil {
		p.syncNarratorJunctionAfterWrite(id, before, updated)
	}
	return updated, err
}

// SeedLegacyUncreditedBookForTest creates a book the way builds before the
// author credit row was staged in CreateBook did: the row as given, with
// AuthorID set and book_authors left empty (the shape the credits backfill's
// author_fill_from_author_id class and the author -> books trust check exist
// for). CreateBook now credits its own AuthorID, so a test that needs that
// state seeds it here. Everything else is CreateBook: indexes, memdb
// write-through, notifications and the narrator junction sync.
//
// Outside a test binary it writes nothing and returns ErrLegacySeedOutsideTest:
// no production path may create a book the store invariant forbids.
func (p *PebbleStore) SeedLegacyUncreditedBookForTest(book *Book) (*Book, error) {
	if !testing.Testing() {
		return nil, ErrLegacySeedOutsideTest
	}
	created, err := p.createBook(book, bookCreateOpts{legacyUncredited: true})
	if err == nil && created != nil {
		p.syncNarratorJunctionAfterWrite(created.ID, "", created)
	}
	return created, err
}

// DeleteSeriesRowForTest deletes a series a book still names, as DeleteSeries did
// before it counted, so a test can hold a book whose series is gone. Tests only.
func (p *PebbleStore) DeleteSeriesRowForTest(id int) error {
	if !testing.Testing() {
		return ErrLegacySeedOutsideTest
	}
	p.nameIdx.series.Lock()
	defer p.nameIdx.series.Unlock()
	return p.deleteSeriesRowLocked(id)
}
