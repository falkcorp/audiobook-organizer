// file: internal/books/store/create_book_credits.go
// version: 1.0.0
// guid: 5b0f8e3c-6d21-4a7e-9c14-2e8a7d3f1b60
// last-edited: 2026-12-03

package store

import (
	"fmt"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/authorname"
)

// createCredits is what createBook stages for a new book's author credit row.
type createCredits struct {
	// rows are the normalised rows to write; nil writes nothing.
	rows []BookAuthor
	// data is rows as stored.
	data []byte
	// oldIDs are the author ids of the row being replaced, oldKnown when it
	// decoded (an unreadable row deletes no keys), oldFound when one existed.
	oldIDs   []int
	oldKnown bool
	oldFound bool
}

// needsBookAuthorsStripe reports whether createBook must hold the book's
// book_authors stripe: it writes a credit row, or may find one under a
// caller-supplied id.
func needsBookAuthorsStripe(book *Book, minted bool) bool {
	if len(book.Authors) > 0 {
		return true
	}
	return !minted || (book.AuthorID != nil && *book.AuthorID > 0)
}

// createBookAuthorCredits is the author credit row a new book is written with,
// staged in the same Pebble batch as the book row (createBook).
//
// Before this, CreateBook wrote the row and nothing else, and every creator was
// expected to call SetBookAuthors afterwards. Several never did: the scanner
// credits only the CO-authors of a multi-author tag (creditScannedAuthors
// returns for fewer than two), so a single-author scan left AuthorID set and
// the book_authors join empty. The ABS mapper reads the join only
// (GetAuthorsByBookIDs), so those books reached AuthorBooth with no author.
//
// Where the rows come from, in order:
//
//  1. Book.Authors, when the caller set it: the caller's ordered credit list,
//     written as given (normalised, stamped with the book's id).
//  2. Otherwise [Book.AuthorID] at position 0, the same fill the credits
//     backfill makes for author_id_join_empty (maintenance.credits-backfill,
//     class author_fill_from_author_id), with the same refusals: AuthorID must
//     name a live author (not dangling, not a tombstone redirect), that author
//     must not be the placeholder ("Unknown Author"), and the Book.Author
//     snapshot must not name another author, since with an empty join the
//     organizer files the book under the snapshot and a fill would flip the
//     filing author. A refused fill writes nothing; the book stays an empty
//     join the backfill's review classes list.
//  3. Otherwise nothing.
//
// A caller-supplied ID can already have a credit row (a restore, a seed): when
// the caller gave no Book.Authors that row is left alone, so a derived
// one-author list never replaces co-authors.
//
// The caller holds the book's write stripe and, when this returns rows, the
// book_authors stripe (needsBookAuthorsStripe says when). minted says no other
// writer can know the id yet, so no stored row can exist and the read is
// skipped.
func (p *PebbleStore) createBookAuthorCredits(book *Book, minted bool) (createCredits, error) {
	var out createCredits
	explicit := len(book.Authors) > 0

	if !minted {
		ids, found, ok, err := readCreditAuthorIDs(p.db, book.ID)
		if err != nil {
			return out, fmt.Errorf("read book_authors of %s: %w", book.ID, err)
		}
		out.oldIDs, out.oldFound, out.oldKnown = ids, found, ok
		if found && !explicit {
			return out, nil
		}
	}

	var rows []BookAuthor
	switch {
	case explicit:
		rows = append([]BookAuthor(nil), book.Authors...)
	default:
		id, ok, err := p.creditableAuthorID(book)
		if err != nil {
			return out, err
		}
		if !ok {
			return out, nil
		}
		rows = []BookAuthor{{BookID: book.ID, AuthorID: id, Role: "author", Position: 0}}
	}

	rows, data, err := encodeBookAuthors(book.ID, rows, book.AuthorID)
	if err != nil {
		return out, err
	}
	out.rows, out.data = rows, data
	return out, nil
}

// creditableAuthorID returns book.AuthorID when a one-author credit row may be
// derived from it; see createBookAuthorCredits for the refusals.
func (p *PebbleStore) creditableAuthorID(book *Book) (int, bool, error) {
	if book.AuthorID == nil || *book.AuthorID <= 0 {
		return 0, false, nil
	}
	id := *book.AuthorID
	a, err := p.GetAuthorByID(id)
	if err != nil {
		return 0, false, fmt.Errorf("read author %d of new book %s: %w", id, book.ID, err)
	}
	if a == nil || a.ID != id || authorname.IsPlaceholder(a.Name) {
		return 0, false, nil
	}
	if snap := book.Author; snap != nil {
		if snap.ID > 0 && snap.ID != id {
			return 0, false, nil
		}
		if snap.ID <= 0 && strings.TrimSpace(snap.Name) != "" && !strings.EqualFold(strings.TrimSpace(snap.Name), strings.TrimSpace(a.Name)) {
			return 0, false, nil
		}
	}
	return id, true, nil
}
