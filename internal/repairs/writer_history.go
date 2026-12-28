// file: internal/repairs/writer_history.go
// guid: 00dad0e6-6243-4100-875e-bbe6f68ba728

package repairs

import (
	"encoding/json"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/oklog/ulid/v2"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// bookHistory records a writer's book-field history: one metadata-history row
// per changed tracked field, all under one batch id per write, plus the
// markers undo-last-apply reads. Safe for concurrent use.
type bookHistory struct {
	rec                             HistoryRecorder
	source, changeType, batchPrefix string
	log                             logger.LevelLogger
	rows, failed                    atomic.Int64
}

// newBookHistory builds a bookHistory. source and changeType go on every row;
// batchPrefix starts every batch id.
func newBookHistory(rec HistoryRecorder, source, changeType, batchPrefix string, log logger.LevelLogger) *bookHistory {
	return &bookHistory{rec: rec, source: source, changeType: changeType, batchPrefix: batchPrefix, log: log}
}

// recording reports whether h has a recorder to write rows to.
func (h *bookHistory) recording() bool { return h.rec != nil }

// recorded is how many history rows were recorded.
func (h *bookHistory) recorded() int { return int(h.rows.Load()) }

// lost is how many history rows could not be recorded.
func (h *bookHistory) lost() int { return int(h.failed.Load()) }

// newBatchID returns a fresh batch id.
func (h *bookHistory) newBatchID() string { return h.batchPrefix + ulid.Make().String() }

// recordDiff records one row per tracked field that differs between before
// and after, all in batchID (newBatchID; the caller mints it so it can name
// the batch), and returns the changed field names in
// database.TrackedBookFields order. journaled marks a book that also has operation change rows (its
// batch gets the apply_op_journaled marker). A row that cannot be recorded
// makes the batch apply_incomplete. With no recorder it records nothing but
// still reports the changes.
func (h *bookHistory) recordDiff(bookID, batchID string, before, after *database.Book, journaled bool) (changed []string) {
	now := time.Now()
	failed := 0
	for _, field := range database.TrackedBookFields() {
		oldV, oerr := database.RenderBookField(before, field)
		newV, nerr := database.RenderBookField(after, field)
		if oerr != nil || nerr != nil || oldV == newV {
			continue
		}
		changed = append(changed, field)
		if h.rec == nil {
			continue
		}
		oldJSON, newJSON := jsonString(oldV), jsonString(newV)
		rec := &database.MetadataChangeRecord{
			BookID: bookID, Field: field, PreviousValue: &oldJSON, NewValue: &newJSON,
			ChangeType: h.changeType, Source: h.source, ChangedAt: now, BatchID: batchID,
		}
		// "Undo last apply" restores a foreign-key column from the row's refs,
		// never from the rendered value, and fails the field without them; a
		// series_id write through the Writer was not undoable until these
		// were recorded. author_id is left without refs on purpose: undo of
		// that column also needs the book_authors join (BookAuthorsKnown),
		// which the Writer does not read, and reverting the column alone
		// would leave the join naming the new author.
		if field == "series_id" {
			rec.PreviousRef = &database.MetadataChangeRef{SeriesID: copyInt(before.SeriesID)}
			rec.NewRef = &database.MetadataChangeRef{SeriesID: copyInt(after.SeriesID)}
		}
		if err := h.rec.RecordMetadataChange(rec); err != nil {
			failed++
			h.log.Warn("%s: history row not recorded (the write itself committed): book_id=%s field=%s err=%s",
				h.source, logger.SanitizeLogValue(bookID), field, logger.SanitizeLogValue(err.Error()))
			continue
		}
		h.rows.Add(1)
	}
	if h.rec == nil {
		return changed
	}
	if len(changed) > 0 && journaled {
		if err := h.recordMarker(bookID, ChangeTypeApplyOpJournaled, batchID, now); err != nil {
			// Without the marker, undo-last-apply would revert this batch's
			// fields alone; fall through to the incomplete marker, which it
			// also refuses.
			failed++
			h.log.Warn("%s: op-journaled marker not recorded: book_id=%s batch_id=%s err=%s",
				h.source, logger.SanitizeLogValue(bookID), batchID, logger.SanitizeLogValue(err.Error()))
		}
	}
	if failed > 0 {
		h.failed.Add(int64(failed))
		if err := h.recordMarker(bookID, ChangeTypeApplyIncomplete, batchID, now); err != nil {
			h.log.Error("%s: neither the history nor the incomplete marker was recorded: book_id=%s batch_id=%s err=%s",
				h.source, logger.SanitizeLogValue(bookID), batchID, logger.SanitizeLogValue(err.Error()))
		}
	}
	return changed
}

// recordField records one already-rendered field change (values are JSON
// strings) in batchID, counting it as recorded or failed.
func (h *bookHistory) recordField(bookID, field, oldJSON, newJSON, batchID string, at time.Time) {
	if h.rec == nil {
		return
	}
	if err := h.rec.RecordMetadataChange(&database.MetadataChangeRecord{
		BookID: bookID, Field: field, PreviousValue: &oldJSON, NewValue: &newJSON,
		ChangeType: h.changeType, Source: h.source, ChangedAt: at, BatchID: batchID,
	}); err != nil {
		h.failed.Add(1)
		h.log.Warn("%s: history row not recorded (the write itself committed): book_id=%s field=%s err=%s",
			h.source, logger.SanitizeLogValue(bookID), field, logger.SanitizeLogValue(err.Error()))
		return
	}
	h.rows.Add(1)
}

// recordMarker records an undo-last-apply marker row (apply_incomplete or
// apply_op_journaled) in batchID.
func (h *bookHistory) recordMarker(bookID, changeType, batchID string, at time.Time) error {
	if h.rec == nil {
		return nil
	}
	return h.rec.RecordMetadataChange(&database.MetadataChangeRecord{
		BookID: bookID, Field: "apply", ChangeType: changeType,
		Source: h.source, ChangedAt: at, BatchID: batchID,
	})
}

// jsonString encodes s as a JSON string. Marshalling a Go string cannot
// fail; the fallback only satisfies the linter.
func jsonString(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		return strconv.Quote(s)
	}
	return string(b)
}

func copyInt(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
