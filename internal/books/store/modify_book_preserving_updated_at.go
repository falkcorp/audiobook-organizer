// file: internal/books/store/modify_book_preserving_updated_at.go
// guid: 5d0e7b31-84c2-4f6a-9a13-c27e41b8f905

package store

import "time"

// BookModifierPreservingUpdatedAt is the capability a writer of an evidence-only
// field resolves with AsCapability (never a bare assertion: a decorator hides
// it). It is not on Store: TestStoreFlattenedWidth lets Store only narrow, and a
// variadic option on ModifyBook would change the signature behind every narrow
// ModifyBook interface and fake.
type BookModifierPreservingUpdatedAt interface {
	ModifyBookPreservingUpdatedAt(id string, fn func(*Book) error) (*Book, error)
}

var _ BookModifierPreservingUpdatedAt = (*PebbleStore)(nil)
var _ BookModifierPreservingUpdatedAt = (*MockStore)(nil)

// ModifyBookPreservingUpdatedAt is ModifyBook that leaves the row's UpdatedAt as
// it was: the same stripe, the same read of the stored row, the same index,
// version-snapshot and memdb work, and the same ErrSkipBookWrite and
// (nil, nil)-for-a-missing-book contract. Only the stamp differs.
//
// UpdatedAt is the signal metadata.batch-save reads to decide a book needs its
// tags rewritten (it skips a book whose UpdatedAt is not after LastWrittenAt).
// A write of a field no tag carries (Book.NameIdentifiers, the evidence the
// name-identifiers backfill reads out of file names) does not change what the
// tags would say, so stamping it would make the next batch-save rewrite
// identical tags into every audio file of every backfilled book. Use this
// ONLY for such a field. A write that changes anything a tag, a path or a
// display reads from the row must use ModifyBook: skipping the stamp there
// hides the change from batch-save.
//
// UpdatedAt is not the change token of the write itself: concurrent writers are
// ordered by the book's write stripe and the read under it, which this method
// shares with ModifyBook, so a lost update is as impossible here as there.
func (p *PebbleStore) ModifyBookPreservingUpdatedAt(id string, fn func(*Book) error) (*Book, error) {
	updated, before, err := p.modifyBookLockedMode(id, fn, bookWriteOpts{keepUpdatedAt: true})
	if err == nil && updated != nil {
		p.syncNarratorJunctionAfterWrite(id, before, updated)
	}
	return updated, err
}

// SetLastWrittenAt stamps the last_written_at timestamp for book id.
// A missing book is not an error (ModifyBook returns nil, nil for it).
func (p *PebbleStore) SetLastWrittenAt(id string, t time.Time) error {
	_, err := p.ModifyBookPreservingUpdatedAt(id, func(book *Book) error {
		book.LastWrittenAt = &t
		return nil
	})
	return err
}
