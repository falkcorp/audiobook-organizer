// file: internal/books/store/book_visibility.go
// version: 1.7.0
// guid: 4eee927b-72ce-4b07-aa41-a91afb2368ba
// last-edited: 2026-11-29

package store

// bookIsSoftDeleted reports whether a book row is in the trash.
//
// This exists so the rule lives in exactly ONE place. Store methods with two
// backing implementations (a Pebble keyspace scan and a memdb index walk) must
// agree on which rows a normal library scan can see, and the way they drifted
// apart was that each open-coded the same three-token nil-check independently:
// the Pebble path applied it unconditionally, the memdb path applied it only
// when a caller opted in, and nothing in the type system or the tests noticed
// the two had stopped meaning the same thing.
//
// Call this instead of writing `b.MarkedForDeletion != nil && *b...` inline.
// A soft-deleted book is restorable (POST /api/v1/audiobooks/:id/restore), so
// "deleted" here means "hidden from library scans", NOT "gone" — code that
// reasons about a book's FILES (see findOrphanBookFiles) must keep treating
// these rows as live owners of their book_files, or restore has nothing to
// restore.
//
// See TestGetAllBooksCore_MemDBAndPebbleAgree for the conformance test that
// holds the two implementations to this shared definition.
func bookIsSoftDeleted(b *Book) bool {
	return b != nil && markedForDeletionFlag(b.MarkedForDeletion)
}

// IsSoftDeleted is the exported form of bookIsSoftDeleted, for callers outside
// this package.
//
// It exists because there was no exported predicate at all, so every package
// that needed the answer open-coded `b.MarkedForDeletion != nil && *b...` —
// 25 copies across 17 files in dedup, itunes, organizer, undo, maintenance and
// the handlers. #2392 collapsed the 37 copies INSIDE this package onto one rule
// and left those untouched, which is only half the job: an unexported rule
// cannot stop anyone else from restating it, and restating it is precisely how
// the two GetAllBooksCore implementations drifted apart.
//
// All 25 now call this. The standing check, which should return only
// internal/scanner's nil-vs-set merge comparison:
//
//	grep -rn "MarkedForDeletion != nil" --include='*.go' internal/ cmd/ \
//	  | grep -v '^internal/books/store/' | grep -v _test | grep -v mocks
func (b *Book) IsSoftDeleted() bool {
	return bookIsSoftDeleted(b)
}

// IsRetired reports whether the library has put this book away: it is in the
// trash (MarkedForDeletion) or absorbed into another book (MergedIntoBookID
// set to a non-empty ID). Either way the row is not a book anyone picks
// metadata for, so no unattended writer may apply a candidate to it and no
// candidate fetch should spend provider quota on it.
//
// This is the ONE definition. Before it, the trash half had a shared predicate
// (IsSoftDeleted) and the merged half was re-spelled at every site, three ways
// (`!= nil`, `!= ""`, and trimmed). The choice here is non-empty: a pointer to
// "" is how an un-merge clears the field and is not a merge. Whitespace-only
// IDs are not a value the writers produce, so they are not trimmed.
//
// A manual, single-book apply by the owner does not consult this: the owner
// can still put a candidate on a retired book by hand.
func (b *Book) IsRetired() bool {
	return b != nil && retiredRow(b.MarkedForDeletion, b.MergedIntoBookID)
}

// IsRetired is the BookCore twin of Book.IsRetired, for the callers that hold
// whichever row type their scan returned (GetAllBooksCore,
// GetBooksByAuthorIDWithRoleCore). Both delegate to retiredRow, so the rule is
// stated once.
func (b *BookCore) IsRetired() bool {
	return b != nil && retiredRow(b.MarkedForDeletion, b.MergedIntoBookID)
}

// retiredRow is the retired rule itself: the trash bit set, or a non-empty
// merged-into id. See Book.IsRetired for why the merged half is non-empty
// rather than non-nil.
func retiredRow(markedForDeletion *bool, mergedInto *string) bool {
	return markedForDeletionFlag(markedForDeletion) || (mergedInto != nil && *mergedInto != "")
}

// IsSoftDeleted is the BookCore twin of Book.IsSoftDeleted, for the same reason
// bookCoreIsSoftDeleted is the twin of bookIsSoftDeleted: the two row types each
// carry their own copy of the trash bit and callers hold whichever one their
// scan returned.
//
// It exists because the compiler asked for it. Converting the 25 open-coded
// copies outside this package, one of them — internal/dedup's split-book
// detector — turned out to hold a *BookCore rather than a *Book, and the build
// said so. That is the whole argument for a shared predicate over a grep-and-
// replace: the sites that are genuinely different announce themselves instead
// of being quietly rewritten into something that still compiles.
func (b *BookCore) IsSoftDeleted() bool {
	return bookCoreIsSoftDeleted(b)
}

// bookCoreIsSoftDeleted is the BookCore twin of bookIsSoftDeleted.
//
// Book and BookCore are separate structs that each carry their own copy of the
// trash bit, and scans split between them (GetAllBooksCore returns BookCore,
// GetAllBooks returns Book), so the predicate needs both shapes. Both delegate
// to markedForDeletionFlag rather than restating the nil-check, which is the
// whole point: adding a third row type must not add a third copy of the rule.
func bookCoreIsSoftDeleted(b *BookCore) bool {
	return b != nil && markedForDeletionFlag(b.MarkedForDeletion)
}

// markedForDeletionFlag is the rule itself, stated once: the trash bit is a
// *bool where nil means "never deleted", so an unset pointer is live. Every
// visibility check in this package bottoms out here.
func markedForDeletionFlag(flag *bool) bool {
	return flag != nil && *flag
}

// includeByDeletionState is the tri-state deletion POLICY, stated once, as
// opposed to bookIsSoftDeleted which is the per-row predicate. deleted is the
// row's state; want is the caller's request:
//
//	nil    → no opinion; exclude the trash (the default library view)
//	&false → explicitly require live rows
//	&true  → explicitly require trashed rows
//
// The first two rows of that table are the same state, which is why the whole
// thing is one comparison rather than the three-branch if/else it replaces:
// "no filter" and "require live" both mean "include iff not deleted". Reusing
// markedForDeletionFlag on the FILTER pointer is not a pun — the filter and the
// row's flag are the same *bool shape under the same nil-means-false rule, so
// one function correctly reads both.
//
// This exists because #2392 unified the predicate but left the policy written
// out twice — once in getAllBookSummariesFiltered as an
// excludeDeleted/requireDeleted pair, once in GetAllBooksCore as a
// key-present check plus an inequality. Both were correct at the time. So were
// the two GetAllBooksCore implementations, right up until they weren't, and by
// the same mechanism: one rule, spelled out in two places, drifting because
// nothing forced them to agree.
func includeByDeletionState(deleted bool, want *bool) bool {
	return deleted == markedForDeletionFlag(want)
}

// deletionStateFromFilters decodes GetAllBooksCore's untyped filter map into
// the *bool tri-state includeByDeletionState takes.
//
// A key present with a NON-bool value (a string "true", say) is treated as
// absent — fail closed to the default library view. The code this replaces
// keyed the default exclusion off key PRESENCE and the equality off a
// successful `.(bool)` assertion, two different conditions, so a non-bool
// value satisfied the first and failed the second and the row was returned
// whatever its state: a caller who fumbled the type got the trash mixed into
// live results, silently. That is a narrower instance of the exact leak
// #2392 fixed, and collapsing presence and type into one decode is what
// removes it. Getting live books when you asked wrongly for deleted ones is
// a visible wrong answer; leaking deleted rows into a full-library op is an
// invisible one.
func deletionStateFromFilters(filters map[string]any) *bool {
	v, ok := filters["marked_for_deletion"].(bool)
	if !ok {
		return nil
	}
	return &v
}

// MetadataApplied reports whether a MetadataReviewStatus records an applied
// match: "matched" or "audio_confirmed". Both are written by
// metafetch.ApplyMetadataCandidateWithOptions when an apply records the match
// (always for a hand-picked candidate; for an automatic one only when the book
// ends up holding the candidate's title). "no_match" is a ruling, not an
// apply, and nil means nobody has ruled.
//
// It is the one definition of "already applied". It was open-coded in
// audiobooks.BookMetadataApplied (the metadata:applied filter) and in the
// lost-candidates fixer, and the cached bulk apply had none at all: it relied
// on the apply deleting the book's cached candidates, so an applied book
// simply had nothing left to apply. Since 2026-10-05 an apply keeps its
// candidates, and planCachedApply skips an applied book with this predicate.
//
// It is deliberately STRICT: "matched" and "audio_confirmed" mean the identity
// of the book was verified (by the apply gate or by a person). MetadataReviewAutoFilled
// is NOT included; see MetadataAppliedOrFilled for the sites that only ask
// "has this book been through a fetch or apply already".
func MetadataApplied(status *string) bool {
	if status == nil {
		return false
	}
	switch *status {
	case "matched", "audio_confirmed":
		return true
	}
	return false
}

// MetadataReviewAutoFilled is the review status a plain metadata fetch
// (metafetch.FetchMetadataForBook / FetchMetadataForBookByTitle: organize's
// fetch-first, the iTunes import enrichment, the Fetch button) records when it
// fills a book. It says "a provider record was accepted by the fetch scorer and
// its fields were filled in", NOT "this book IS that record": a fetch has no
// apply gate, so the status carries none of the privileges of "matched"
// (merge-primary protection, an owned ASIN claim, an owner's series). A
// hand-picked apply, or an automatic apply that passes the gate, replaces it
// with "matched" / "audio_confirmed".
const MetadataReviewAutoFilled = "auto_filled"

// MetadataAppliedOrFilled reports whether a status records an applied match
// (MetadataApplied) or an automatic fetch fill (MetadataReviewAutoFilled).
//
// It is for the "stop asking / already done" consumers only: the identification
// index (a filled book is "applied" for the panel), the metadata:applied
// filter, and the selectors that skip a book a fetch has already handled. The
// "identity is verified" consumers (ASIN claims, author-named-series repair,
// version-twin copying, merge and dedup protection, the cached bulk apply)
// keep the strict MetadataApplied.
func MetadataAppliedOrFilled(status *string) bool {
	if MetadataApplied(status) {
		return true
	}
	return status != nil && *status == MetadataReviewAutoFilled
}

// MetadataRuledNothing reports whether nobody has ruled on a book's metadata:
// no status, an empty one, or "pending". An automatic fetch stamps
// MetadataReviewAutoFilled only on such a book; every other status (applied,
// auto-filled, "no_match") is left as it is.
func MetadataRuledNothing(status *string) bool {
	if status == nil {
		return true
	}
	switch *status {
	case "", "pending":
		return true
	}
	return false
}
