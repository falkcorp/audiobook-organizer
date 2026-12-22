// file: internal/metafetch/queued_apply_history.go
// guid: de7ac5f2-cd18-4dc9-8b95-a2f28a9fb8b5

package metafetch

import (
	"fmt"
	"slices"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// The queued single-book apply (metadata.apply-when-scanned) is enqueued
// because the library scan is reading the book, and it runs after the scan
// has moved on. Between the two, the scanner's merge almost always rewrites
// the row from the file's tags -- that must NOT stop the apply. What must stop
// it is a LATER EDIT: another apply, a manual edit, an undo, a bulk update, a
// repair. Those writers record metadata change history, and since 2026-10-06
// so does the scanner -- under database.ChangeTypeScan, which is listed below
// as not an edit. So the queued apply compares change history, not the row:
//
//   - at enqueue, ApplyEditMark records the newest field-edit history row;
//   - at run (under the book's scan lock), ApplyEditsSince lists the rows
//     newer than that mark. Rows carrying the op's own batch id mean the apply
//     already landed (a re-run after a restart); any other row is a later
//     edit and the apply refuses.

// fileSideChangeTypes are history rows that record file work (rename, tag
// write-back, cover archive) or the store's own bookkeeping (a dropped stale
// series object, database.ChangeTypeSeriesObjectDrop, which any write of the
// row records, the scanner's included), not a change to a field the apply
// writes. The scanner's own merge (database.ChangeTypeScan) is listed for the
// reason the header gives: the scan reading the book is why the apply was
// queued. Its identity columns (title, author, series) are held on existing
// rows, so what it records is file-side or a fill of an empty field. A
// same-record merge (apply_merge.go) is the side effect of another book's apply
// and only fills empty fields here, so it must not refuse the match a person
// queued for this one.
var fileSideChangeTypes = []string{"rename", "write-back", "cover-archive", database.ChangeTypeSeriesObjectDrop,
	database.ChangeTypeScan, database.ChangeTypeApplyMerge, database.ChangeTypeApplyMergeSet}

// nonApplyHistoryFields are Book fields no metadata apply writes, whoever changes
// them. A history row for one is not a later edit of anything the queued
// apply would write, so it cannot conflict with it and must not refuse it;
// any other field still does, whatever wrote it (a repair included).
//
//   - added_at: when the user added the book. Copy-organize sets it on a new
//     copy and maintenance.added-at-from-source backfills it on old ones
//     (2026-12-02); a metadata candidate carries no such date. Without this
//     entry every book the backfill dated would refuse its queued apply.
var nonApplyHistoryFields = []string{"added_at"}

// isFieldEdit reports whether a history row is a later edit for the queued
// apply: a field change (not file-side work or the scanner's merge) of a
// field a metadata apply writes.
func isFieldEdit(r database.MetadataChangeRecord) bool {
	return !slices.Contains(fileSideChangeTypes, r.ChangeType) && !slices.Contains(nonApplyHistoryFields, r.Field)
}

// ApplyEditMark returns the ChangedAt (Unix nanoseconds) of the book's newest
// field-edit history row, or 0 when it has none.
func (mfs *Service) ApplyEditMark(bookID string) (int64, error) {
	history, err := mfs.db.GetBookChangeHistory(bookID, 1<<30)
	if err != nil {
		return 0, fmt.Errorf("read change history of %s: %w", bookID, err)
	}
	var mark int64
	for _, r := range history {
		if isFieldEdit(r) {
			mark = max(mark, r.ChangedAt.UnixNano())
		}
	}
	return mark, nil
}

// QueuedApplyEdits is what ApplyEditsSince found after the mark.
type QueuedApplyEdits struct {
	// OwnApplied: a row carries ownBatch -- this apply already committed.
	OwnApplied bool
	// Others are the later edits by anyone else, as "field (change type,
	// source)" labels, sorted.
	Others []string
}

// ApplyEditsSince lists the field-edit history rows of bookID newer than mark
// (ApplyEditMark). The whole history is read: the store orders it by field,
// not by time, so a limit would cut arbitrary rows.
func (mfs *Service) ApplyEditsSince(bookID string, mark int64, ownBatch string) (QueuedApplyEdits, error) {
	var out QueuedApplyEdits
	history, err := mfs.db.GetBookChangeHistory(bookID, 1<<30)
	if err != nil {
		return out, fmt.Errorf("read change history of %s: %w", bookID, err)
	}
	for _, r := range history {
		if !isFieldEdit(r) || r.ChangedAt.UnixNano() <= mark {
			continue
		}
		if ownBatch != "" && r.BatchID == ownBatch {
			out.OwnApplied = true
			continue
		}
		label := r.Field + " (" + r.ChangeType
		if r.Source != "" {
			label += ", " + r.Source
		}
		out.Others = append(out.Others, label+")")
	}
	slices.Sort(out.Others)
	out.Others = slices.Compact(out.Others)
	return out, nil
}
