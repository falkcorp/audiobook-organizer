// file: internal/books/store/narrator_credit_resolve.go
// version: 1.0.0
// guid: 5b8e2d94-0a3c-4f71-b6d5-8c1e4a7f9023
// last-edited: 2026-12-04

package store

import "github.com/falkcorp/audiobook-organizer/internal/util"

// NarratorCreditResolver resolves a narrator credit to the junction rows the
// column-to-junction sync would write, WITHOUT holding any book lock and
// without writing a book. It creates narrator records for names that match
// none (resolveNarratorCredit's rule, so a spelling variant links to the
// existing record), which is why it must run outside the book's stripes: the
// narrator name-index and ID-counter locks are taken under it.
//
// It exists for a writer that commits the Narrator column and the junction in
// ONE ModifyBookCredits write (which runs no sync): it resolves the ids here,
// before the lock, and hands the rows to the commit. A verdict other than
// util.NarratorCreditPeople returns no rows, as the sync would leave the
// junction alone.
type NarratorCreditResolver interface {
	ResolveNarratorCredit(bookID, credit string, bookAuthors []string) ([]BookNarrator, util.NarratorCreditVerdict, error)
}

var _ NarratorCreditResolver = (*PebbleStore)(nil)

// ResolveNarratorCredit implements NarratorCreditResolver.
func (p *PebbleStore) ResolveNarratorCredit(bookID, credit string, bookAuthors []string) ([]BookNarrator, util.NarratorCreditVerdict, error) {
	return resolveNarratorCredit(p, bookID, credit, bookAuthors)
}
