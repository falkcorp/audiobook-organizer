// file: internal/metafetch/apply_narrators_undo.go
// guid: e8994f77-9692-47cb-934e-6d6c15046d15

package metafetch

import (
	"slices"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

const historyFieldNarrator = "narrator"

// narratorCredits is the book_narrators join on both sides of a book write
// that changed the Narrator column. The store re-credits the new readers after
// such a write (syncNarratorJunctionAfterWrite), and only when the column is
// not empty: an undo back to "no reader" leaves the credit behind, and the
// book page and ABS prefer the credit over the column. The history row carries
// both joins so undo can put the old one back.
type narratorCredits struct {
	Before, After []database.BookNarrator
}

// narratorCreditModifier is the atomic compare-and-set half of
// database.BookCreditsModifier, a capability the Store union does not carry.
type narratorCreditModifier interface {
	ModifyBookNarrators(bookID string, fn func([]database.BookNarrator) ([]database.BookNarrator, error)) ([]database.BookNarrator, error)
}

// readNarratorCredits reads a book's join for a history row or an undo; ok is
// false when it cannot be read, which is logged.
func (mfs *Service) readNarratorCredits(bookID string) (rows []database.BookNarrator, ok bool) {
	rows, err := mfs.db.GetBookNarrators(bookID)
	if err != nil {
		applyHistoryLog.Warn("narrator credits of %s not readable: %v", logger.SanitizeLogValue(bookID), err)
		return nil, false
	}
	return rows, true
}

// narratorCreditsAfter pairs a join read just before a book write with the one
// the write left; nil (not recorded) when either is unknown.
func (mfs *Service) narratorCreditsAfter(bookID string, before []database.BookNarrator, beforeKnown bool) *narratorCredits {
	if !beforeKnown {
		return nil
	}
	after, ok := mfs.readNarratorCredits(bookID)
	if !ok {
		return nil
	}
	return &narratorCredits{Before: before, After: after}
}

// refs returns the history refs of c; nil refs when the joins are unknown.
func (c *narratorCredits) refs() (prev, next *database.MetadataChangeRef) {
	if c == nil {
		return nil, nil
	}
	return &database.MetadataChangeRef{BookNarrators: c.Before, BookNarratorsKnown: true},
		&database.MetadataChangeRef{BookNarrators: c.After, BookNarratorsKnown: true}
}

// undoNarratorCredits puts back the narrator credits row r's apply replaced.
// beforeUndo is the join as read before the undo wrote the Narrator column
// (beforeKnown false when unreadable): the column write re-credits a non-empty
// old reader itself, so the join must be compared with what the apply left
// before that write. Only a join the apply left is replaced; one changed since
// stays and is reported as NarratorCreditsLeft, as is a row that does not
// record the joins while the book still has credits its text no longer names.
func (mfs *Service) undoNarratorCredits(bookID string, r *database.MetadataChangeRecord, beforeUndo []database.BookNarrator, beforeKnown bool, res *UndoApplyResult) {
	if r.PreviousRef == nil || r.NewRef == nil || !r.PreviousRef.BookNarratorsKnown || !r.NewRef.BookNarratorsKnown {
		// The store re-credits a non-empty reader by itself.
		if decodeHistoryValue(r.PreviousValue) == "" && (!beforeKnown || len(beforeUndo) > 0) {
			res.NarratorCreditsLeft = true
		}
		return
	}
	prev, next := r.PreviousRef.BookNarrators, r.NewRef.BookNarrators
	// Already back counts too: the undo's own column write may just have
	// re-credited the join from the old text.
	if !beforeKnown || (!slices.Equal(beforeUndo, next) && !slices.Equal(beforeUndo, prev)) {
		res.NarratorCreditsLeft = true
		return
	}
	modifier, ok := database.AsCapability[narratorCreditModifier](mfs.db)
	if !ok {
		applyHistoryLog.Error("undo: this store cannot change narrator credits (ModifyBookNarrators); those of %s stay", logger.SanitizeLogValue(bookID))
		res.NarratorCreditsLeft = true
		return
	}
	afterWrite, ok := mfs.readNarratorCredits(bookID)
	if !ok {
		res.NarratorCreditsLeft = true
		return
	}
	left, restored := false, false
	_, err := modifier.ModifyBookNarrators(bookID, func(cur []database.BookNarrator) ([]database.BookNarrator, error) {
		left = !slices.Equal(cur, afterWrite)
		if left || slices.Equal(cur, prev) {
			return nil, database.ErrSkipBookNarratorsWrite
		}
		restored = true
		return slices.Clone(prev), nil
	})
	if err != nil {
		applyHistoryLog.Error("undo: putting back the narrator credits changed by %s on %s failed: %v",
			logger.SanitizeLogValue(r.BatchID), logger.SanitizeLogValue(bookID), err)
	}
	if left || err != nil {
		res.NarratorCreditsLeft = true
		return
	}
	if restored {
		mfs.markCreditsUndone(bookID)
	}
}
