// file: internal/books/store/book_summary_filter_match.go
// guid: 9f26c031-89cd-43cf-893a-9631397d83da

package store

import (
	"slices"
	"strings"
)

// bookMatchesSummaryFilter reports whether one book row satisfies every
// predicate on f: primary version, deletion state, quarantine, library state,
// review status, the id restriction and the caller-supplied Predicate. It does
// NOT look at SortBy/SortAscending; ordering belongs to the caller.
//
// It is the Pebble summary walk's predicate (walkFilteredBooksPebble), extracted
// so the filtered search (SearchBooksFiltered / MemStore.SearchBookIDsFiltered)
// applies EXACTLY the visibility rule the library list applies. A search that
// filtered differently from /items is how the ABS search surface came to serve
// merge losers and hidden copies whose ids the item route then redirected to a
// different book (item-6 B6, 2026-09-19).
//
// Predicates must only read fields memdb does not strip (see
// stripBookForMemdb); the memdb search passes its stripped rows here.
func bookMatchesSummaryFilter(book *Book, f BookSummaryFilter) bool {
	if f.RestrictToIDs != nil {
		if _, ok := f.RestrictToIDs[book.ID]; !ok {
			return false
		}
	}
	if f.IsPrimaryVersion != nil {
		// A nil IsPrimaryVersion on the row counts as primary, matching memdb
		// and the historical service behavior.
		eff := book.IsPrimaryVersion == nil || *book.IsPrimaryVersion
		if eff != *f.IsPrimaryVersion {
			return false
		}
	}
	// By default marked-for-deletion rows are dropped; an explicit
	// f.MarkedForDeletion turns this into an equality test.
	if !includeByDeletionState(bookIsSoftDeleted(book), f.MarkedForDeletion) {
		return false
	}
	if f.ExcludeQuarantined && book.QuarantinedAt != nil {
		return false
	}
	if audienceExcludes(book, f) {
		return false
	}
	if f.LibraryState != "" {
		ls := ""
		if book.LibraryState != nil {
			ls = *book.LibraryState
		}
		if ls != f.LibraryState {
			return false
		}
	}
	if f.ReviewStatus != "" {
		rs := ""
		if book.MetadataReviewStatus != nil {
			rs = *book.MetadataReviewStatus
		}
		if !strings.EqualFold(rs, f.ReviewStatus) {
			return false
		}
	}
	if f.Predicate != nil && !f.Predicate(book) {
		return false
	}
	return true
}

// audienceExcludes reports whether f's audience predicates drop book.
func audienceExcludes(book *Book, f BookSummaryFilter) bool {
	return AudienceExcludes(book, f.ExcludeHiddenFromOthers, f.ExcludeExplicit, f.SharedWithViewer)
}

// AudienceExcludes is THE rule for who sees a book (internal/audience): with
// excludeHidden a book the owner hid from others is dropped, with
// excludeExplicit a book flagged explicit is dropped, and either drop is
// cancelled for a viewer the book is shared with (Book.SharedWith). One
// definition for the summary walk, the memdb list and count, the filtered
// search and the service's post-filters, so no two of them can disagree.
func AudienceExcludes(book *Book, excludeHidden, excludeExplicit bool, viewer string) bool {
	if book == nil {
		return true
	}
	return audienceDrops(book.HiddenFromOthers, book.Explicit, book.SharedWith, excludeHidden, excludeExplicit, viewer)
}

// AudienceExcludesCore is AudienceExcludes for a BookCore projection.
func AudienceExcludesCore(c *BookCore, excludeHidden, excludeExplicit bool, viewer string) bool {
	if c == nil {
		return true
	}
	return audienceDrops(c.HiddenFromOthers, c.Explicit, c.SharedWith, excludeHidden, excludeExplicit, viewer)
}

func audienceDrops(hidden bool, explicit *bool, sharedWith []string, excludeHidden, excludeExplicit bool, viewer string) bool {
	drop := (excludeHidden && hidden) || (excludeExplicit && explicit != nil && *explicit)
	return drop && !sharedWithUser(sharedWith, viewer)
}

func sharedWithUser(sharedWith []string, userID string) bool {
	if userID == "" {
		return false
	}
	for _, id := range sharedWith {
		if id == userID {
			return true
		}
	}
	return false
}

// IsSharedWith reports whether the owner shared b with userID. An empty
// userID is never shared with.
func (b *Book) IsSharedWith(userID string) bool {
	return b != nil && sharedWithUser(b.SharedWith, userID)
}

// InheritAudience gives b, a book being made from src's own audio, src's
// answer to who may see it. A create that builds its row field by field drops
// these four otherwise, and the new row shows a hidden book to everyone.
func (b *Book) InheritAudience(src *Book) {
	b.HiddenFromOthers = src.HiddenFromOthers
	b.Explicit, b.ExplicitSetBy = nil, src.ExplicitSetBy
	if src.Explicit != nil {
		b.Explicit = new(*src.Explicit)
	}
	b.SharedWith = slices.Clone(src.SharedWith)
}

// ExplicitSetByOwner is Book.ExplicitSetBy once the library owner set the
// explicit flag by hand. A metadata fetch never overwrites it.
const ExplicitSetByOwner = "owner"
