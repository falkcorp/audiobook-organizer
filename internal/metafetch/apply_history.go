// file: internal/metafetch/apply_history.go
// guid: 4b9d7e21-0c3a-4f58-b6e2-8a1f5d3c9e07

package metafetch

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

var applyHistoryLog = logger.New("metafetch-apply-history")

// History field names that differ from the Book JSON name: the shared
// vocabulary in internal/books/store (book_edit_history.go), which the user-edit
// paths record with too.
const (
	historyFieldAuthor   = database.HistoryFieldAuthor
	historyFieldSeries   = database.HistoryFieldSeries
	historyFieldSeriesNo = database.HistoryFieldSeriesNo
)

var historyToJSON = database.HistoryFieldToJSON

func jsonToHistory(jsonName string) string {
	return database.HistoryFieldName(jsonName)
}

// ChangeTypeApplyUndo is the change_type of the rows UndoLastApply records.
const ChangeTypeApplyUndo = "undo"

// ChangeTypeApplyIncomplete marks an apply whose history rows were not all
// recorded. UndoLastApply refuses that batch, rather than undo part of it or
// reach past it to the apply before.
const ChangeTypeApplyIncomplete = "apply_incomplete"

// ErrApplyHistoryIncomplete: an apply's write committed but its history rows
// were not all recorded, so undo is refused for it.
var ErrApplyHistoryIncomplete = errors.New("the apply's change history was not fully recorded; it cannot be undone")

// ChangeTypeApplyOpJournaled marks a batch written by an apply that also
// journaled its steps as operation changes (the Repairs lane, which moves and
// repoints book_file rows and retires books alongside the book fields it
// records here). Undoing only this batch's book fields would leave the rest of
// that apply in place, so UndoLastApply refuses it and points at the
// operation revert. repairs.ChangeTypeApplyOpJournaled spells the same value.
const ChangeTypeApplyOpJournaled = "apply_op_journaled"

// ErrApplyUndoneFromOperation: the book's last apply was part of an
// operation-journaled apply; undo it from its operation instead.
var ErrApplyUndoneFromOperation = errors.New("the last apply on this book was a Repairs apply; undo it from its operation (Operations page, Revert)")

// ErrFieldAlreadyUndone: the newest change to the field is an undo. Treating
// that undo as a change to undo put the provider value back on a second click.
var ErrFieldAlreadyUndone = errors.New("the field's last change has already been undone")

// newApplyBatchID returns a random id shared by every history row one apply
// writes, so "undo last apply" can find exactly that apply's rows.
func newApplyBatchID() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("apply-%d", time.Now().UnixNano())
	}
	return "apply-" + hex.EncodeToString(b[:])
}

// RecordApplyHistory records one history row per Book field the apply
// actually changed, from the committed diff: before is the row as read before
// the apply (database.SnapshotBook), after is the row as written. It must run
// AFTER the write commits, so a value the apply's IsBetter checks refused, or a
// write that failed, is never recorded. credits is the book_authors join the
// apply read and wrote under the store's lock (nil when unknown); undo removes
// exactly the credits it added (undoAuthorCredits).
//
// Every row shares one batch id, which is returned ("" when nothing changed).
//
// A row that cannot be written is logged at Error; the batch is then marked
// incomplete (markApplyIncomplete) and ErrApplyHistoryIncomplete returned, so
// UndoLastApply refuses it instead of undoing part of it or an older apply.
func (mfs *Service) RecordApplyHistory(before, after *database.Book, credits *AuthorCredits, source string) (string, error) {
	return mfs.recordApplyHistory(before, after, credits, nil, source, "", nil)
}

// recordApplyHistory is RecordApplyHistory with the batch id fixed by the
// caller (ApplyOptions.BatchID); "" draws a fresh one. narrators is the
// book_narrators join around the write (nil when not read).
func (mfs *Service) recordApplyHistory(before, after *database.Book, credits *AuthorCredits, narrators *narratorCredits, source, fixedBatch string, by *database.ChangeActor) (string, error) {
	if before == nil || after == nil {
		return "", nil
	}
	batchOr := func() string {
		if fixedBatch != "" {
			return fixedBatch
		}
		return newApplyBatchID()
	}
	changed, err := changedForHistory(before, after, credits)
	if err != nil {
		batchID := batchOr()
		applyHistoryLog.Error("apply history for %s not recorded: %v", logger.SanitizeLogValue(after.ID), err)
		mfs.markApplyIncomplete(after.ID, batchID, source)
		return batchID, fmt.Errorf("%w: %v", ErrApplyHistoryIncomplete, err)
	}
	if len(changed) == 0 {
		return "", nil
	}
	batchID := batchOr()
	if err := mfs.recordRows(before, after, changed, credits, narrators, source, batchID, "fetched", by); err != nil {
		mfs.markApplyIncomplete(after.ID, batchID, source)
		return batchID, err
	}
	return batchID, nil
}

// changedForHistory is the columns before and after differ in, plus the author
// when only its credits changed.
//
// An add-only apply (applyAuthorCredit) can add an author credit without
// moving author_id, so the column diff alone would record nothing and the added
// credit could never be undone. The author row is recorded whenever the join
// that was written differs from the join that was read.
func changedForHistory(before, after *database.Book, credits *AuthorCredits) ([]string, error) {
	changed, err := database.ChangedBookFields(before, after)
	if err != nil {
		return nil, err
	}
	if credits.Changed() && !slices.Contains(changed, "author_id") {
		changed = append(changed, "author_id")
	}
	return changed, nil
}

// recordFieldRows records one history row of changeType per field that differs
// between before and after. An error means at least one row is missing; the
// caller decides what that costs.
func (mfs *Service) recordFieldRows(before, after *database.Book, credits *AuthorCredits, narrators *narratorCredits, source, batchID, changeType string) error {
	changed, err := changedForHistory(before, after, credits)
	if err != nil {
		return err
	}
	return mfs.recordRows(before, after, changed, credits, narrators, source, batchID, changeType, nil)
}

func (mfs *Service) recordRows(before, after *database.Book, changed []string, credits *AuthorCredits, narrators *narratorCredits, source, batchID, changeType string, by *database.ChangeActor) error {
	verb := "Applied"
	if changeType == database.ChangeTypeApplyMerge {
		verb = "Merge set"
	}
	failed := 0
	now := time.Now()
	activityTitle := after.Title
	if activityTitle == "" {
		activityTitle = after.ID
	}
	for _, jsonName := range changed {
		rec := &database.MetadataChangeRecord{
			BookID:     after.ID,
			Field:      jsonToHistory(jsonName),
			ChangeType: changeType,
			Source:     source,
			ChangedAt:  now,
			BatchID:    batchID,
			By:         by,
		}
		var oldVal, newVal string
		switch jsonName {
		case "author_id":
			oldVal, newVal = mfs.authorName(before.AuthorID), mfs.authorName(after.AuthorID)
			// The joins are the ones applyAuthorCredit read and wrote under
			// the store's book_authors lock, never a read taken around it: a
			// "before" read outside the lock could miss another apply's
			// credit, and undo would then remove it (#3410 review).
			known := credits != nil
			var prevJoin, newJoin []database.BookAuthor
			if known {
				prevJoin, newJoin = credits.Before, credits.After
				if oldVal == newVal {
					// Credits-only change (add-only append): show the lists.
					oldVal, newVal = mfs.authorCreditNames(prevJoin), mfs.authorCreditNames(newJoin)
				}
			}
			rec.PreviousRef = &database.MetadataChangeRef{AuthorID: before.AuthorID, BookAuthors: prevJoin, BookAuthorsKnown: known}
			rec.NewRef = &database.MetadataChangeRef{AuthorID: after.AuthorID, BookAuthors: newJoin, BookAuthorsKnown: known}
		case "series_id":
			oldVal, newVal = mfs.seriesName(before.SeriesID), mfs.seriesName(after.SeriesID)
			rec.PreviousRef = &database.MetadataChangeRef{SeriesID: before.SeriesID}
			rec.NewRef = &database.MetadataChangeRef{SeriesID: after.SeriesID}
		default:
			oldVal, _ = database.RenderBookField(before, jsonName)
			newVal, _ = database.RenderBookField(after, jsonName)
			if jsonName == historyFieldNarrator {
				rec.PreviousRef, rec.NewRef = narrators.refs()
			}
		}
		oldJSON, newJSON := jsonEncodeString(oldVal), jsonEncodeString(newVal)
		rec.PreviousValue, rec.NewValue = &oldJSON, &newJSON
		if err := mfs.db.RecordMetadataChange(rec); err != nil {
			failed++
			applyHistoryLog.Error("failed to record metadata change for %s.%s: %v", logger.SanitizeLogValue(after.ID), rec.Field, err)
		}
		if mfs.activityService != nil {
			_ = mfs.activityService.Record(database.ActivityEntry{
				Tier:    "change",
				Type:    "metadata_apply",
				Level:   "info",
				Source:  "background",
				BookID:  after.ID,
				Summary: fmt.Sprintf("%s: %s %s: %s → %s", activityTitle, verb, rec.Field, displayOrNone(truncateActivity(oldVal, 50)), truncateActivity(newVal, 50)),
				Details: map[string]any{"field": rec.Field, "old_value": oldVal, "new_value": newVal, "source": source, "batch_id": batchID},
			})
		}
	}
	if failed > 0 {
		return fmt.Errorf("%w: %d of %d rows of %s not recorded", ErrApplyHistoryIncomplete, failed, len(changed), after.ID)
	}
	return nil
}

// AuthorCredits is the book_authors join an apply read and the join it wrote,
// both taken inside the store's ModifyBookAuthors, under the book's
// book_authors lock. History records these as the author row's refs, and undo
// removes exactly After minus Before. A nil *AuthorCredits means the join is
// unknown; undo then refuses the author row. A path that does not write the
// join records Before == After, so undoing it removes no credit.
type AuthorCredits struct {
	Before []database.BookAuthor
	After  []database.BookAuthor
}

// Changed reports whether the apply changed the credit list, by the same
// comparison RecordApplyHistory uses to record the author row. A nil receiver
// (no author applied, or the join unknown) reports false.
func (c *AuthorCredits) Changed() bool {
	return c != nil && !sameAuthorCredits(c.Before, c.After)
}

// addedAuthorIDs is the set of author ids an author row's apply added to the
// join (NewRef minus PreviousRef). Author apply is add-only, so this is the
// whole of what undoing it may take away.
func addedAuthorIDs(r *database.MetadataChangeRecord) map[int]bool {
	out := map[int]bool{}
	if r.PreviousRef == nil || r.NewRef == nil {
		return out
	}
	prev := map[int]bool{}
	for _, ba := range r.PreviousRef.BookAuthors {
		prev[ba.AuthorID] = true
	}
	for _, ba := range r.NewRef.BookAuthors {
		if !prev[ba.AuthorID] {
			out[ba.AuthorID] = true
		}
	}
	return out
}

// creditedElsewhere reports whether a live author row other than self (not an
// undo row, and not in an undone batch) also added id. Undo leaves such an id
// in place, since another change still depends on it.
func creditedElsewhere(history []database.MetadataChangeRecord, self *database.MetadataChangeRecord, id int) bool {
	undone := map[string]bool{}
	for _, h := range history {
		if h.ChangeType == ChangeTypeApplyUndo && h.BatchID != "" {
			undone[h.BatchID] = true
		}
	}
	for i := range history {
		h := &history[i]
		if h.Field != historyFieldAuthor || h.ChangeType == ChangeTypeApplyUndo {
			continue
		}
		if h.BatchID != "" && undone[h.BatchID] {
			continue
		}
		if h.BatchID == self.BatchID && h.ChangedAt.Equal(self.ChangedAt) {
			continue
		}
		if addedAuthorIDs(h)[id] {
			return true
		}
	}
	return false
}

// droppedAuthorIDs is the set of author ids an author row's apply dropped
// from the join (PreviousRef minus NewRef): only an owner-picked apply that
// replaced junk credits drops any (applyAuthorCredit).
func droppedAuthorIDs(prev, next []database.BookAuthor) map[int]bool {
	have := make(map[int]bool, len(next))
	for _, ba := range next {
		have[ba.AuthorID] = true
	}
	out := map[int]bool{}
	for _, ba := range prev {
		if !have[ba.AuthorID] {
			out[ba.AuthorID] = true
		}
	}
	return out
}

// rewindCredits takes cur back across one apply that turned prev into next:
// it removes the ids in remove and puts back every credit the apply dropped
// that cur does not hold again. When the result credits exactly prev's
// authors, prev is returned as it was, so a junk replacement's reorder is
// undone too; otherwise the restored credits go after the others. Credits
// added since the apply stay either way.
func rewindCredits(cur, prev, next []database.BookAuthor, remove map[int]bool) ([]database.BookAuthor, bool) {
	kept := make([]database.BookAuthor, 0, len(cur)+len(prev))
	have := map[int]bool{}
	for _, ba := range cur {
		if remove[ba.AuthorID] {
			continue
		}
		kept = append(kept, ba)
		have[ba.AuthorID] = true
	}
	dropped := droppedAuthorIDs(prev, next)
	nextPos := 0
	for _, ba := range kept {
		if ba.Position >= nextPos {
			nextPos = ba.Position + 1
		}
	}
	for _, ba := range prev {
		if dropped[ba.AuthorID] && !have[ba.AuthorID] {
			ba.Position = nextPos
			nextPos++
			kept = append(kept, ba)
			have[ba.AuthorID] = true
		}
	}
	if len(dropped) > 0 && len(kept) == len(prev) {
		same := true
		for _, ba := range prev {
			if !have[ba.AuthorID] {
				same = false
				break
			}
		}
		if same {
			kept = append([]database.BookAuthor(nil), prev...)
		}
	}
	return kept, !sameAuthorCredits(cur, kept)
}

// undoAuthorCredits removes the credits an author row's apply added and puts
// back the ones it dropped (an owner-picked junk replacement), and nothing
// else, inside ModifyBookAuthors so it cannot race another credit write. It
// never overwrites the join with the row's PreviousRef wholesale: that list
// was the join at the apply's moment, and writing it back deleted every
// credit added since. A failure is logged and reported as AuthorCreditsLeft.
func (mfs *Service) undoAuthorCredits(bookID string, r *database.MetadataChangeRecord, history []database.MetadataChangeRecord, res *UndoApplyResult) {
	remove := addedAuthorIDs(r)
	for id := range remove {
		if creditedElsewhere(history, r, id) {
			delete(remove, id)
		}
	}
	var prev, next []database.BookAuthor
	if r.PreviousRef != nil && r.NewRef != nil {
		prev, next = r.PreviousRef.BookAuthors, r.NewRef.BookAuthors
	}
	if len(remove) == 0 && len(droppedAuthorIDs(prev, next)) == 0 {
		return
	}
	rewound := false
	_, err := mfs.db.ModifyBookAuthors(bookID, func(cur []database.BookAuthor) ([]database.BookAuthor, error) {
		out, changed := rewindCredits(cur, prev, next, remove)
		if !changed {
			return nil, database.ErrSkipBookAuthorsWrite
		}
		rewound = true
		return out, nil
	})
	if err != nil {
		applyHistoryLog.Error("undo: rewinding author credits changed by %s on %s failed: %v",
			logger.SanitizeLogValue(r.BatchID), logger.SanitizeLogValue(bookID), err)
		res.AuthorCreditsLeft = true
		return
	}
	if rewound {
		mfs.markCreditsUndone(bookID)
	}
}

// markCreditsUndone marks a book for write-back after an undo changed its
// author or narrator credits, which the files name. The undo's own column write
// marks nothing when only the credits had changed. It runs after the credits
// are stored: marked before, a write-back in between could write the old names
// and count the book as done.
func (mfs *Service) markCreditsUndone(bookID string) {
	if _, err := mfs.db.ModifyBook(bookID, func(row *database.Book) error {
		before := *row
		database.MarkTagChanges(&before, row, true)
		return nil
	}); err != nil {
		applyHistoryLog.Error("undo: the credits of %s are back but the book could not be marked for write-back; its files keep the undone names: %v",
			logger.SanitizeLogValue(bookID), err)
	}
}

// revertAuthorCredits takes back the author credits an apply wrote
// (credits.After minus credits.Before) and puts back any it dropped, when its
// commit wrote nothing (why). Author apply adds only, except an owner-picked
// junk replacement, which also drops; a later apply naming an added author
// found it already credited and added nothing, so removing it takes nothing
// of another apply's. The rewind runs under the book_authors lock, as undo
// does (undoAuthorCredits). A failure is logged at Error: the credits stay
// with no history row naming them.
func (mfs *Service) revertAuthorCredits(bookID string, credits *AuthorCredits, why error) {
	if !credits.Changed() {
		return
	}
	had := make(map[int]bool, len(credits.Before))
	for _, ba := range credits.Before {
		had[ba.AuthorID] = true
	}
	remove := map[int]bool{}
	for _, ba := range credits.After {
		if !had[ba.AuthorID] {
			remove[ba.AuthorID] = true
		}
	}
	dropped := droppedAuthorIDs(credits.Before, credits.After)
	if len(remove) == 0 && len(dropped) == 0 {
		return
	}
	_, err := mfs.db.ModifyBookAuthors(bookID, func(cur []database.BookAuthor) ([]database.BookAuthor, error) {
		out, changed := rewindCredits(cur, credits.Before, credits.After, remove)
		if !changed {
			return nil, database.ErrSkipBookAuthorsWrite
		}
		return out, nil
	})
	if err != nil {
		applyHistoryLog.Error("apply on %s was not committed (%v), and the author credits it changed could not be taken back; they stay with no history row: %v",
			logger.SanitizeLogValue(bookID), why, err)
		return
	}
	applyHistoryLog.Info("apply on %s was not committed (%v); took back the %d author credit(s) it added and restored %d it dropped",
		logger.SanitizeLogValue(bookID), why, len(remove), len(dropped))
}

// sameAuthorCredits reports whether two book_authors joins credit the same
// authors in the same roles and positions.
func sameAuthorCredits(a, b []database.BookAuthor) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].AuthorID != b[i].AuthorID || a[i].Role != b[i].Role || a[i].Position != b[i].Position {
			return false
		}
	}
	return true
}

// authorCreditNames renders a join as "Name1, Name2" for history display.
func (mfs *Service) authorCreditNames(credits []database.BookAuthor) string {
	names := make([]string, 0, len(credits))
	for _, ba := range credits {
		id := ba.AuthorID
		names = append(names, mfs.authorName(&id))
	}
	return strings.Join(names, ", ")
}

// markApplyIncomplete records that batchID's history is not complete, so
// UndoLastApply refuses the batch. If even this row cannot be written the
// apply leaves no trace in history, and undo could reach the apply before it;
// that is logged at Error.
func (mfs *Service) markApplyIncomplete(bookID, batchID, source string) {
	if err := mfs.db.RecordMetadataChange(&database.MetadataChangeRecord{
		BookID:     bookID,
		Field:      historyFieldApply,
		ChangeType: ChangeTypeApplyIncomplete,
		Source:     source,
		ChangedAt:  time.Now(),
		BatchID:    batchID,
	}); err != nil {
		applyHistoryLog.Error("apply %s on %s: neither its history nor the incomplete marker was recorded; undo last apply may reach an older apply: %v", batchID, logger.SanitizeLogValue(bookID), err)
	}
}

func (mfs *Service) authorName(id *int) string {
	if id == nil {
		return ""
	}
	if a, err := mfs.db.GetAuthorByID(*id); err == nil && a != nil {
		return a.Name
	}
	return ""
}

func (mfs *Service) seriesName(id *int) string {
	if id == nil {
		return ""
	}
	if s, err := mfs.db.GetSeriesByID(*id); err == nil && s != nil {
		return s.Name
	}
	return ""
}

// ErrNoApplyToUndo: the book has no recorded metadata apply left to undo.
var ErrNoApplyToUndo = errors.New("no metadata apply to undo")

// ErrApplyPredatesBatches: the book's only applies were recorded before
// history rows carried a batch id, so which rows belong to one apply is not
// known. Undoing a guessed set is what the old ±2s window did; it is refused.
var ErrApplyPredatesBatches = errors.New("the last metadata apply was recorded before applies were grouped; undo its fields one at a time")

// ErrApplyAlreadyUndone: the book's newest apply has already been undone.
// Undo-last-apply only ever undoes the newest apply; it does not walk back to
// an older one.
var ErrApplyAlreadyUndone = errors.New("the last metadata apply has already been undone")

// isApplyRow reports whether r was written by a metadata apply: a batched
// row, or a pre-batch "fetched" row that names its provider. The per-field
// state service also records "fetched" rows, with no source; those are not
// applies to the book row.
//
// A same-record merge's rows are not an apply either: the merge belongs to the
// apply that caused it, and is undone with it (undoMerges).
func isApplyRow(r *database.MetadataChangeRecord) bool {
	if r.ChangeType == ChangeTypeApplyUndo || isMergeRow(r) {
		return false
	}
	if r.BatchID != "" {
		return true
	}
	return r.ChangeType == "fetched" && r.Source != ""
}

// UndoApplyResult reports what UndoLastApply did with each field of the apply.
type UndoApplyResult struct {
	BatchID string `json:"batch_id"`
	Source  string `json:"source,omitempty"`
	// Reverted fields were set back to the value before the apply.
	Reverted []string `json:"reverted"`
	// ChangedSince fields no longer hold what the apply wrote; they were left.
	ChangedSince []string `json:"changed_since,omitempty"`
	// AlreadyRestored fields already hold the pre-apply value.
	AlreadyRestored []string `json:"already_restored,omitempty"`
	// Locked fields are user-locked; the undo does not write them.
	Locked []string `json:"locked,omitempty"`
	// Failed fields could not be restored (unparsable or unknown field).
	Failed []string `json:"failed,omitempty"`
	// FailedReasons says why a field in Failed or ChangedSince was refused
	// when the bare outcome does not (a series row that no longer exists, a
	// position whose series was not put back).
	FailedReasons map[string]string `json:"failed_reasons,omitempty"`
	// AuthorCreditsLeft is set when author_name was reverted but the
	// book_authors join changed since the apply (or was not recorded), so the
	// join was left as it is.
	AuthorCreditsLeft bool `json:"author_credits_left,omitempty"`
	// NarratorCreditsLeft is set when narrator was reverted but its
	// book_narrators credits were left: they changed since the apply, or the
	// apply did not record them.
	NarratorCreditsLeft bool `json:"narrator_credits_left,omitempty"`
	// RevertedTo is the history row's pre-change value that UndoFieldChange
	// put back, or found already back. Nil when nothing was restored.
	RevertedTo *string `json:"reverted_to,omitempty"`
	// Unmerged are the books the undo separated again: a same-record merge had
	// marked them merged into another copy.
	Unmerged []string `json:"unmerged,omitempty"`
	// LeftMerged is every book of such a merge that was not separated, and why.
	LeftMerged map[string]string `json:"left_merged,omitempty"`

	authorRefused []string
}

// UndoLastApply reverts the most recent metadata apply on a book: the rows of
// its newest history batch that has not been undone. Each field is put back
// only while it still holds exactly what the apply wrote (compare-and-set
// inside ModifyBook); a field edited since is left and reported. Nothing is
// written to the per-field override state -- the old undo stored the
// pre-apply value as a user override, which froze it against every later
// fetch and still left the book row holding the applied value.
func (mfs *Service) UndoLastApply(bookID string, by *database.ChangeActor) (*UndoApplyResult, error) {
	history, err := mfs.db.GetBookChangeHistory(bookID, 1<<30)
	if err != nil {
		return nil, fmt.Errorf("read change history: %w", err)
	}
	undone := undoneBatches(history)
	// The target is the newest apply on the book, full stop. An apply that
	// has already been undone is refused, never skipped: skipping it made a
	// second click revert the apply before it, which nobody asked for.
	var latest *database.MetadataChangeRecord
	for i := range history {
		r := &history[i]
		if !isApplyRow(r) {
			continue
		}
		if latest == nil || r.ChangedAt.After(latest.ChangedAt) {
			latest = r
		}
	}
	// A merge this book was part of since that apply goes back with it: the
	// books were merged because they carried the same record, which undoing
	// the apply takes away.
	merges := slices.DeleteFunc(liveMerges(history), func(m liveMerge) bool {
		return latest != nil && m.set.ApplyBatch != latest.BatchID && m.at.Before(latest.ChangedAt)
	})
	var refused error
	switch {
	case latest == nil:
		refused = ErrNoApplyToUndo
	case latest.BatchID == "":
		refused = ErrApplyPredatesBatches
	case undone[latest.BatchID]:
		refused = ErrApplyAlreadyUndone
	}
	if refused != nil {
		if len(merges) == 0 {
			return nil, refused
		}
		// The merge is the only thing left to undo on this book.
		res := &UndoApplyResult{BatchID: merges[0].batchID, Source: mergeHistorySource}
		return res, mfs.undoMerges(merges, res)
	}
	return mfs.undoBatch(bookID, latest.BatchID, latest.Source, history, true, merges, by)
}

// UndoApplyBatch reverts the one metadata apply whose change-history rows
// carry batchID on bookID, whether or not it is the book's newest, by the same
// per-field compare-and-set UndoLastApply uses: a field still holding what the
// apply wrote is put back, one edited since is left (ChangedSince). It is the
// op revert of a Repairs apply that journaled its history batch
// (undo.ChangeTypeMetadataApply): a later apply on the book does not stop it,
// because each field is checked on its own.
//
// ErrApplyAlreadyUndone when the batch's undo rows are already recorded
// (UndoLastApply or an earlier revert undid it); ErrNoApplyToUndo when no
// history row carries batchID; ErrApplyHistoryIncomplete when the apply's
// history was not fully written. An op-journaled marker does not refuse it:
// this IS the operation's revert.
func (mfs *Service) UndoApplyBatch(bookID, batchID string) (*UndoApplyResult, error) {
	if batchID == "" {
		return nil, ErrNoApplyToUndo
	}
	history, err := mfs.db.GetBookChangeHistory(bookID, 1<<30)
	if err != nil {
		return nil, fmt.Errorf("read change history: %w", err)
	}
	source := ""
	found := false
	for i := range history {
		r := &history[i]
		if r.BatchID != batchID {
			continue
		}
		if r.ChangeType == ChangeTypeApplyUndo {
			return nil, ErrApplyAlreadyUndone
		}
		found = true
		if source == "" {
			source = r.Source
		}
	}
	if !found {
		return nil, ErrNoApplyToUndo
	}
	merges := slices.DeleteFunc(liveMerges(history), func(m liveMerge) bool { return m.set.ApplyBatch != batchID })
	return mfs.undoBatch(bookID, batchID, source, history, false, merges, nil)
}

// undoBatch reverts the rows of batchID in history (the book's whole change
// history). refuseOpJournaled refuses a batch carrying the op-journaled
// marker, which only the operation's own revert may undo. merges are the
// same-record merges to take back with it, newest first; they go first, since
// they were written last.
func (mfs *Service) undoBatch(bookID, batchID, source string, history []database.MetadataChangeRecord, refuseOpJournaled bool, merges []liveMerge, by *database.ChangeActor) (*UndoApplyResult, error) {
	var rows []database.MetadataChangeRecord
	for _, r := range history {
		if r.BatchID != batchID || r.ChangeType == ChangeTypeApplyUndo {
			continue
		}
		// Some of this apply's rows were never written: undoing the rest
		// would leave the book half undone, so the apply is refused whole.
		if r.ChangeType == ChangeTypeApplyIncomplete {
			return nil, ErrApplyHistoryIncomplete
		}
		if r.ChangeType == ChangeTypeApplyOpJournaled {
			if refuseOpJournaled {
				return nil, ErrApplyUndoneFromOperation
			}
			continue
		}
		rows = append(rows, r)
	}
	if len(merges) == 0 {
		return mfs.undoRows(bookID, batchID, source, "undo-last-apply", rows, history, by)
	}
	var merged UndoApplyResult
	if err := mfs.undoMerges(merges, &merged); err != nil {
		return nil, err
	}
	res, err := mfs.undoRows(bookID, batchID, source, "undo-last-apply", rows, history, by)
	if res != nil {
		res.Unmerged, res.LeftMerged = merged.Unmerged, merged.LeftMerged
	}
	return res, err
}

// undoRows puts back each field of rows, the rows of one batch on one book,
// that still holds what the batch wrote, and records an undo row (source
// undoSource) for each it did.
func (mfs *Service) undoRows(bookID, batchID, source, undoSource string, rows, history []database.MetadataChangeRecord, by *database.ChangeActor) (*UndoApplyResult, error) {
	res := &UndoApplyResult{BatchID: batchID, Source: source}
	rows = mfs.dropUnrevertableAuthorRows(bookID, rows, res)
	var restoredLocked []string
	narratorsBefore, narratorsKnown := mfs.readNarratorCredits(bookID)
	updated, err := mfs.db.ModifyBook(bookID, func(row *database.Book) error {
		res.Reverted, res.ChangedSince, res.AlreadyRestored = nil, nil, nil
		res.Failed = slices.Clone(res.authorRefused)
		var lockErr error
		beforeUndo := *row
		restoredLocked, lockErr = database.ApplyRespectingLocks(mfs.db, row, func(b *database.Book) {
			res.FailedReasons = nil
			env := undoEnv{seriesExists: mfs.seriesExists, pair: batchSeriesRow(rows)}
			// The series link before its position: a position is put back
			// only into the series it was numbered in (undoOneField).
			for _, i := range seriesFirst(rows) {
				o, why := undoOneField(b, &rows[i], env)
				switch o {
				case undoReverted:
					res.Reverted = append(res.Reverted, rows[i].Field)
				case undoChangedSince:
					res.ChangedSince = append(res.ChangedSince, rows[i].Field)
				case undoAlready:
					res.AlreadyRestored = append(res.AlreadyRestored, rows[i].Field)
				default:
					res.Failed = append(res.Failed, rows[i].Field)
				}
				res.refusedBecause(rows[i].Field, why)
			}
		})
		if lockErr != nil {
			return lockErr
		}
		// A locked field was put back by the guard: it was not reverted.
		for _, key := range restoredLocked {
			if key == database.FieldKeySeriesName {
				key = historyFieldSeries
			}
			if idx := slices.Index(res.Reverted, key); idx >= 0 {
				res.Reverted = slices.Delete(res.Reverted, idx, idx+1)
				res.Locked = append(res.Locked, key)
			}
		}
		if len(res.Reverted) == 0 {
			return database.ErrSkipBookWrite
		}
		database.MarkTagChanges(&beforeUndo, row, false)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("undo apply %s on %s: %w", batchID, bookID, err)
	}
	if updated == nil {
		return nil, fmt.Errorf("undo apply: book %s not found", bookID)
	}

	// The book_authors join is a separate key, written after the row (kept out
	// of the callback like every other write). Only the credits this apply
	// ADDED are removed, atomically (undoAuthorCredits); a credit another
	// apply or an edit added since stays. An add-only apply usually leaves
	// author_id alone, so the column counts as already restored, and the
	// credits are still undone then.
	for i := range rows {
		if rows[i].Field != historyFieldAuthor {
			continue
		}
		if !slices.Contains(res.Reverted, historyFieldAuthor) && !slices.Contains(res.AlreadyRestored, historyFieldAuthor) {
			continue
		}
		mfs.undoAuthorCredits(bookID, &rows[i], history, res)
	}
	for i := range rows {
		if rows[i].Field == historyFieldNarrator &&
			(slices.Contains(res.Reverted, historyFieldNarrator) || slices.Contains(res.AlreadyRestored, historyFieldNarrator)) {
			mfs.undoNarratorCredits(bookID, &rows[i], narratorsBefore, narratorsKnown, res)
		}
	}

	now := time.Now()
	for _, r := range rows {
		if !slices.Contains(res.Reverted, r.Field) {
			continue
		}
		if err := mfs.db.RecordMetadataChange(&database.MetadataChangeRecord{
			BookID:        bookID,
			Field:         r.Field,
			PreviousValue: r.NewValue,
			NewValue:      r.PreviousValue,
			PreviousRef:   r.NewRef,
			NewRef:        r.PreviousRef,
			ChangeType:    ChangeTypeApplyUndo,
			Source:        undoSource,
			ChangedAt:     now,
			BatchID:       batchID,
			By:            by,
		}); err != nil {
			applyHistoryLog.Warn("undo apply: recording undo of %s.%s failed: %v", logger.SanitizeLogValue(bookID), r.Field, err)
		}
	}
	return res, nil
}

type undoOutcome int

const (
	undoFailed undoOutcome = iota
	undoReverted
	undoChangedSince
	undoAlready
)

func decodeHistoryValue(v *string) string {
	if v == nil {
		return ""
	}
	var s string
	if err := json.Unmarshal([]byte(*v), &s); err != nil {
		return *v
	}
	return s
}

// undoEnv is what undoOneField reads besides the book row: whether a series
// row exists, and the series row of the batch being undone (nil when the
// batch changed no series link).
type undoEnv struct {
	seriesExists func(id int) (bool, error)
	pair         *database.MetadataChangeRecord
}

// undoOneField is the compare-and-set for one history row, run on the row as
// read under the book's write stripe. It only touches the struct. why says
// why a row was refused when the outcome alone does not.
//
// Two rules beyond the compare-and-set keep a series undo from doing damage:
//   - a series link goes back only while its series row exists. The orphan
//     prune, a merge or a hand delete may have removed it since, and
//     restoring the id then leaves the book naming a series that does not
//     exist (the phantom-series damage, database/series_bookref.go);
//   - a series position goes back only into the series it was numbered in:
//     when the batch also changed the link (env.pair), the book must be in
//     that link's previous series by now (put back by the pair just before,
//     or already). A position restored into whatever series the book holds
//     now would number it in a series it was never numbered in.
func undoOneField(b *database.Book, r *database.MetadataChangeRecord, env undoEnv) (undoOutcome, string) {
	jsonName := r.Field
	if j, ok := historyToJSON[r.Field]; ok {
		jsonName = j
	}
	if jsonName == "author_id" || jsonName == "series_id" {
		if r.PreviousRef == nil || r.NewRef == nil {
			return undoFailed, ""
		}
		cur, prev, next := &b.AuthorID, r.PreviousRef.AuthorID, r.NewRef.AuthorID
		if jsonName == "series_id" {
			cur, prev, next = &b.SeriesID, r.PreviousRef.SeriesID, r.NewRef.SeriesID
		}
		switch {
		case eqIntPtr(*cur, next):
			if jsonName == "series_id" && prev != nil {
				if why := seriesGone(env, *prev); why != "" {
					return undoFailed, why
				}
			}
			*cur = copyIntPtr(prev)
			// The row can embed the author or series it was saved with, which
			// reads prefer to the id. (The store drops a series that no longer
			// fits its id by itself.)
			if jsonName == "author_id" {
				b.Author = nil
			}
			return undoReverted, ""
		case eqIntPtr(*cur, prev):
			return undoAlready, ""
		default:
			return undoChangedSince, ""
		}
	}
	if jsonName == "series_sequence" && env.pair != nil && env.pair.PreviousRef != nil &&
		!eqIntPtr(b.SeriesID, env.pair.PreviousRef.SeriesID) {
		return undoChangedSince, fmt.Sprintf("the book is not back in series %s, the series this position was numbered in; the position is not restored",
			intPtrText(env.pair.PreviousRef.SeriesID))
	}
	current, err := database.RenderBookField(b, jsonName)
	if err != nil {
		return undoFailed, ""
	}
	prev, next := decodeHistoryValue(r.PreviousValue), decodeHistoryValue(r.NewValue)
	switch {
	case current == next && prev != next:
		if database.RestoreRenderedBookField(b, jsonName, prev) != nil {
			return undoFailed, ""
		}
		return undoReverted, ""
	case current == prev:
		return undoAlready, ""
	default:
		return undoChangedSince, ""
	}
}

// seriesGone returns why series id cannot be linked again ("" when its row
// exists).
func seriesGone(env undoEnv, id int) string {
	if env.seriesExists == nil {
		return fmt.Sprintf("series %d cannot be checked (no series reader); the link is not restored", id)
	}
	ok, err := env.seriesExists(id)
	switch {
	case err != nil:
		return fmt.Sprintf("series %d could not be read (%v); the link is not restored", id, err)
	case !ok:
		return fmt.Sprintf("series %d no longer exists; restoring the link would leave the book naming a missing series", id)
	}
	return ""
}

// seriesExists reports whether series row id exists.
func (mfs *Service) seriesExists(id int) (bool, error) {
	s, err := mfs.db.GetSeriesByID(id)
	return s != nil, err
}

// batchSeriesRow returns the batch's series-link row, or nil.
func batchSeriesRow(rows []database.MetadataChangeRecord) *database.MetadataChangeRecord {
	for i := range rows {
		if historyJSONName(rows[i].Field) == "series_id" && rows[i].ChangeType != ChangeTypeApplyUndo {
			return &rows[i]
		}
	}
	return nil
}

// sameBatch returns the history rows of r's batch (r alone when it has none).
func sameBatch(history []database.MetadataChangeRecord, r *database.MetadataChangeRecord) []database.MetadataChangeRecord {
	if r.BatchID == "" {
		return []database.MetadataChangeRecord{*r}
	}
	var out []database.MetadataChangeRecord
	for _, h := range history {
		if h.BatchID == r.BatchID && h.ChangeType != ChangeTypeApplyUndo {
			out = append(out, h)
		}
	}
	return out
}

// seriesFirst returns rows' indexes with the series-link rows first, so the
// position rows after them see the link already put back.
func seriesFirst(rows []database.MetadataChangeRecord) []int {
	idx := make([]int, 0, len(rows))
	for i := range rows {
		if historyJSONName(rows[i].Field) == "series_id" {
			idx = append(idx, i)
		}
	}
	for i := range rows {
		if historyJSONName(rows[i].Field) != "series_id" {
			idx = append(idx, i)
		}
	}
	return idx
}

func historyJSONName(field string) string {
	if j, ok := historyToJSON[field]; ok {
		return j
	}
	return field
}

func intPtrText(p *int) string {
	if p == nil {
		return "(none)"
	}
	return strconv.Itoa(*p)
}

// refusedBecause records why field was refused, when there is a reason.
func (r *UndoApplyResult) refusedBecause(field, why string) {
	if why == "" {
		return
	}
	if r.FailedReasons == nil {
		r.FailedReasons = map[string]string{}
	}
	r.FailedReasons[field] = why
}

func eqIntPtr(a, b *int) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func copyIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// dropUnrevertableAuthorRows removes the author_name row from rows when the
// author column cannot go back together with the book_authors join: the join
// was not recorded (BookAuthorsKnown), or it no longer holds what the apply
// left. Reverting AuthorID alone would leave the join naming the applied
// author. The field is reported Failed.
func (mfs *Service) dropUnrevertableAuthorRows(bookID string, rows []database.MetadataChangeRecord, res *UndoApplyResult) []database.MetadataChangeRecord {
	out := rows[:0:0]
	for _, r := range rows {
		if r.Field != historyFieldAuthor {
			out = append(out, r)
			continue
		}
		// The refs must be known: they are the joins the apply read and wrote
		// under the store's lock, and undo removes exactly their difference.
		// This replaces an exact-match check of the current join against
		// NewRef. That check guarded a wholesale SetBookAuthors(PreviousRef)
		// which would have wiped any later credit. Undo now removes only this
		// apply's own additions, inside ModifyBookAuthors, so a later credit
		// survives and needs no refusal. An unreadable join still refuses.
		ok := r.PreviousRef != nil && r.NewRef != nil && r.PreviousRef.BookAuthorsKnown && r.NewRef.BookAuthorsKnown
		if ok {
			_, err := mfs.db.GetBookAuthors(bookID)
			ok = err == nil
		}
		if !ok {
			res.authorRefused = append(res.authorRefused, r.Field)
			res.AuthorCreditsLeft = true
			continue
		}
		out = append(out, r)
	}
	return out
}

// ErrFieldChangedSince: the field no longer holds the value its last change
// wrote, so undoing that change would overwrite a later edit.
var ErrFieldChangedSince = errors.New("the field has changed since; not undone")

// ErrFieldNotUndoable: the field's last change cannot be put back on the book
// row (no history, an unknown field, or an author/series row with no ids).
var ErrFieldNotUndoable = errors.New("the field's last change cannot be undone")

// changeTypeOverride is the change_type of the row a field lock with a value
// records.
const changeTypeOverride = "override"

// relockUndoneField makes the lock a hand edit left agree with the value its
// undo put back: the lock stays on that value, and a field that is empty again
// is free for a fetch to fill. The undo has landed, so a failure is logged.
func (mfs *Service) relockUndoneField(bookID, field, value string) {
	key := field
	switch field {
	case historyFieldSeries:
		key = database.FieldKeySeriesName
	case historyFieldSeriesNoTyped:
		key = database.FieldKeySeriesPosition
	}
	err := WithStateSnapshot(mfs.db, bookID, func(state map[string]metadataFieldState) error {
		entry, ok := state[key]
		if !ok || (entry.OverrideValue == nil && !entry.OverrideLocked) {
			return ErrNoStateChange
		}
		_, number := entry.OverrideValue.(float64)
		switch n, err := strconv.Atoi(value); {
		case value == "":
			entry.OverrideValue, entry.OverrideLocked = nil, false
		case number && err == nil:
			entry.OverrideValue = n
		default:
			entry.OverrideValue = value
		}
		entry.LockSource, entry.UpdatedAt = "", time.Now()
		state[key] = entry
		return nil
	})
	if err != nil {
		applyHistoryLog.Error("undo: %s of %s is back but its lock still holds the undone value: %v", field, logger.SanitizeLogValue(bookID), err)
	}
}

// historyFieldSeriesNoTyped is the history field of Book.SeriesPositionRaw.
const historyFieldSeriesNoTyped = "series_position_raw"

func newestRow(history []database.MetadataChangeRecord, field string) (newest *database.MetadataChangeRecord) {
	for i := range history {
		if r := &history[i]; r.Field == field && (newest == nil || r.ChangedAt.After(newest.ChangedAt)) {
			newest = r
		}
	}
	return newest
}

// UndoFieldChange undoes the newest recorded change to one field of a book,
// the single-field sibling of UndoLastApply: a compare-and-set on the book
// row inside ModifyBook, no override written, a refusal when the field has
// changed since. It used to store the previous value as a user override and
// leave the book row holding the changed value.
func (mfs *Service) UndoFieldChange(bookID, field string, by *database.ChangeActor) (*UndoApplyResult, error) {
	history, err := mfs.db.GetBookChangeHistory(bookID, 1<<30)
	if err != nil {
		return nil, fmt.Errorf("read change history: %w", err)
	}
	latest := newestRow(history, field)
	// A series number is two columns: the whole number, and the number as
	// typed ("2.5"), which reads prefer. One edit's rows for both go back
	// together, and an edit of 2.5 to 2.7 changed only the second.
	var typed *database.MetadataChangeRecord
	if field == database.HistoryFieldSeriesNo {
		if raw := newestRow(history, historyFieldSeriesNoTyped); raw != nil {
			if latest == nil || raw.ChangedAt.After(latest.ChangedAt) {
				latest, field = raw, historyFieldSeriesNoTyped
			} else if raw.ChangedAt.Equal(latest.ChangedAt) && raw.BatchID == latest.BatchID {
				typed = raw
			}
		}
	}
	if latest == nil {
		return nil, ErrNoApplyToUndo
	}
	// A merge is undone whole, on every book it touched: the pointer alone
	// would leave the book unmerged and still not its own primary.
	if latest.ChangeType == database.ChangeTypeApplyMergeSet ||
		(latest.ChangeType == database.ChangeTypeApplyMerge && (field == historyFieldMerged || field == historyFieldPrimary)) {
		merges := slices.DeleteFunc(liveMerges(history), func(m liveMerge) bool { return m.batchID != latest.BatchID })
		if len(merges) == 0 {
			return nil, ErrFieldAlreadyUndone
		}
		res := &UndoApplyResult{BatchID: latest.BatchID, Source: latest.Source}
		if err := mfs.undoMerges(merges, res); err != nil {
			return nil, err
		}
		res.Reverted, res.RevertedTo = []string{field}, latest.PreviousValue
		return res, nil
	}
	// The newest change is an undo: the field is already back. Undoing that
	// row would put the undone value back, which a second click must not do.
	if latest.ChangeType == ChangeTypeApplyUndo {
		return nil, ErrFieldAlreadyUndone
	}
	// A hand edit locks the field it changes, so that no fetch overwrites it.
	// That lock must not stop the person from taking their own edit back; the
	// field still has to hold what the edit wrote.
	handEdit := latest.ChangeType == database.ChangeTypeManual || latest.ChangeType == changeTypeOverride
	res := &UndoApplyResult{BatchID: latest.BatchID, Source: latest.Source}
	if latest.ChangeType == changeTypeOverride && latest.PreviousValue == nil {
		// Recorded before 2026-12-30: the row does not know what the book held.
		return res, ErrFieldNotUndoable
	}
	rows := []database.MetadataChangeRecord{*latest}
	rows = mfs.dropUnrevertableAuthorRows(bookID, rows, res)
	if len(rows) == 0 {
		return res, ErrFieldNotUndoable
	}
	var outcome undoOutcome
	var why string
	// A position is put back only into the series it was numbered in: the
	// series row of the same batch names it.
	env := undoEnv{seriesExists: mfs.seriesExists, pair: batchSeriesRow(sameBatch(history, latest))}
	narratorsBefore, narratorsKnown := mfs.readNarratorCredits(bookID)
	updated, err := mfs.db.ModifyBook(bookID, func(row *database.Book) error {
		beforeUndo := *row
		var restored []string
		if handEdit {
			outcome, why = undoOneField(row, &rows[0], env)
		} else {
			var lockErr error
			restored, lockErr = database.ApplyRespectingLocks(mfs.db, row, func(b *database.Book) {
				outcome, why = undoOneField(b, &rows[0], env)
			})
			if lockErr != nil {
				return lockErr
			}
		}
		if outcome == undoReverted && len(restored) > 0 {
			res.Locked = append(res.Locked, field)
			return database.ErrSkipBookWrite
		}
		if outcome != undoReverted {
			return database.ErrSkipBookWrite
		}
		if typed != nil {
			if o, _ := undoOneField(row, typed, undoEnv{}); o == undoChangedSince || o == undoFailed {
				outcome = o
				return database.ErrSkipBookWrite
			}
		}
		database.MarkTagChanges(&beforeUndo, row, false)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("undo %s on %s: %w", field, bookID, err)
	}
	if updated == nil {
		return nil, fmt.Errorf("undo: book %s not found", bookID)
	}
	switch {
	case len(res.Locked) > 0:
		return res, ErrFieldChangedSince
	case outcome == undoChangedSince:
		res.ChangedSince = []string{field}
		res.refusedBecause(field, why)
		return res, ErrFieldChangedSince
	case outcome == undoAlready:
		res.AlreadyRestored = []string{field}
		res.RevertedTo = rows[0].PreviousValue
		if field == historyFieldAuthor {
			// An add-only apply leaves author_id alone; its credits still go.
			mfs.undoAuthorCredits(bookID, &rows[0], history, res)
		}
		if field == historyFieldNarrator {
			mfs.undoNarratorCredits(bookID, &rows[0], narratorsBefore, narratorsKnown, res)
		}
		return res, nil
	case outcome != undoReverted:
		res.Failed = []string{field}
		res.refusedBecause(field, why)
		return res, ErrFieldNotUndoable
	}
	res.Reverted = []string{field}
	res.RevertedTo = rows[0].PreviousValue
	if typed != nil {
		res.RevertedTo = typed.PreviousValue
	}
	if handEdit {
		mfs.relockUndoneField(bookID, field, decodeHistoryValue(res.RevertedTo))
	}
	if field == historyFieldAuthor {
		mfs.undoAuthorCredits(bookID, &rows[0], history, res)
	}
	if field == historyFieldNarrator {
		mfs.undoNarratorCredits(bookID, &rows[0], narratorsBefore, narratorsKnown, res)
	}
	now := time.Now()
	for _, r := range []*database.MetadataChangeRecord{latest, typed} {
		if r == nil {
			continue
		}
		if err := mfs.db.RecordMetadataChange(&database.MetadataChangeRecord{
			BookID:        bookID,
			Field:         r.Field,
			PreviousValue: r.NewValue,
			NewValue:      r.PreviousValue,
			PreviousRef:   r.NewRef,
			NewRef:        r.PreviousRef,
			ChangeType:    ChangeTypeApplyUndo,
			Source:        "manual",
			ChangedAt:     now,
			By:            by,
		}); err != nil {
			applyHistoryLog.Warn("undo: recording undo of %s.%s failed: %v", logger.SanitizeLogValue(bookID), r.Field, err)
		}
	}
	return res, nil
}

// commitApply is the shared commit, with an optional guard run on the fresh row
// under the book's write lock, before anything is merged. A guard error
// aborts the write (nil book, the guard's error). The automatic apply uses
// it to re-check "no match": its earlier check read a row that can be
// minutes old in a bulk run, and the owner may have marked the book since.
//
// The author credits (credits) were written before this commit, under the
// book_authors lock (applyAuthorCredit). When nothing is committed -- a
// guard refused (no_match, the caller's Guard, the owner's rejection) or
// the write failed -- they are taken back (revertAuthorCredits): no history
// row describes them, so undo could never remove them, and a refused apply
// must leave the book as it was.
//
// batchID fixes the history batch id (ApplyOptions.BatchID); "" draws one.
func (mfs *Service) commitApply(id string, before, book *database.Book, credits *AuthorCredits, source, batchID string, guard func(fresh *database.Book) error) (committed *database.Book, err error) {
	return mfs.commitApplyUnderStripe(id, before, book, credits, source, batchID, guard, nil, nil)
}

// commitApplyUnderStripe is commitApply with an optional underStripe step that
// runs on the committed row while the book's field-state stripe
// (database.LockMetadataState) is still held. The stripe is taken BEFORE the
// book write and released straight after underStripe returns -- field-state
// stripe first, then the book write stripe, the lock order the operation
// revert uses -- so a concurrent revert of a repair either runs wholly before
// this apply or wholly after the lock work underStripe does. The hand-picked
// apply uses it to claim the repair locks of the fields it changed
// (database.ClaimRepairLocksLocked): claimed after the commit with the stripe
// released in between, a revert's lock lift landed in the gap and the claim
// found nothing to claim (TODO CLAIM-LOCK-RACE). History is recorded after
// the release: its writes are not part of the lock decision and nothing slow
// runs under the stripe. underStripe must not take a field-state stripe
// itself (not reentrant) and must do quick store work only. A nil underStripe
// takes no stripe at all, so the other callers pay nothing.
func (mfs *Service) commitApplyUnderStripe(id string, before, book *database.Book, credits *AuthorCredits, source, batchID string, guard func(fresh *database.Book) error, underStripe func(committed *database.Book), by *database.ChangeActor) (committed *database.Book, err error) {
	defer func() {
		if committed == nil {
			mfs.revertAuthorCredits(id, credits, err)
		}
	}()
	var mergedFields []string
	narratorsBefore, narratorsKnown := mfs.readNarratorCredits(id)
	updated, err := func() (*database.Book, error) {
		if underStripe != nil {
			defer database.LockMetadataState(id)()
		}
		u, mErr := mfs.db.ModifyBook(id, func(fresh *database.Book) error {
			if guard != nil {
				if gErr := guard(fresh); gErr != nil {
					return gErr
				}
			}
			var mergeErr error
			old := *fresh
			mergedFields, mergeErr = database.MergeBookChanges(fresh, before, book)
			if mergeErr == nil {
				database.MarkTagChanges(&old, fresh, credits != nil)
			}
			return mergeErr
		})
		if mErr == nil && u != nil && underStripe != nil {
			underStripe(u)
		}
		return u, mErr
	}()
	if err != nil {
		return nil, fmt.Errorf("failed to update book: %w", err)
	}
	if updated == nil {
		return nil, fmt.Errorf("update book %s: store reported success but returned no book", id)
	}
	// The new values are read from the committed row, so a value the store
	// normalised on write is recorded as stored and undo's compare-and-set
	// matches it.
	written, snapErr := database.SnapshotBook(before)
	if snapErr == nil {
		snapErr = database.CopyBookFields(written, updated, mergedFields)
	}
	if snapErr != nil {
		applyHistoryLog.Error("apply history for %s not recorded: %v", logger.SanitizeLogValue(id), snapErr)
		incomplete := batchID
		if incomplete == "" {
			incomplete = newApplyBatchID()
		}
		mfs.markApplyIncomplete(id, incomplete, source)
		return updated, fmt.Errorf("%w: %v", ErrApplyHistoryIncomplete, snapErr)
	}
	if _, herr := mfs.recordApplyHistory(before, written, credits, mfs.narratorCreditsAfter(id, narratorsBefore, narratorsKnown), source, batchID, by); herr != nil {
		return updated, herr
	}
	return updated, nil
}
