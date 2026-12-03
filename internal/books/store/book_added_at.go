// file: internal/books/store/book_added_at.go
// version: 1.1.0
// guid: 4b0f6c2e-8d1a-4e57-9a63-2c7e5b9d1f08
// last-edited: 2026-12-03

package store

import "time"

// When the user added a book, as opposed to when its row was created.
//
// WHY A SECOND TIMESTAMP. CreatedAt is when the row was created, and the store
// owns it (CreateBook stamps it, every update keeps it, the history writer
// does not track it). For most books that is also when the user added the book.
// It stops being so when a row is DERIVED from an earlier row of the same book:
// copy-organize (organizer.CreateOrganizedVersion) mints a new primary row for
// the organized copy and demotes the original to organized_source, so the
// book's visible row was "created" at organize time. Every "added" surface read
// CreatedAt, so an organize batch of old books flooded AudioBooth's Recently
// Added shelf (2026-12-01: eight chapter-fragment rows from one batch).
//
// A derived row carries the added time of the row it came from in AddedAt;
// every other row leaves it nil and keeps meaning CreatedAt. Readers of "added"
// call EffectiveAddedAt, never CreatedAt.

// EffectiveAddedAt is when the user added the book: AddedAt when the row
// carries one, else CreatedAt. Nil when neither is set (or both are zero).
func (b *Book) EffectiveAddedAt() *time.Time {
	if b == nil {
		return nil
	}
	return effectiveAddedAt(b.AddedAt, b.CreatedAt)
}

// EffectiveAddedAt is Book.EffectiveAddedAt for the core projection.
func (c *BookCore) EffectiveAddedAt() *time.Time {
	if c == nil {
		return nil
	}
	return effectiveAddedAt(c.AddedAt, c.CreatedAt)
}

// EffectiveAddedAt is Book.EffectiveAddedAt for the summary projection.
func (s *BookSummary) EffectiveAddedAt() *time.Time {
	if s == nil {
		return nil
	}
	return effectiveAddedAt(s.AddedAt, s.CreatedAt)
}

func effectiveAddedAt(added, created *time.Time) *time.Time {
	if added != nil && !added.IsZero() {
		return added
	}
	if created != nil && !created.IsZero() {
		return created
	}
	return nil
}

// InheritedAddedAt is the AddedAt a new row derived from src must carry: a
// copy of src's effective added time, so the derived row lists as added when
// src's book was added rather than when the derived row was made. Nil when src
// has no date (the new row then falls back to its own CreatedAt).
func InheritedAddedAt(src *Book) *time.Time {
	t := src.EffectiveAddedAt()
	if t == nil {
		return nil
	}
	c := *t
	return &c
}

// EarliestInheritedAddedAt is InheritedAddedAt for a row built from the files
// of several rows (a regroup's fresh book, a folder-book's work): a copy of
// the earliest effective added time among srcs, when the first of those
// files was added. nil entries are skipped; nil when no src has a date.
func EarliestInheritedAddedAt(srcs ...*Book) *time.Time {
	var first *time.Time
	for _, src := range srcs {
		if t := src.EffectiveAddedAt(); t != nil && (first == nil || t.Before(*first)) {
			first = t
		}
	}
	if first == nil {
		return nil
	}
	c := *first
	return &c
}
