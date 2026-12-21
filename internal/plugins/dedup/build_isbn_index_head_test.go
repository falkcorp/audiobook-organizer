// file: internal/plugins/dedup/build_isbn_index_head_test.go
// guid: 5f7b7c6f-05c5-409c-bc55-184b2915a58e

// Package dedup — op dedup.build-isbn-index.
//
// Backfills the book:isbn10:, book:isbn13:, and book:asin: secondary indexes
// for all books that existed before the write-path maintenance was added.
// New books (created/updated after the pebble_store.go change ships) have
// their index rows written inline during CreateBook/UpdateBook.
//
// Once this op completes with apply=true the flag book_isbn_index_v1_done is
// set and checkExactISBN switches to the O(matches) indexed path instead of
// the O(N²) full-scan fallback.
//
// Usage:
//
//	POST /api/v1/operations  {"op":"dedup.build-isbn-index"}           # dry-run
//	POST /api/v1/operations  {"op":"dedup.build-isbn-index","apply":true}  # execute
//
// Idempotent: re-running is safe. The flag prevents double-completion noise
// but does not block re-runs (pass apply=true to force rebuild if needed).

package dedup

import (
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// buildISBNIndexParams are the JSON parameters accepted by the op.
type buildISBNIndexParams struct {
	// Apply, if true, writes the index rows and sets the completion flag.
	// Default false (dry-run) — the op counts what it would write and returns.
	Apply bool `json:"apply"`
}

// headBuildISBNIndex is HEAD's reads and writes for the core: the plugin's main
// store for the scan and the ISBNIndexStore capability for the rows and flag.
type headBuildISBNIndex struct {
	books pluginBookReader
	isbn  ISBNIndexStore
}

func (h headBuildISBNIndex) GetAllBooksCore(limit, offset int) ([]database.BookCore, error) {
	return h.books.GetAllBooksCore(limit, offset)
}
func (h headBuildISBNIndex) GetBookByID(id string) (*database.Book, error) {
	return h.books.GetBookByID(id)
}
func (h headBuildISBNIndex) IsISBNIndexBuilt() bool { return h.isbn.IsISBNIndexBuilt() }
func (h headBuildISBNIndex) WriteISBNIndexForBook(bookID, isbn10, isbn13, asin string) error {
	return h.isbn.WriteISBNIndexForBook(bookID, isbn10, isbn13, asin)
}
func (h headBuildISBNIndex) SetISBNIndexBuilt() error { return h.isbn.SetISBNIndexBuilt() }

// resolveISBNIndexStore walks the decorator chain for ISBNIndexStore instead of
// asserting on the store value directly.
//
// Why this is not a bare assertion. p.store is a pluginStore, whose dynamic
// value today is the bare *database.PebbleStore seeded into the service
// registry -- so `p.store.(ISBNIndexStore)` succeeds as things currently
// stand, and this change fixes no live failure. It stops the op from being one
// decorator away from breaking: any wrapper that embeds the database.Store
// interface (internal/server's indexedStore was one, until 07-S3) satisfies pluginStore
// while hiding the concrete type, and the assertion would then fail.
//
// All THREE methods are absent from database.Store -- compile-probed
// 2026-08-19 individually with `var _ interface{ M(...) } = (Store)(nil)`
// under -gcflags=-e, plus a positive control to prove the probe distinguishes
// both answers. This composite is therefore UNIFORMLY unreachable, unlike
// internal/dedup's same-named ISBNIndexStore, which is a mixed composite
// (GetBookIDsByISBNASIN is on database.Store, IsISBNIndexBuilt is not).
//
// Unlike the silent-fallback conversions in this sweep (#2597-#2601), this
// call site fails LOUDLY: the op returns an error naming the missing
// capability. Nothing degrades silently here; the op just refuses to run.
// See docs/plans/2026-08-19-split-the-pebblestore-surface.md.
func resolveISBNIndexStore(s any) ISBNIndexStore {
	if c, ok := database.AsCapability[ISBNIndexStore](s); ok {
		return c
	}
	return nil
}
