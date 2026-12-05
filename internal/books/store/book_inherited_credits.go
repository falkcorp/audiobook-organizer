// file: internal/books/store/book_inherited_credits.go
// version: 1.0.0
// guid: 0c7e2a94-3b58-4d6f-8a1e-5f9b3d7c2e41
// last-edited: 2026-12-04

package store

// InheritCredits makes b, a book derived from another (a split version, one
// book per file of a split, a transcoded copy, an organized copy), credited
// exactly as its source is: the source's credit rows in their order, or none
// when the source has none.
//
// source is what GetBookAuthors returned for the source book. The rows are
// copied (b never aliases the caller's slice) and their BookID is cleared; the
// store stamps the new book's id on them when CreateBook writes the credit row
// in the same batch as the book row.
//
// An empty source sets NoDerivedCredit, not just an empty Authors, because an
// empty Authors is what CreateBook answers by crediting AuthorID. The source
// has none on purpose when the credits backfill's guards hold it (the owner's
// hands-off books, a person-locked author field), and a derived book is not a
// new decision about who wrote it: crediting its AuthorID would give it a
// credit the source does not have.
//
// A read of the source's credits that failed is not an empty source. The
// caller sets NoDerivedCredit itself in that case (credit nobody, say so)
// or stops, as its other writes allow.
func (b *Book) InheritCredits(source []BookAuthor) {
	if len(source) == 0 {
		b.Authors = nil
		b.NoDerivedCredit = true
		return
	}
	rows := make([]BookAuthor, len(source))
	for i, r := range source {
		r.BookID = ""
		rows[i] = r
	}
	b.Authors = rows
	b.NoDerivedCredit = false
}
