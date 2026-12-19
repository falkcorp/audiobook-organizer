// file: internal/metafetch/field_locks.go
// guid: 2e223955-0b75-4da2-8cbe-a6a99c75bf07

package metafetch

import (
	"fmt"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
)

// The user's field locks (database.UserLockableFields) are enforced by ONE
// chokepoint, database.FieldLocks, shared by every writer of a lockable Book
// column in the codebase. In this package that chokepoint is reached through
// guardedApply (the metadata apply body). (ISBNService.EnrichBookISBN, the
// background identifier enrichment both apply paths queued, was removed on
// 2026-10-02: an apply now hands the book to metafetch.asin-backfill, which
// checks the same locks.) Before 2026-09-02
// NEITHER checked: auto-fetch, candidate apply, batch-apply-cached,
// transcription auto-match and the metadata upgrade job all wrote straight over
// locked columns, while the provenance panel layered the override value back
// on READ -- so the UI showed the user's value and every list view, search
// index, write-back tag and organize path used the overwritten one.

// StripLockedFields blanks every field of meta whose lock key is set in locked,
// so the unguarded apply body cannot write it, and returns the keys it blanked
// (only those the candidate actually carried a value for -- an absent value
// is not a skip). Keys are database.FieldKey* so a renamed key is a compile
// error here rather than an inert guard.
//
// series_name also blanks the position: the candidate's position belongs to
// the candidate's series, which was just refused, so writing it alone would
// attach a number from one series to another.
func StripLockedFields(meta metadata.BookMetadata, locked map[string]bool) (metadata.BookMetadata, []string) {
	var skipped []string
	skip := func(key string) { skipped = append(skipped, key) }

	for _, f := range database.UserLockableFields {
		if !locked[f.Key] {
			continue
		}
		switch f.Key {
		case database.FieldKeyTitle:
			if meta.Title != "" {
				meta.Title = ""
				skip(f.Key)
			}
		case database.FieldKeyAuthorName:
			if meta.Author != "" {
				meta.Author = ""
				meta.Authors = nil
				meta.AuthorASINs = nil
				skip(f.Key)
			}
		case database.FieldKeySeriesName:
			if meta.Series != "" {
				meta.Series = ""
				meta.SeriesPosition = ""
				skip(f.Key)
			}
		case database.FieldKeySeriesPosition:
			if meta.SeriesPosition != "" {
				meta.SeriesPosition = ""
				skip(f.Key)
			}
		case database.FieldKeyNarrator:
			if meta.Narrator != "" {
				meta.Narrator = ""
				skip(f.Key)
			}
		case database.FieldKeyPublisher:
			if meta.Publisher != "" {
				meta.Publisher = ""
				skip(f.Key)
			}
		case database.FieldKeyLanguage:
			if meta.Language != "" {
				meta.Language = ""
				skip(f.Key)
			}
		case database.FieldKeyAudiobookReleaseYear:
			// A print-kind year routes to PrintYear, which has no lock key.
			if meta.PublishYear != 0 && meta.PublishYearIsAudiobookRelease {
				meta.PublishYear = 0
				skip(f.Key)
			}
		case database.FieldKeyISBN10:
			if len(meta.ISBN) == 10 {
				meta.ISBN = ""
				skip(f.Key)
			}
		case database.FieldKeyISBN13:
			if meta.ISBN != "" && len(meta.ISBN) != 10 {
				meta.ISBN = ""
				skip(f.Key)
			}
		case database.FieldKeyASIN:
			if meta.ASIN != "" {
				meta.ASIN = ""
				skip(f.Key)
			}
		case database.FieldKeyGenre:
			if meta.Genre != "" {
				meta.Genre = ""
				skip(f.Key)
			}
		case database.FieldKeyDescription:
			if meta.Description != "" {
				meta.Description = ""
				skip(f.Key)
			}
		default:
			// A key in the vocabulary that this switch does not know how to
			// blank would be a hole in the guard. TestStripLockedFieldsCoversVocabulary
			// pins that this branch is unreachable.
			panic(fmt.Sprintf("metafetch: lock key %q has no StripLockedFields case", f.Key))
		}
	}
	return meta, skipped
}

// loadFieldLocks reads the book's lock set through the shared guard. Fail
// closed: the error is returned, never swallowed into an empty set.
func (mfs *Service) loadFieldLocks(bookID string) (database.FieldLocks, error) {
	if mfs == nil {
		return database.FieldLocks{}, fmt.Errorf("%w: nil service", database.ErrFieldLocksUnavailable)
	}
	return database.LoadFieldLocks(mfs.db, bookID)
}

// guardedApply is this package's entry to the shared chokepoint. It loads the
// locks (fail closed), strips locked fields from the candidate, and runs the
// apply body inside
// database.FieldLocks.Apply.
//
// Why strip AND restore: applyMetadataUnguarded has side effects on two locked
// fields -- it resolves/creates an Author row and rewrites the book_authors
// join for author_name, and resolves/creates a Series row for series_name.
// Restoring the id afterwards would leave those side effects behind, so the
// value is removed before the body ever sees it. Apply then guarantees that
// whatever the body did, no locked column leaves here changed; any key it had
// to restore is a body bug, and is reported alongside the stripped keys.
//
// It returns the stripped metadata (so callers persist provenance / tag against
// what was applied, or the full candidate if they prefer) and the skipped keys.
// source only labels the log lines.
//
// An error from the apply body (the author join could not be read or written)
// is returned; the caller must not persist the book then.
//
// It also returns the author join the apply read and wrote under the store's
// book_authors lock (nil when no author was applied), for commitApply's history.
func (mfs *Service) guardedApply(book *database.Book, meta metadata.BookMetadata, source string) (metadata.BookMetadata, []string, *AuthorCredits, error) {
	meta, skipped, credits, _, err := mfs.guardedApplyWith(book, meta, source, false, false)
	return meta, skipped, credits, err
}

// applyLocks is the lock set an apply honours. A metadata apply a PERSON
// picked by hand (the search dialog, the manual apply path: ApplyOptions not
// automatic) may overwrite a field only a repair locked
// (database.FieldLocks.WithoutRepairLocks): the repair lock is there to stop
// the scanner, auto-fetch and the nightly upgrade from restoring junk, not the
// owner from choosing a match (owner decision 2026-10-03). Every other apply
// honours it.
func applyLocks(locks database.FieldLocks, handPicked bool) database.FieldLocks {
	if handPicked {
		return locks.WithoutRepairLocks()
	}
	return locks
}

// guardedApplyWith is guardedApply; handPicked says a person picked this
// candidate (applyLocks). claimed lists the repair-locked keys the candidate
// carries a value for, which a hand-picked apply may write: the caller hands
// the ones it changed to database.ClaimRepairLocksLocked in the commit's hold
// of the book's field-state stripe (commitApplyUnderStripe). ownerPick says
// the owner picked this match for this book (ApplyOptions.ownerPicked), which
// lets the author step replace junk credits (applyAuthorCredit).
func (mfs *Service) guardedApplyWith(book *database.Book, meta metadata.BookMetadata, source string, handPicked, ownerPick bool) (metadata.BookMetadata, []string, *AuthorCredits, []string, error) {
	if book == nil {
		return meta, nil, nil, nil, fmt.Errorf("apply metadata: nil book")
	}
	locks, err := mfs.loadFieldLocks(book.ID)
	if err != nil {
		return meta, nil, nil, nil, fmt.Errorf("refusing to apply metadata to %s: %w", book.ID, err)
	}
	var claimed []string
	if handPicked {
		repairOnly := map[string]bool{}
		for _, f := range database.UserLockableFields {
			if locks.RepairLocked(f.Key) {
				repairOnly[f.Key] = true
			}
		}
		_, claimed = StripLockedFields(meta, repairOnly)
	}
	locks = applyLocks(locks, handPicked)
	meta, skipped := StripLockedFields(meta, locks.Set())
	// History is NOT recorded here: this runs before the apply body's IsBetter
	// checks and before the caller commits, so it recorded changes the apply
	// then refused. Callers record with RecordApplyHistory after the write.
	var bodyErr error
	var credits *AuthorCredits
	restored := locks.Apply(book, func(b *database.Book) { credits, bodyErr = mfs.applyMetadataUnguarded(b, meta, ownerPick) })
	if bodyErr != nil {
		return meta, nil, nil, nil, fmt.Errorf("apply metadata to %s: %w", book.ID, bodyErr)
	}
	if len(restored) > 0 {
		// Strip should have made this unreachable; if it fires, a new write in
		// applyMetadataUnguarded reaches a locked column by a route
		// StripLockedFields does not know about.
		fieldLockLog.Warn("metadata apply: apply body reached a locked column after strip; restored book_id=%s source=%s restored=%v",
			book.ID, logger.SanitizeLogValue(source), restored)
		skipped = mergeSkipped(skipped, restored)
	}
	if len(skipped) > 0 {
		fieldLockLog.Info("metadata apply: skipped user-locked fields book_id=%s source=%s skipped_locked=%v",
			book.ID, logger.SanitizeLogValue(source), skipped)
	}
	return meta, skipped, credits, claimed, nil
}

// fieldLockLog is this file's logger.New printf-style logger.
var fieldLockLog = logger.New("metafetch.fieldlocks")

// mergeSkipped unions two skipped-key lists in vocabulary order.
func mergeSkipped(a, b []string) []string {
	seen := map[string]bool{}
	for _, k := range a {
		seen[k] = true
	}
	for _, k := range b {
		seen[k] = true
	}
	var out []string
	for _, f := range database.UserLockableFields {
		if seen[f.Key] {
			out = append(out, f.Key)
		}
	}
	return out
}

// handPickedChangedLocks narrows claimed (the repair-locked keys a hand-picked
// apply was allowed to write) to the ones this apply actually wrote, which
// ClaimRepairLocksLocked then makes the person's lock. A key counts only when
// the apply's own working copy (applied) differs from the row it read (before)
// AND the committed row (committed) differs from it too: database.MergeBookChanges
// copies only the fields the apply changed, so a field it left alone keeps
// whatever a concurrent writer committed -- a revert that put the repair's old
// value back would otherwise read as "changed" against before, and the lock
// would be taken as the person's choice of a value they never picked. A
// candidate that merely agrees with the repair changes nothing and leaves the
// lock the repair's. author_name also counts when the apply changed the
// author credits, which move no column on a book that already has a primary
// author.
func handPickedChangedLocks(claimed []string, before, applied, committed *database.Book, credits *AuthorCredits) []string {
	var changed []string
	for _, k := range claimed {
		if (k == database.FieldKeyAuthorName && credits.Changed()) ||
			(database.LockedColumnChanged(k, before, applied) && database.LockedColumnChanged(k, before, committed)) {
			changed = append(changed, k)
		}
	}
	return changed
}
