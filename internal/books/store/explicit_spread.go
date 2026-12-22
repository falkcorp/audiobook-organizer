// file: internal/books/store/explicit_spread.go
// guid: 7afbe3ba-3a22-424e-bb33-764cdc1a1fd7

package store

import "strings"

// ExplicitSpreadTargets picks the members of src's version group that should
// take src's Audible explicit mark. A version group holds copies of one work
// (the original import and its organized copy, other editions), and a reader
// sees whichever member is primary, so a mark on one copy alone leaves the
// work visible through another. Before this, organizing a book made a new
// primary row without the mark, and the Audible backfill only reached rows
// that carry an ASIN.
//
// src must be explicit by Audible's data (Explicit true, not owner-set): an
// owner's choice stays on the row the owner picked. A member is picked when it
// is live, not owner-set, not already explicit, and looks like the same book:
// the same ASIN, or, when it has no ASIN, the same title and no conflicting
// author. A member with a different ASIN, or a different title or author, is a
// different book grouped by mistake and is left alone. The mark only spreads
// to true; a false never spreads.
func ExplicitSpreadTargets(src *Book, members []Book) []string {
	if !audibleExplicit(src) {
		return nil
	}
	var ids []string
	for i := range members {
		m := &members[i]
		if m.ID != src.ID && ExplicitSpreadApplies(src, m) {
			ids = append(ids, m.ID)
		}
	}
	return ids
}

// ExplicitSpreadApplies is ExplicitSpreadTargets for one member. Writers call
// it again on the fresh row inside their read-modify-write.
func ExplicitSpreadApplies(src, m *Book) bool {
	if !audibleExplicit(src) || m == nil || m.ID == src.ID || m.IsRetired() {
		return false
	}
	if m.ExplicitSetBy == ExplicitSetByOwner || (m.Explicit != nil && *m.Explicit) {
		return false
	}
	if src.VersionGroupID == nil || m.VersionGroupID == nil || *src.VersionGroupID == "" ||
		*src.VersionGroupID != *m.VersionGroupID {
		return false
	}
	srcASIN, mASIN := trimmed(src.ASIN), trimmed(m.ASIN)
	if mASIN != "" {
		return srcASIN != "" && strings.EqualFold(srcASIN, mASIN)
	}
	if src.AuthorID != nil && m.AuthorID != nil && *src.AuthorID != *m.AuthorID {
		return false
	}
	st, mt := normTitle(src.Title), normTitle(m.Title)
	return st != "" && st == mt
}

func audibleExplicit(b *Book) bool {
	return b != nil && b.Explicit != nil && *b.Explicit && b.ExplicitSetBy != ExplicitSetByOwner && !b.IsRetired()
}

func trimmed(s *string) string {
	if s == nil {
		return ""
	}
	return strings.TrimSpace(*s)
}

func normTitle(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(s)), " ")
}
