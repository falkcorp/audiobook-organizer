// file: internal/books/store/pebble_store_author_books_trust.go
// guid: 3c9e7a52-6d18-4b0f-a2e4-8f51b7c0d936

package store

import (
	"maps"
	"slices"
	"sync"

	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// The books the author -> books index has no key for
// (pebble_store_author_books_index.go, TRUST).
//
// The index is built from the credit rows, and the listings (the scan and memdb)
// also link a book through Book.AuthorID. A listable book whose credit row does
// not hold its AuthorID is uncovered: no key names it. authorBooksUncovered holds
// those links in memory, and the index reader takes them as candidates beside its
// keys. They come from
//
//   - the reconcile, for every uncovered listable book its scan finds, and
//   - every write after the store opened that can uncover one: a book row given
//     an AuthorID its credits do not hold, a book made listable again with such
//     an AuthorID, and a credit row losing an author (which may be the AuthorID).
//
// A kept link is never removed. One that no longer holds is an extra candidate,
// which the reader's point-verify drops, as it drops an extra key.
//
// Writes no key: the links are in memory only, so a book-row or credit write
// still writes no authors-family key beyond the credit-row keys it already owned
// (F5-18j's narrowing of the book write).
//
// ORDERING. A write records its link BEFORE its batch commits.
//
//   - A reader takes its snapshot and then reads the links, so a snapshot that
//     holds the commit is followed by a read that sees the link.
//   - A reconcile whose point-in-time scans missed the commit needs nothing
//     from them: the write recorded the link itself.
//
// REVOKING. The trust (authorBooksVerifiedThisBoot) is withdrawn only where the
// links cannot be known: a credit write replacing a row that does not decode
// (what it dropped is unknown), more links than the cap, and a memdb warmup that
// ended unpublished. Readers then scan. Such a write revokes before its commit,
// for readers (booksByAuthorIDFromIndex loads the flag again after its
// snapshot), and after it, for a concurrent reconcile (which reads
// authorBooksTrustGen before its scans and again after storing a clean result,
// and withdraws the trust if it moved).
//
// DELETE. deleteBook removes a book row and its credit row in one batch, under
// the book stripe and the book_authors stripe, so no instant exists in which a
// listable row has lost its credit. A credit write that commits after the delete
// (SetBookAuthors holds only the book_authors stripe) leaves credit-row keys
// naming a book that is gone: extra keys, which the point-verify drops.

// authorBooksUncoveredMax caps the kept links. Prod holds about 2,000; a process
// that passes the cap scans instead of growing without bound.
const authorBooksUncoveredMax = 200_000

// authorBooksUncoveredLinks is the set of (author, book) links without a key.
type authorBooksUncoveredLinks struct {
	mu    sync.RWMutex
	links map[int]map[string]struct{}
	n     int
	// max is authorBooksUncoveredMax when zero.
	max int
	// lost is set for good once a link did not fit.
	lost bool
}

// add keeps the link and reports false when it did not fit.
func (u *authorBooksUncoveredLinks) add(authorID int, bookID string) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	if _, ok := u.links[authorID][bookID]; ok {
		return true
	}
	limit := u.max
	if limit == 0 {
		limit = authorBooksUncoveredMax
	}
	if u.n >= limit {
		u.lost = true
		return false
	}
	if u.links == nil {
		u.links = map[int]map[string]struct{}{}
	}
	if u.links[authorID] == nil {
		u.links[authorID] = map[string]struct{}{}
	}
	u.links[authorID][bookID] = struct{}{}
	u.n++
	return true
}

func (u *authorBooksUncoveredLinks) books(authorID int) []string {
	u.mu.RLock()
	defer u.mu.RUnlock()
	return slices.Collect(maps.Keys(u.links[authorID]))
}

func (u *authorBooksUncoveredLinks) incomplete() bool {
	u.mu.RLock()
	defer u.mu.RUnlock()
	return u.lost
}

// noteAuthorBooksUncovered records that bookID may be listed under each of
// authorIDs with no key saying so. Call it before the write that makes it so
// commits (see ORDERING).
func (p *PebbleStore) noteAuthorBooksUncovered(bookID string, authorIDs ...int) {
	for _, id := range authorIDs {
		if !p.authorBooksUncovered.add(id, bookID) {
			p.revokeAuthorBooksTrust("too many books with an uncredited AuthorID", bookID)
			return
		}
	}
}

// noteCreditRowChange is noteAuthorBooksUncovered for a credit row moving from
// oldIDs to next: the authors it loses are recorded. An old row that did not
// decode (oldOK false) held nobody knows whom, so it revokes the trust instead
// and reports true: the caller revokes again after its commit (see REVOKING).
func (p *PebbleStore) noteCreditRowChange(bookID string, oldIDs []int, oldOK bool, next []int) (revoked bool) {
	if !oldOK {
		p.revokeAuthorBooksTrust(authorBooksUndecodableReplaced, bookID)
		return true
	}
	for _, id := range oldIDs {
		if !slices.Contains(next, id) {
			p.noteAuthorBooksUncovered(bookID, id)
		}
	}
	return false
}

const authorBooksUndecodableReplaced = "an undecodable credit row was replaced"

// revokeAuthorBooksTrust withdraws this process's trust in the index and moves
// the generation a running reconcile checks (see REVOKING). Logs once, on the
// transition.
func (p *PebbleStore) revokeAuthorBooksTrust(reason, bookID string) {
	p.authorBooksTrustGen.Add(1)
	if p.authorBooksVerifiedThisBoot.Swap(false) {
		authorBooksIndexLog.Info("author-books-index: trust revoked: reason=%q book=%s; author listings scan until a later reconcile finishes clean",
			reason, logger.SanitizeLogValue(bookID))
	}
}

// abandonAuthorBooksTrust is revokeAuthorBooksTrust for a memdb warmup that
// ended without publishing. Reads then stay on Pebble for the life of the
// process, so the index would answer every cold author listing for as long as
// the process runs; the trust is withdrawn and no later reconcile may restore
// it (memWarmupUnpublished is sticky). The process scans instead: slower, and
// correct whatever any writer outside this file does.
func (p *PebbleStore) abandonAuthorBooksTrust(reason string) {
	p.memWarmupUnpublished.Store(true)
	p.revokeAuthorBooksTrust("memdb warmup ended unpublished: "+reason, "")
}

// bookListableByAuthor reports whether the author listings return b: the
// reconcile's own listable rule (authorIDCoverageRow.listable).
func bookListableByAuthor(b *Book) bool {
	return authorIDCoverageRow{IsPrimaryVersion: b.IsPrimaryVersion, MarkedForDeletion: b.MarkedForDeletion}.listable()
}

// bookRowNeedsCoverageCheck reports whether writing next over old (nil on
// create) can make next an uncovered listable book: next is listable with an
// AuthorID, and either the AuthorID is new or the book was not listable
// before. Any other write leaves coverage as the reconcile (or the last check)
// found it, so it costs no read.
func bookRowNeedsCoverageCheck(old, next *Book) bool {
	if next.AuthorID == nil || !bookListableByAuthor(next) {
		return false
	}
	if old == nil || old.AuthorID == nil || *old.AuthorID != *next.AuthorID {
		return true
	}
	return !bookListableByAuthor(old)
}

// authorIDUncredited reports whether book bookID's credit row lacks authorID.
// pending, when given, is the credit row the same batch writes (ModifyBookCredits
// stages it beside the book row); otherwise the stored row is read. A missing,
// undecodable or unreadable row counts as lacking it: an extra link is harmless.
func (p *PebbleStore) authorIDUncredited(bookID string, authorID int, pending []int, pendingGiven bool) bool {
	if pendingGiven {
		return !slices.Contains(pending, authorID)
	}
	ids, found, ok, err := readCreditAuthorIDs(p.db, bookID)
	if err != nil {
		authorBooksIndexLog.Warn("author-books-index: credit row of book %s unreadable during a book write, taken as not crediting the author: err=%s",
			logger.SanitizeLogValue(bookID), logger.SanitizeLogValue(err.Error()))
		return true
	}
	return !found || !ok || !slices.Contains(ids, authorID)
}
