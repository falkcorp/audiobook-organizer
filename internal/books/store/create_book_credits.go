// file: internal/books/store/create_book_credits.go
// version: 1.0.1
// guid: 5b0f8e3c-6d21-4a7e-9c14-2e8a7d3f1b60
// last-edited: 2026-12-05

package store

import (
	"fmt"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/authorname"
	"github.com/falkcorp/audiobook-organizer/internal/handsoff"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// createCreditsLog logs the author credit fills createBook refuses.
var createCreditsLog = logger.New("database.create-book-credits")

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
	if book.NoDerivedCredit {
		// Nothing is written and the stored row is not read: no stripe.
		return false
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
// (GetAuthorsByBookIDs), so those books reached AudioBooth with no author.
//
// Where the rows come from, in order:
//
//  1. Book.Authors, when the caller set it: the caller's ordered credit list,
//     written as given (normalised, stamped with the book's id).
//  2. Otherwise [Book.AuthorID] at position 0, the same fill the credits
//     backfill makes for author_id_join_empty (maintenance.credits-backfill,
//     class author_fill_from_author_id), with the same refusals (see
//     creditableAuthorID): a dangling or tombstoned author, the placeholder
//     ("Unknown Author"), a Book.Author snapshot naming another author, the
//     owner's hands-off books (Doctor Who / Big Finish / Torchwood, files under
//     books/itunes/**, via internal/handsoff, the same functions the backfill's
//     guard calls) and a person-locked author field. A refused fill writes
//     nothing; the book stays an empty join the backfill's review and held
//     classes list. A read the check needs that fails refuses the fill too (and
//     warns): a create is never failed for a credit it only derives.
//  3. Otherwise nothing.
//
// Book.NoDerivedCredit switches step 2 off: a book DERIVED from another (a
// split version, a segment split, a transcoded copy) is credited exactly as its
// source is, so its creator passes the source's ordered list as Book.Authors,
// or, when the source has none, sets NoDerivedCredit. Without it, step 2 would
// credit AuthorID to a derived book whose source the guards above hold (the
// owner's hands-off books, a person-locked author field) or whose source has an
// empty credit row on purpose, and the book would carry a credit its source
// does not.
//
// The stored row. When a caller-supplied id already has a credit row and the
// caller gave an explicit list, the old row's author ids are needed to retire
// its index keys, so a read of it that fails fails the create (writing the new
// list without them would leave stale author -> books keys). When the credit is
// only derived the read is not worth failing for: it warns and refuses the
// fill, like every other read the derivation makes.
//
// A caller-supplied ID can already have a credit row (a restore, a seed): when
// the caller gave no Book.Authors that row is left alone, so a derived
// one-author list never replaces co-authors.
//
// The caller holds the book's write stripe and, when this returns rows, the
// book_authors stripe (needsBookAuthorsStripe says when). minted says no other
// writer can know the id yet, so no stored row can exist and the read is
// skipped.
//
// r reads the stored credit row (p.db; a parameter so a test can fail the read).
func (p *PebbleStore) createBookAuthorCredits(r gatedReader, book *Book, minted bool) (createCredits, error) {
	var out createCredits
	explicit := len(book.Authors) > 0

	// A create that writes nothing (NoDerivedCredit, no list) has no use for
	// the stored row.
	if !minted && (explicit || !book.NoDerivedCredit) {
		ids, found, ok, err := readCreditAuthorIDs(r, book.ID)
		if err != nil {
			if explicit {
				return out, fmt.Errorf("read book_authors of %s: %w", book.ID, err)
			}
			createCreditsLog.Warn("create book: author credit not derived, the book is created without it: book_id=%s read=credit row error=%s",
				logger.SanitizeLogValue(book.ID), logger.SanitizeLogValue(err.Error()))
			return out, nil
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
	case book.NoDerivedCredit:
		return out, nil
	default:
		id, ok := p.creditableAuthorID(book, minted)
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
// derived from it; see createBookAuthorCredits for the refusals. It never fails
// the create: a read that errors refuses the fill and logs a warning, because
// before the credit row was staged here such a read did not exist and the
// create succeeded.
//
// minted says the id was minted by this create, so no stored state (field
// locks) can exist for it and that read is skipped.
func (p *PebbleStore) creditableAuthorID(book *Book, minted bool) (int, bool) {
	if book.AuthorID == nil || *book.AuthorID <= 0 {
		return 0, false
	}
	id := *book.AuthorID
	refuse := func(what string, err error) (int, bool) {
		createCreditsLog.Warn("create book: author credit not derived, the book is created without it: book_id=%s author_id=%d read=%s error=%s",
			logger.SanitizeLogValue(book.ID), id, what, logger.SanitizeLogValue(err.Error()))
		return 0, false
	}
	a, err := p.GetAuthorByID(id)
	if err != nil {
		return refuse("author", err)
	}
	if a == nil || a.ID != id || authorname.IsPlaceholder(a.Name) {
		return 0, false
	}
	if snap := book.Author; snap != nil {
		if snap.ID > 0 && snap.ID != id {
			return 0, false
		}
		if snap.ID <= 0 && strings.TrimSpace(snap.Name) != "" && !strings.EqualFold(strings.TrimSpace(snap.Name), strings.TrimSpace(a.Name)) {
			return 0, false
		}
	}

	// The owner's hands-off books, as the credits backfill holds them. Its
	// guard also reads what only a stored book has (book_file rows, transcribed
	// fields, franchise tags, symlinks); the create has the row's own fields.
	fields := handsoff.Fields{
		Paths:     []string{book.FilePath},
		Title:     book.Title,
		Authors:   []string{a.Name},
		Narrators: nil,
	}
	if book.Publisher != nil {
		fields.Publisher = *book.Publisher
	}
	if book.Narrator != nil {
		fields.Narrators = []string{*book.Narrator}
	}
	if snap := book.Author; snap != nil && strings.TrimSpace(snap.Name) != "" {
		fields.Authors = append(fields.Authors, snap.Name)
	}
	if book.SeriesID != nil {
		series, err := p.GetSeriesByID(*book.SeriesID)
		if err != nil {
			return refuse("series", err)
		}
		if series != nil {
			fields.SeriesName = series.Name
		}
	}
	if _, _, held := handsoff.ManualOnly(fields); held {
		return 0, false
	}
	// No opt-in exists at create time, so a file under books/itunes/** is held,
	// as the backfill holds it without allow: ["itunes"].
	if handsoff.AnyITunesPath(fields.Paths) {
		return 0, false
	}
	// A person's lock on the author field says the person owns it. A repair's
	// bare lock does not hold (it stops machines from restoring junk).
	if !minted {
		locks, err := LoadFieldLocks(p, book.ID)
		if err != nil {
			return refuse("field locks", err)
		}
		if locks.Locked(FieldKeyAuthorName) && !locks.RepairLocked(FieldKeyAuthorName) {
			return 0, false
		}
	}
	return id, true
}
