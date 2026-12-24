// file: internal/undo/restorable.go
// guid: 6c1f0e9a-4b27-4d3e-9a58-e2b7c41d0f93

package undo

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// This file is the single classifier for "can POST /operations/:id/revert
// reverse this change row?". Two callers must agree on the answer:
//
//   - audiobooks.RevertService.RevertOperation, which does the reversal and
//     marks only restored rows reverted;
//   - PreflightUndoConflictsFromChanges, whose report the UI turns into the "Undo N
//     change(s)?" confirmation before it calls that endpoint.
//
// When they disagreed, the preflight counted 1,742 author_delete rows as safe
// and the revert then refused every one of them.
//
// Rows that are NOT restorable are ledger records of a step with no automatic
// reversal:
//
//   - author_delete: maintenance.purge-empty-authors and author-duplicate-merge
//     (journalAuthorMerge). The API author merge and the AI scan apply
//     (server/entities_ops.go) journal restorable author_merge_credits /
//     author_merge_delete rows instead (undo/author_merge.go).
//   - narrator_delete: maintenance.purge-empty-narrators, and
//     maintenance.credits-backfill when it deletes a record it created that
//     no book credits. Reverting a credits-backfill operation therefore
//     reports its narrator_delete rows (and its narrator_create_intent rows,
//     ChangeTypeNarratorCreateIntent) as not restorable; its book rows are
//     still reverted.
//   - series_delete / series_merge: series dedup and the duplicates-handler
//     series merge. Nothing can recreate a deleted series row under its old
//     id (CreateSeries mints a new one).
//   - metadata_update on a field outside revertableBookFields, e.g. the
//     author_id rows maintenance.author-duplicate-merge and author-id-repair
//     wrote before 2026-10-15 (they now journal author_merge_* and
//     author_id_repoint rows) and author-path-link still writes. Two fields are left out on
//     purpose because a field write cannot reverse what the row records:
//   - version_group_id (organizer version-copy path): the row always says
//     OldValue "" even when the book had already joined that group, so a
//     restore would pull a book out of a group organize never put it in; and
//     the same write also demoted the book (IsPrimaryVersion=false,
//     LibraryState=organized_source) and created the organized copy, none of
//     which the row records or a field write undoes.
//   - series_name: the book-scoped rows dedup.MergeSeries wrote before
//     series_rename existed. They record a Series rename but carry no series
//     id, so there is no way to tell which series to rename back; they stay
//     record-only rather than guessing one by name.
//   - series_rename without a SeriesID (malformed).
//   - book_file_create (maintenance.fs-regroup-xml): reversing it would delete
//     a book_file row, which no repair may do. The op creates a row only on
//     the book whose path it is, so the row left behind fills that book's gap.
//   - book_file_version_link (maintenance.relink-pre-fix-imports): undoing
//     it would unlink a row from its own version, restoring the orphan the
//     repair fixed. It has no revert case on purpose.
//   - any change type the revert engine has no case for (e.g. db_update,
//     dir_create).
//
// series_rename rows (dedup.MergeSeries, carrying SeriesID) are restorable:
// the revert renames the series back to OldValue, after CheckRestoreReferent
// has confirmed the rename can land without clobbering anything.
//
// A restorable row that writes to a book is refused when the book no longer
// exists or cannot be read (CheckRestoreBook). A soft-deleted book is still
// there, and the revert restores it.

// ChangeTypeSeriesRename is the series-scoped change row for a Series rename:
// SeriesID names the series, OldValue/NewValue are the names before and after.
const ChangeTypeSeriesRename = "series_rename"

// Change types maintenance.fs-regroup-xml writes when it merges chapter
// fragments into one book. The two book_file row types name the row in
// FieldName as "book_file:<id>" (see BookFileIDFromField).
const (
	// ChangeTypeBookFileReassign: one book_file row moved from the book
	// OldValue to the book BookID (== NewValue). Restorable: the row moves
	// back, and the store refuses when it is no longer under BookID.
	ChangeTypeBookFileReassign = "book_file_reassign"
	// ChangeTypeBookFileTrack: the row's track number went OldValue ->
	// NewValue. Restorable.
	ChangeTypeBookFileTrack = "book_file_track"
	// ChangeTypeBookPathUpdate: the book's file_path went OldValue -> NewValue
	// with nothing moved on disk. Restorable. It is not a metadata_update
	// file_path row because other ops write those beside a real file move,
	// where restoring the field alone would point the book at a file that is
	// not there.
	ChangeTypeBookPathUpdate = "book_path_update"
	// ChangeTypeBookFileMove: the file of the book_file row named in
	// FieldName ("book_file:<id>") was moved on disk from OldValue to
	// NewValue and the row repointed with it -- one per file of a multi-file
	// book the organizer moved in place (the book's own path change is a
	// separate book_path_update). Restorable: the file moves back and the row
	// is repointed, while the row still names NewValue and OldValue is free.
	ChangeTypeBookFileMove = "book_file_move"
	// ChangeTypeBookSoftDelete: the book was marked for deletion. Restorable:
	// the mark is cleared.
	ChangeTypeBookSoftDelete = "book_soft_delete"
	// ChangeTypeBookFileCreate: a book_file row was created (NewValue is its
	// path). Record-only; see the list above.
	ChangeTypeBookFileCreate = "book_file_create"
	// ChangeTypeBookPrimaryDemote: a retired book's is_primary_version went
	// OldValue ("true", "false", or "" for unset) -> "false". Restorable.
	ChangeTypeBookPrimaryDemote = "book_primary_demote"
	// ChangeTypeBookPrimaryHandoff: after retiring BookID (a primary it
	// demoted), the operation gave the book's version group (NewValue) a
	// primary again (versionprimary.EnsureSinglePrimary). A ledger note,
	// written only once the hand-off succeeded, so it is evidence the
	// operation changed the group's flags: it makes undo.RevertPlan.
	// ChangedPrimary true for BookID, and the revert's settle pass
	// (audiobooks.RevertService.settleGroups) names BookID an original of
	// its group. Restorable with nothing to write itself: once every row
	// has run, settleGroups crowns the first live, electable original over
	// the group (versionprimary.CrownEnv), which undoes the hand-off -- unless
	// another member is explicit primary that the operation did not write,
	// which the original then yields to.
	// OldValue names the member the hand-off left primary, as
	// HandOffNoteValue writes it ("" on rows journaled before 2026-10-02):
	// since 2026-10-06 "wrote:<id>" when the hand-off wrote that member's
	// explicit true and "kept:<id>" when the member already carried it and
	// the hand-off made nobody primary. "crowned:<id>" (2026-10-02 to
	// 2026-10-06) is AMBIGUOUS: it was written for both, so it never proves
	// the operation wrote the member's flag. The revert re-crowns BookID
	// only while no OTHER member is explicit primary that the operation did
	// not write (HandOffCrowned, HandOffWrote, HandOffKept).
	ChangeTypeBookPrimaryHandoff = "book_primary_handoff"
	// ChangeTypeBookPrimaryHandoffRefused: after retiring BookID (a primary
	// it demoted), the operation's hand-off of the book's version group
	// (NewValue) REFUSED and wrote no member's flag (an unexpected winner,
	// or a member the caller may not write: versionprimary.ErrUnexpectedWinner,
	// ErrWriteRefused), or failed before its first write
	// (versionprimary.HandoffResult.WriteAttempted false). A ledger note (IsLedgerOnly), written after the
	// refusal: it is the revert's evidence that every other member's
	// explicit true predates the operation, so BookID's restored true
	// yields to it rather than re-crown over it. Not evidence of a
	// hand-off: RevertPlan.handedOff ignores it.
	ChangeTypeBookPrimaryHandoffRefused = "book_primary_handoff_refused"
	// ChangeTypeRepairPlanRecord: the decision a Repairs apply run worked
	// from, journaled on the row's main book (BookID) before the run's first
	// write. FieldName is "row:<row id>"; NewValue is the fixer's own JSON
	// (the fragment-consolidation fixer stores the planned group: survivor,
	// members, roles, flags and plan time). A ledger note, nothing to undo:
	// it lets a later plan CONTINUE an interrupted run with the decision it
	// started, instead of re-electing from state the run already changed.
	ChangeTypeRepairPlanRecord = "repair_plan_record"
	// ChangeTypeRepairOwnerApply: the owner applied a Repairs row the plan
	// listed for him alone (repairs owner apply: an iTunes-tracked library
	// copy, database rows only), journaled on each book the row writes
	// before its first write. FieldName is "row:<row id>"; NewValue is JSON
	// naming the user, how he signed in, the fixer, the plan and the row. An
	// audit note, nothing to undo: the row's own journaled steps are what the
	// op revert restores.
	ChangeTypeRepairOwnerApply = "repair_owner_apply"
	// ChangeTypeExternalIDReassign: one external id, named in FieldName as
	// "external_id:<source>/<id>", moved from the book BookID (== OldValue) to
	// the book NewValue. Restorable: it moves back while it still names
	// NewValue.
	ChangeTypeExternalIDReassign = "external_id_reassign"
	// ChangeTypeBookFileRepoint (a book_file row repointed, nothing moved) is
	// database.ChangeTypeBookFileRepoint, next to the BookFileLocation its
	// values hold, so the v3 SDK can name them without importing this package.
	// ChangeTypeBookMergedInto: a retired book's merged_into_book_id went
	// OldValue ("" for unset) -> NewValue, the book it was consolidated into,
	// or NewValue "" when a repair cleared a link that was no longer true
	// (maintenance.stale-merge-marks).
	// Restorable: put back while the column still names NewValue.
	ChangeTypeBookMergedInto = "book_merged_into"
	// ChangeTypeUserStateFollow: every user's listening state and positions
	// on the retired book BookID were carried onto the survivor named in
	// FieldName ("survivor:<id>", see SurvivorFromField). NewValue is a
	// UserStateFollowRecord (JSON). Restorable: the retired book's state is
	// written back, and the survivor's is put back only while it still holds
	// what the follow left (a later listen there is kept).
	ChangeTypeUserStateFollow = "user_state_follow"
	// ChangeTypeITunesPathClear: an iTunes path that no track of either
	// iTunes library backs was cleared (the stale-itunes-path repair).
	// FieldName names where it lived: "book_file:<id>" for a book_file row's
	// itunes_path, ITunesPathBookField for the book's own. OldValue is the
	// path, NewValue "". Restorable: put back while the field is still
	// empty; nothing on disk or in iTunes is touched either way.
	ChangeTypeITunesPathClear = "itunes_path_clear"
	// ChangeTypeBookFileVersionLink: the book_file row named in FieldName
	// ("book_file:<id>") of BookID, which named no version, was linked to the
	// book's version NewValue (OldValue ""), with the row's torrent hash
	// unchanged. Written by maintenance.relink-pre-fix-imports, which links
	// the rows imported before 2026-10-10 to the versions those imports
	// recorded but never attached. NOT restorable: the revert engine has no
	// case for it, so it counts as not restorable. Undoing it would only put
	// back the broken state the repair fixed (a version nothing points at).
	ChangeTypeBookFileVersionLink = "book_file_version_link"
)

// ITunesPathBookField is the FieldName of a ChangeTypeITunesPathClear row
// that cleared the book's own itunes_path (not a book_file row's).
const ITunesPathBookField = "itunes_path"

// ITunesPathClearValid reports whether a ChangeTypeITunesPathClear row names
// where it lived and what it cleared: a revert of one that does not would
// restore nothing, or an empty path.
func ITunesPathClearValid(c *database.OperationChange) bool {
	if c.OldValue == "" || c.NewValue != "" {
		return false
	}
	if c.FieldName == ITunesPathBookField {
		return true
	}
	_, ok := BookFileIDFromField(c.FieldName)
	return ok
}

// UserStateFollowRecord is the NewValue of a ChangeTypeUserStateFollow row.
// Progress is merge.CombineUserProgress entries, kept raw here so this
// package does not import internal/merge; the revert decodes it.
type UserStateFollowRecord struct {
	// SyncRedirected: the ABS sync layer was reachable, so a redirect
	// retired -> survivor may have been recorded and the revert clears it.
	SyncRedirected bool            `json:"sync_redirected"`
	Progress       json.RawMessage `json:"progress"`
}

// DecodeUserStateFollow parses a ChangeTypeUserStateFollow value.
func DecodeUserStateFollow(v string) (UserStateFollowRecord, error) {
	var r UserStateFollowRecord
	if err := json.Unmarshal([]byte(v), &r); err != nil {
		return r, fmt.Errorf("user_state_follow %q: %w", v, err)
	}
	if len(r.Progress) == 0 || !json.Valid(r.Progress) {
		return r, fmt.Errorf("user_state_follow carries no progress")
	}
	return r, nil
}

// SurvivorField is the FieldName of a ChangeTypeUserStateFollow row.
func SurvivorField(survivorID string) string { return "survivor:" + survivorID }

// SurvivorFromField parses SurvivorField.
func SurvivorFromField(field string) (string, bool) {
	id, ok := strings.CutPrefix(field, "survivor:")
	return id, ok && id != ""
}

// Organize change types.
const (
	// ChangeTypeTagWrite: the organizer wrote one tag to one book_file.
	// FieldName is "<tag>|book_file:<id>" (see TagWriteField), OldValue the
	// tag's value read from that file before the write, NewValue the value
	// written. Restorable when OldValue is known; see NotRestorableLabel.
	ChangeTypeTagWrite = "tag_write"
	// ChangeTypeFileCopy: organize copied (or hardlinked) a protected source
	// OldValue to NewValue and pointed the book at the copy. Record-only.
	ChangeTypeFileCopy = "file_copy"
)

// TagAbsentValue is the OldValue of a tag_write row whose tag the file did not
// carry before the write. It is distinct from "", which means the pre-write
// value is not known (every row written before 2026-09-13). Reverting a row
// holding it removes the tag's properties from the file and reads the file back
// to confirm it is gone (metadata.WriteTagProperties); a removal that did not
// happen fails the row.
const TagAbsentValue = "\x00tag-absent"

// TagWriteField is the FieldName of a tag_write row: the tag and the id of
// the book_file it was written to. The id, not the path, is recorded because
// the revert runs newest first, so a file_move of the same operation has
// already moved the file back by the time the tag is restored; the row's
// current path is read at revert time.
func TagWriteField(tag, fileID string) string {
	return tag + "|book_file:" + fileID
}

// TagWriteFromField splits a TagWriteField name. Rows written before
// 2026-09-13 carry a bare tag name and report ok == false.
func TagWriteFromField(field string) (tag, fileID string, ok bool) {
	tag, rest, found := strings.Cut(field, "|")
	if !found || tag == "" {
		return "", "", false
	}
	fileID, ok = BookFileIDFromField(rest)
	return tag, fileID, ok
}

// BookFileIDFromField returns the row id from a "book_file:<id>" field name.
func BookFileIDFromField(field string) (string, bool) {
	id, ok := strings.CutPrefix(field, "book_file:")
	return id, ok && id != ""
}

// ExternalIDFromField returns the source and id from an
// "external_id:<source>/<id>" field name. The source never contains "/"; the
// id keeps anything after the first one.
func ExternalIDFromField(field string) (source, id string, ok bool) {
	rest, ok := strings.CutPrefix(field, "external_id:")
	if !ok {
		return "", "", false
	}
	source, id, ok = strings.Cut(rest, "/")
	return source, id, ok && source != "" && id != ""
}

// revertableBookFields maps a metadata_update field name to the Book struct
// field the revert engine restores it into by reflection. Every value must name
// a string, *string, *int, *float64 or *time.Time field of database.Book;
// RestoreBookField handles exactly those five shapes, and
// TestRevertableBookFields_* hold the map to them. A *time.Time or *float64
// field's key must be its JSON name: its values are rendered by
// database.RenderBookField, which looks the field up by that name.
var revertableBookFields = map[string]string{
	"title":                  "Title",
	"narrator":               "Narrator",
	"edition":                "Edition",
	"language":               "Language",
	"publisher":              "Publisher",
	"isbn10":                 "ISBN10",
	"isbn13":                 "ISBN13",
	"asin":                   "ASIN",
	"cover_url":              "CoverURL",
	"library_state":          "LibraryState",
	"open_library_id":        "OpenLibraryID",
	"hardcover_id":           "HardcoverID",
	"google_books_id":        "GoogleBooksID",
	"metadata_review_status": "MetadataReviewStatus",
	// Written by dedup.DedupSeries / dedup.MergeSeries (OldValue is the
	// book's series id before it was repointed at the canonical series, ""
	// when it had none) and maintenance.series-phantom-repair (OldValue is the
	// dangling id it cleared or repointed). The restored id must still name a
	// series row: see CheckRestoreReferent.
	"series_id": "SeriesID",
	// Written by maintenance.author-named-series with series_id when it
	// unlinks a book from a series named after its author: the position goes
	// with the link, and a revert that restored the link alone would leave
	// the book unnumbered in its series. It is restored only paired with that
	// link (CheckSequencePaired), never into another series.
	"series_sequence": "SeriesSequence",
	// Cleared by the Missing files repair (reconcile.missing-files) when it
	// repoints a book at a file whose content those hashes do not name
	// (OldValue is the hash it cleared); the revert puts it back.
	"file_hash":           "FileHash",
	"organized_file_hash": "OrganizedFileHash",
	// Set by maintenance.added-at-from-source on an organize copy that has
	// none (OldValue "", NewValue the source's added time as
	// database.RenderBookField writes it: a quoted RFC 3339 string). The
	// revert clears it again, so the copy falls back to its created_at.
	"added_at": "AddedAt",
	// Changed or emptied, with the fields above, by a given list of details
	// (maintenance.repair-junk-titles) on a book that carries another book's
	// match.
	"description":                "Description",
	"genre":                      "Genre",
	"print_year":                 "PrintYear",
	"audiobook_release_year":     "AudiobookReleaseYear",
	"metadata_source":            "MetadataSource",
	"metadata_source_hash":       "MetadataSourceHash",
	"audible_runtime_min":        "AudibleRuntimeMin",
	"audible_rating_overall":     "AudibleRatingOverall",
	"audible_rating_performance": "AudibleRatingPerformance",
	"audible_rating_story":       "AudibleRatingStory",
	"audible_rating_count":       "AudibleRatingCount",
	"audible_num_reviews":        "AudibleNumReviews",
	"google_rating_average":      "GoogleRatingAverage",
	"google_rating_count":        "GoogleRatingCount",
}

// timePtrType is *time.Time, the one pointer-to-struct shape a revertable
// field may have. Its values are JSON (database.RenderBookField), not plain
// text, so both directions delegate to the store's renderer and the
// compare-and-set compares exactly what the writer journaled. A *float64 goes
// through it too, for one decimal form on both sides.
var (
	timePtrType  = reflect.TypeFor[*time.Time]()
	floatPtrType = reflect.TypeFor[*float64]()
)

func storeRendered(t reflect.Type) bool { return t == timePtrType || t == floatPtrType }

// IsRevertableBookField reports whether a metadata_update row for field names
// a Book field the revert engine can restore.
func IsRevertableBookField(field string) bool {
	_, ok := revertableBookFields[field]
	return ok
}

// RestoreBookField writes a metadata_update row's OldValue back into book.
// OldValue "" restores the field's empty state: nil for a pointer field, ""
// for a string field, and a pointer to "" for the description, whose nil the
// store reads as "not loaded" and answers with the stored text. A non-empty OldValue for an *int field must be a
// decimal integer, and for a *time.Time field a JSON time as
// database.RenderBookField writes it; anything else is an error and book is
// left untouched, so the row is counted Failed rather than marked reverted.
func RestoreBookField(book *database.Book, field, oldValue string) error {
	name, ok := revertableBookFields[field]
	if !ok {
		return fmt.Errorf("unknown metadata field: %s", field)
	}
	f := reflect.ValueOf(book).Elem().FieldByName(name)
	if !f.IsValid() {
		return fmt.Errorf("invalid struct field: %s", name)
	}
	if storeRendered(f.Type()) {
		if oldValue == "" {
			f.Set(reflect.Zero(f.Type()))
			return nil
		}
		if err := database.RestoreRenderedBookField(book, field, oldValue); err != nil {
			return fmt.Errorf("field %s: old value %q is not a %s: %w", field, oldValue, f.Type().Elem(), err)
		}
		return nil
	}
	if field == "description" {
		return database.RestoreRenderedBookField(book, field, oldValue)
	}
	if f.Kind() == reflect.String {
		f.SetString(oldValue)
		return nil
	}
	if f.Kind() != reflect.Pointer {
		return fmt.Errorf("field %s: unsupported kind %s", name, f.Kind())
	}
	if oldValue == "" {
		f.Set(reflect.Zero(f.Type()))
		return nil
	}
	val := reflect.New(f.Type().Elem())
	switch val.Elem().Kind() {
	case reflect.String:
		val.Elem().SetString(oldValue)
	case reflect.Int:
		n, err := strconv.Atoi(oldValue)
		if err != nil {
			return fmt.Errorf("field %s: old value %q is not an integer id", field, oldValue)
		}
		val.Elem().SetInt(int64(n))
	default:
		return fmt.Errorf("field %s: unsupported kind *%s", name, val.Elem().Kind())
	}
	f.Set(val)
	return nil
}

// CurrentBookField renders a revertable Book field the way metadata_update rows
// record it: a string as is, a nil pointer as "", a *string as its value, an
// *int in decimal, and a *time.Time (JSON, quotes included) or a *float64 as
// database.RenderBookField does. CheckBookFieldCurrent compares it with the row's values.
func CurrentBookField(book *database.Book, field string) (string, error) {
	name, ok := revertableBookFields[field]
	if !ok {
		return "", fmt.Errorf("unknown metadata field: %s", field)
	}
	f := reflect.ValueOf(book).Elem().FieldByName(name)
	if !f.IsValid() {
		return "", fmt.Errorf("invalid struct field: %s", name)
	}
	if storeRendered(f.Type()) {
		return database.RenderBookField(book, field)
	}
	if f.Kind() == reflect.String {
		return f.String(), nil
	}
	if f.Kind() != reflect.Pointer {
		return "", fmt.Errorf("field %s: unsupported kind %s", name, f.Kind())
	}
	if f.IsNil() {
		return "", nil
	}
	switch e := f.Elem(); e.Kind() {
	case reflect.String:
		return e.String(), nil
	case reflect.Int:
		return strconv.FormatInt(e.Int(), 10), nil
	default:
		return "", fmt.Errorf("field %s: unsupported kind *%s", name, e.Kind())
	}
}

// CheckBookFieldCurrent is the compare-and-set check for a metadata_update row,
// run by both the revert and the preflight so they classify the row the same
// way. It returns nil while the field still holds the row's NewValue (restore
// it), ErrAlreadyRestored when it already holds OldValue (nothing to write),
// and a ReasonChangedSince refusal for anything else, a change made since the
// operation that a revert must not overwrite. A row whose old and new values
// match wrote nothing, so it is restorable (a no-op write), never
// ErrAlreadyRestored, however the cases below are ordered; the series_rename
// check guards the same way. A field it cannot render is a
// ReasonFieldUnreadable refusal.
func CheckBookFieldCurrent(book *database.Book, c *database.OperationChange) error {
	current, err := CurrentBookField(book, c.FieldName)
	if err != nil {
		return refuse(ReasonFieldUnreadable, "%v", err)
	}
	switch {
	case current == c.NewValue:
		return nil
	case current == c.OldValue && c.OldValue != c.NewValue:
		return ErrAlreadyRestored
	default:
		return refuse(ReasonChangedSince, "book %s %s changed since the operation", c.BookID, c.FieldName)
	}
}

// CheckSequencePaired decides a series_sequence row c against the book as it
// stands, when the same operation journaled the book's series link (link,
// nil when it did not). A position belongs to the series it was numbered in,
// so it goes back only into that series (link.OldValue):
//   - no link row: the operation did not move the link; the plain
//     compare-and-set decides (withLink false, nil);
//   - the book is in link.OldValue already (its link row was reverted, or
//     the book was put back): the position may go back (false, nil);
//   - the book still holds link.NewValue, what the operation left: the link
//     goes back in the SAME write as the position (true, nil). The caller
//     must first pass CheckRestoreReferent on link; the link's own row then
//     finds it already restored. This makes the pair order-independent: a
//     revert walks rows newest first, so the position row may come first;
//   - anything else (the owner linked the book to another series since, or
//     the link row was refused): refused, so no position is written into a
//     series it was never numbered in.
func CheckSequencePaired(book *database.Book, c, link *database.OperationChange) (withLink bool, err error) {
	if c.FieldName != "series_sequence" || link == nil {
		return false, nil
	}
	cur, err := CurrentBookField(book, "series_id")
	if err != nil {
		return false, refuse(ReasonFieldUnreadable, "%v", err)
	}
	switch {
	case cur == link.OldValue:
		return false, nil
	case cur == link.NewValue && link.OldValue != link.NewValue:
		return true, nil
	}
	return false, refuse(ReasonChangedSince, "book %s is in series %q, not series %q its position was numbered in; the position is not restored",
		c.BookID, cur, link.OldValue)
}

// SeriesLookup is the series reads CheckRestoreReferent needs.
type SeriesLookup interface {
	GetSeriesByID(id int) (*database.Series, error)
	GetSeriesByName(name string, authorID *int) (*database.Series, error)
}

// ErrAlreadyRestored is the compare-and-set "already undone" answer shared by
// every row the revert restores by comparing current state with the row:
// CheckRestoreReferent returns it for a series_rename row whose series already
// holds the row's OldValue, and CheckBookFieldCurrent for a metadata_update row
// whose field already holds OldValue (a rescan put library_state back, a hand
// edit, or an op that failed after journaling). There is nothing to write. It
// is not a refusal: the revert returns nil for it, so the row is counted
// Restored and marked reverted, and the preflight counts it Safe.
var ErrAlreadyRestored = errors.New("already restored")

// BookLookup is the book read CheckRestoreBook needs.
type BookLookup interface {
	GetBookByID(id string) (*database.Book, error)
}

// Reasons a restorable row is refused at revert time. The preflight files each
// under the conflict bucket of the same name (see UndoConflictReport).
const (
	// ReasonSeriesDeleted: the series the row names no longer exists.
	ReasonSeriesDeleted = "series deleted"
	// ReasonSeriesLookupFailed: the store could not answer; fail closed.
	ReasonSeriesLookupFailed = "series lookup failed"
	// ReasonSeriesRenamedSince: the series is no longer called the name the
	// row recorded, so someone renamed it after the operation.
	ReasonSeriesRenamedSince = "series renamed since"
	// ReasonSeriesNameTaken: another series under the same author now holds
	// the old name (compared the way the store's name index compares: case
	// and whitespace insensitive).
	ReasonSeriesNameTaken = "series name taken"
	// ReasonOldValueUnparsable: a series_id row whose old value is not an
	// integer id.
	ReasonOldValueUnparsable = "old value unparsable"
	// ReasonFieldUnreadable: a metadata_update row names a Book field the
	// compare-and-set cannot render (an unknown field or an unsupported kind),
	// so the current value cannot be compared with the row. The preflight
	// files it under CheckFailed and the revert counts it Failed.
	ReasonFieldUnreadable = "field unreadable"
	// ReasonSeriesIDMissing: a series_rename row with no SeriesID (the
	// classifier already calls it record-only; this is defence in depth).
	ReasonSeriesIDMissing = "series id missing"
	// ReasonBookMissing: the book the row writes to no longer exists
	// (hard-deleted). A soft-deleted book is still there and is restored.
	ReasonBookMissing = "book missing"
	// ReasonBookLookupFailed: the store could not read the book; fail closed.
	ReasonBookLookupFailed = "book lookup failed"
	// ReasonChangedSince: the field the row restores no longer holds the value
	// the operation wrote, so restoring OldValue would overwrite a later
	// change. The revert refuses it; the preflight files it under CheckFailed.
	ReasonChangedSince = "changed since"
	// ReasonDependentNotReverted: the row restores a retired book, but a
	// change of the same operation that moved or repointed that book's file
	// onto another book was not put back, so restoring the book would leave
	// two live books owning one file. RevertOperation refuses it.
	ReasonDependentNotReverted = "dependent change not reverted"
	// ReasonRetireOpNotRevertible: the row belongs to an operation holding a
	// retire row the engine cannot read; RevertOperation refuses the whole
	// operation (RetireRevertBlock), so every row is refused.
	ReasonRetireOpNotRevertible = "operation holds a retire row the undo cannot read"
	// ReasonBookIsRetiredShell: the book to bring back is the shell of a retired
	// version that still holds its files (database.ErrBookIsRetiredShell).
	// Restoring it would un-trash an empty book next to the audio it lost.
	ReasonBookIsRetiredShell = "book is a retired shell"
)

// CheckNotRetiredShell refuses (a *ReferentError) bringing book id back from
// the trash when it is the shell of a retired version that still holds rows.
// Both the revert of a soft-delete row and its preflight call it, so they
// agree. A store that cannot read retired rows refuses too (ReasonBookLookupFailed:
// fail closed), never passes.
func CheckNotRetiredShell(store any, id, action string) error {
	err := database.RefuseRetiredShell(store, id, action)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, database.ErrBookIsRetiredShell):
		return refuse(ReasonBookIsRetiredShell, "%v", err)
	default:
		return refuse(ReasonBookLookupFailed, "%v", err)
	}
}

// ReferentError is CheckRestoreReferent's refusal: Reason is one of the
// Reason* constants, Detail the human-readable specifics.
type ReferentError struct {
	Reason string
	Detail string
}

func (e *ReferentError) Error() string { return e.Reason + ": " + e.Detail }

// RefusalReason returns the Reason of a CheckRestoreReferent refusal, or ""
// when err is not one.
func RefusalReason(err error) string {
	if re, ok := errors.AsType[*ReferentError](err); ok {
		return re.Reason
	}
	return ""
}

func refuse(reason, format string, args ...any) error {
	return &ReferentError{Reason: reason, Detail: fmt.Sprintf(format, args...)}
}

// CheckRestoreReferent returns a *ReferentError when restoring c would
// clobber or dangle something. The revert refuses such a row (Failed, left
// unmarked) and the preflight reports it as a conflict; both call this
// function so they agree. Every store error refuses (fail closed).
//
//   - metadata_update series_id: series dedup deletes the merged-from series
//     in the same operation (a record-only series_delete row), and
//     series-phantom-repair's old value is a dangling id by definition, so
//     writing either back would create exactly the dangling reference
//     series-phantom-repair exists to clean up. A row restoring "no series"
//     passes.
//   - series_rename: the series must still exist and still carry the recorded
//     new name (anything else is a later rename, which a revert must not
//     clobber). A series already carrying the recorded OLD name returns
//     ErrAlreadyRestored instead of a refusal. The old name must not now belong to another series under
//     the same author. PebbleStore.UpdateSeriesName does not check that last
//     one — it overwrites the series:name: index key — so the revert writes
//     with PebbleStore.RenameSeriesIf, which repeats the current-name and
//     name-free checks under the series name-index lock.
//
// Every other row passes.
func CheckRestoreReferent(store SeriesLookup, c *database.OperationChange) error {
	switch {
	case c.ChangeType == "metadata_update" && c.FieldName == "series_id" && c.OldValue != "":
		id, err := strconv.Atoi(c.OldValue)
		if err != nil {
			return refuse(ReasonOldValueUnparsable, "series_id old value %q is not an integer id", c.OldValue)
		}
		_, err = liveSeries(store, id)
		return err
	case c.ChangeType == ChangeTypeSeriesRename:
		if c.SeriesID == nil {
			return refuse(ReasonSeriesIDMissing, "series_rename row %s carries no series id", c.ID)
		}
		s, err := liveSeries(store, *c.SeriesID)
		if err != nil {
			return err
		}
		// Compare-and-set, three ways: still the name the operation wrote ->
		// restore; already the old name -> nothing to write, counted restored;
		// anything else -> a later rename, refused.
		if s.Name == c.OldValue && c.OldValue != c.NewValue {
			return ErrAlreadyRestored
		}
		if s.Name != c.NewValue {
			return refuse(ReasonSeriesRenamedSince, "series %d is now named %q, not %q as the operation left it; not renaming it back to %q",
				s.ID, s.Name, c.NewValue, c.OldValue)
		}
		holder, err := store.GetSeriesByName(c.OldValue, s.AuthorID)
		if err != nil {
			return refuse(ReasonSeriesLookupFailed, "look up series named %q: %v", c.OldValue, err)
		}
		if holder != nil && holder.ID != s.ID {
			return refuse(ReasonSeriesNameTaken, "series %d already holds the name %q; renaming series %d back would duplicate it",
				holder.ID, holder.Name, s.ID)
		}
	}
	return nil
}

func liveSeries(store SeriesLookup, id int) (*database.Series, error) {
	s, err := store.GetSeriesByID(id)
	if err != nil {
		return nil, refuse(ReasonSeriesLookupFailed, "look up series %d: %v", id, err)
	}
	if s == nil {
		return nil, refuse(ReasonSeriesDeleted, "series %d no longer exists", id)
	}
	return s, nil
}

// CheckRestoreBook returns the book a restorable row writes to, or a
// *ReferentError when there is none to write: ReasonBookMissing when the store
// has no such book (PebbleStore.GetBookByID answers a missing id with (nil,
// nil)) and ReasonBookLookupFailed on a store error. The revert refuses the row
// on either, every time it runs (RevertService.loadBook is this function), so
// the preflight files such rows as refused and never as restorable. A
// soft-deleted book is returned: the revert restores it like any other.
func CheckRestoreBook(store BookLookup, bookID string) (*database.Book, error) {
	book, err := store.GetBookByID(bookID)
	if err != nil {
		return nil, refuse(ReasonBookLookupFailed, "look up book %s: %v", bookID, err)
	}
	if book == nil {
		return nil, refuse(ReasonBookMissing, "book %s no longer exists", bookID)
	}
	return book, nil
}

// NotRestorableLabel returns "" when the revert engine can reverse c, and
// otherwise the label c is counted under in not-restorable totals: the change
// type, or "metadata_update:<field>" for a metadata row on a field the engine
// cannot restore.
func NotRestorableLabel(c *database.OperationChange) string {
	switch c.ChangeType {
	case "file_move", "organize_rename",
		"organize_failed", "organize_skipped", "organize_summary",
		ChangeTypeRepairPlanRecord, ChangeTypeBookPrimaryHandoffRefused, ChangeTypeRepairOwnerApply,
		ChangeTypeAIScanResultApplied:
		return ""
	case ChangeTypeTagWrite:
		// A tag_write row restores exactly OldValue into one book_file. Rows
		// written before 2026-09-13 recorded OldValue "" for every tag (the
		// organizer never read the pre-write value) and named no file, so ""
		// there means unknown, not absent. Such a row is a
		// record of a write, not something the engine can reverse: counting it
		// Restored would erase the tag the organize wrote and still claim an
		// undo. A tag the file did not carry is recorded as TagAbsentValue,
		// which is restorable (the revert removes the tag); "" still means
		// the pre-write value is not known.
		if c.OldValue == "" {
			return ChangeTypeTagWrite + ":(no pre-write value)"
		}
		if _, _, ok := TagWriteFromField(c.FieldName); !ok {
			return ChangeTypeTagWrite + ":(no book_file id)"
		}
		return ""
	case ChangeTypeFileCopy:
		// Organize with a protected source (an import path or the iTunes
		// library) hardlinks or copies the file into the library and points
		// the book at the copy; the source is never touched. Undoing that
		// means deleting the copy, and the copy is the file the organize then
		// wrote tags to -- and everything since (a write-back, an iTunes
		// repoint, a user's edits) has used it too. A hardlink shares the
		// source's inode, so it cannot be told apart from "the only copy" by
		// looking at it. Deleting a file the library may be serving is not a
		// reversal the engine can make safely, so the row is reported, not
		// undone. The source is still in place, so nothing is lost.
		return ChangeTypeFileCopy
	case ChangeTypeSeriesRename:
		if c.SeriesID != nil {
			return ""
		}
		return ChangeTypeSeriesRename + ":(no series id)"
	case ChangeTypeSeriesCreate:
		if _, err := DecodeSeriesCreate(c); err != nil {
			return ChangeTypeSeriesCreate + ":(unparsable)"
		}
		return ""
	case ChangeTypeSeriesRowDelete:
		if _, err := DecodeSeriesRowDelete(c); err != nil {
			return ChangeTypeSeriesRowDelete + ":(unparsable)"
		}
		return ""
	case ChangeTypeBookFileReassign, ChangeTypeBookFileTrack, ChangeTypeBookFileMove:
		if _, ok := BookFileIDFromField(c.FieldName); ok {
			return ""
		}
		return c.ChangeType + ":(no book_file id)"
	case ChangeTypeBookPathUpdate, ChangeTypeBookSoftDelete, ChangeTypeBookPrimaryDemote,
		ChangeTypeBookPrimaryHandoff:
		return ""
	case ChangeTypeBookMergedInto:
		// Either side may be unset (a retire sets the link, a stale-mark repair
		// clears it), but a row naming no book on either says nothing.
		if c.NewValue == "" && c.OldValue == "" {
			return c.ChangeType + ":(no target)"
		}
		return ""
	case ChangeTypeUserStateFollow:
		if _, ok := SurvivorFromField(c.FieldName); !ok {
			return c.ChangeType + ":(no survivor)"
		}
		if _, err := DecodeUserStateFollow(c.NewValue); err != nil {
			return c.ChangeType + ":(unparsable)"
		}
		return ""
	case ChangeTypeITunesPathClear:
		if !ITunesPathClearValid(c) {
			return c.ChangeType + ":(malformed)"
		}
		return ""
	case database.ChangeTypeBookFileRepoint:
		if _, ok := BookFileIDFromField(c.FieldName); !ok {
			return c.ChangeType + ":(no book_file id)"
		}
		if _, err := database.DecodeBookFileLocation(c.OldValue); err != nil {
			return c.ChangeType + ":(unparsable)"
		}
		if _, err := database.DecodeBookFileLocation(c.NewValue); err != nil {
			return c.ChangeType + ":(unparsable)"
		}
		return ""
	case database.ChangeTypeBookFileModify:
		if _, err := DecodeBookFileModify(c); err != nil {
			return c.ChangeType + ":(unparsable)"
		}
		return ""
	case database.ChangeTypeBookAuthorsModify:
		if _, err := DecodeBookAuthorsModify(c); err != nil {
			return c.ChangeType + ":(unparsable)"
		}
		return ""
	case ChangeTypeTitleRelinkCredits:
		if _, _, err := DecodeTitleRelinkCredits(c); err != nil {
			return ChangeTypeTitleRelinkCredits + ":(unparsable)"
		}
		return ""
	case ChangeTypeJunkAuthorCredits:
		if _, _, err := DecodeJunkAuthorCredits(c); err != nil {
			return ChangeTypeJunkAuthorCredits + ":(unparsable)"
		}
		return ""
	case ChangeTypeCreditsBackfill:
		if _, _, err := DecodeCreditsBackfill(c); err != nil {
			return ChangeTypeCreditsBackfill + ":(unparsable)"
		}
		return ""
	case ChangeTypeRepairBookCreate:
		if _, _, ok := ParseRepairBookCreateValue(c.BookID, c.NewValue); !ok {
			return ChangeTypeRepairBookCreate + ":(no book)"
		}
		return ""
	case ChangeTypeRepairVersionGroupJoin:
		if _, _, err := DecodeVersionGroupJoin(c); err != nil {
			return ChangeTypeRepairVersionGroupJoin + ":(unparsable)"
		}
		return ""
	case ChangeTypeAuthorMergeCredits:
		if _, _, err := DecodeAuthorMergeCredits(c); err != nil {
			return ChangeTypeAuthorMergeCredits + ":(unparsable)"
		}
		return ""
	case ChangeTypeMergeCarryAuthor:
		if _, _, err := DecodeMergeCarryAuthor(c); err != nil {
			return ChangeTypeMergeCarryAuthor + ":(unparsable)"
		}
		return ""
	case ChangeTypeMergeCarryNarrator:
		if _, _, err := DecodeMergeCarryNarrator(c); err != nil {
			return ChangeTypeMergeCarryNarrator + ":(unparsable)"
		}
		return ""
	case ChangeTypeNarratorMergeCredits:
		if _, _, err := DecodeNarratorMergeCredits(c); err != nil {
			return ChangeTypeNarratorMergeCredits + ":(unparsable)"
		}
		return ""
	case ChangeTypeNarratorMergeDelete:
		if _, _, err := DecodeNarratorMergeDelete(c); err != nil {
			return ChangeTypeNarratorMergeDelete + ":(unparsable)"
		}
		return ""
	case ChangeTypePublisherMergeRecords:
		if _, err := DecodePublisherMergeRecords(c); err != nil {
			return ChangeTypePublisherMergeRecords + ":(unparsable)"
		}
		return ""
	case ChangeTypePublisherMergeBook:
		return ""
	case ChangeTypeAuthorMergeDelete:
		if _, _, err := DecodeAuthorMergeDelete(c); err != nil {
			return ChangeTypeAuthorMergeDelete + ":(unparsable)"
		}
		return ""
	case ChangeTypeAuthorReclassifyCredits:
		if _, _, err := DecodeAuthorReclassifyCredits(c); err != nil {
			return ChangeTypeAuthorReclassifyCredits + ":(unparsable)"
		}
		return ""
	case ChangeTypeAuthorReclassifyDelete:
		if _, _, err := DecodeAuthorReclassifyDelete(c); err != nil {
			return ChangeTypeAuthorReclassifyDelete + ":(unparsable)"
		}
		return ""
	case ChangeTypeAuthorRename:
		return authorRenameLabel(c)
	case ChangeTypeAuthorIDRepoint:
		return authorIDRepointLabel(c)
	case ChangeTypeJunkAuthorCreate:
		if _, err := DecodeJunkAuthorCreate(c); err != nil {
			return ChangeTypeJunkAuthorCreate + ":(unparsable)"
		}
		return ""
	case ChangeTypeTitleRelinkAuthorCreate:
		if c.NewValue == "" {
			return ChangeTypeTitleRelinkAuthorCreate + ":(no name)"
		}
		return ""
	case ChangeTypeExternalIDReassign:
		if _, _, ok := ExternalIDFromField(c.FieldName); ok {
			return ""
		}
		return c.ChangeType + ":(no external id)"
	case ChangeTypeFieldLock:
		if validFieldLockRow(c) {
			return ""
		}
		return ChangeTypeFieldLock + ":(unparsable)"
	case ChangeTypeBookTagAdd:
		if validBookTagAddRow(c) {
			return ""
		}
		return ChangeTypeBookTagAdd + ":(unparsable)"
	case ChangeTypeMasterListElsewhereCreate:
		if _, err := DecodeMasterListElsewhereCreate(c); err != nil {
			return ChangeTypeMasterListElsewhereCreate + ":(unparsable)"
		}
		return ""
	case ChangeTypeUserContentFollow:
		if validUserContentFollowRow(c) {
			return ""
		}
		return ChangeTypeUserContentFollow + ":(unparsable)"
	case ChangeTypeUserBookStateSet:
		if validUserBookStateSetRow(c) {
			return ""
		}
		return ChangeTypeUserBookStateSet + ":(unparsable)"
	case ChangeTypeMetadataApply:
		if validMetadataApplyRow(c) {
			return ""
		}
		return ChangeTypeMetadataApply + ":(no batch)"
	case ChangeTypeMetadataCacheCopy:
		if validMetadataCacheCopyRow(c) {
			return ""
		}
		return ChangeTypeMetadataCacheCopy + ":(unparsable)"
	case ChangeTypeMergeCombineJournal:
		if validMergeCombineJournalRow(c) {
			return ""
		}
		return ChangeTypeMergeCombineJournal + ":(no journal id)"
	case ChangeTypeMergeSiblingJournal:
		if validMergeSiblingJournalRow(c) {
			return ""
		}
		return ChangeTypeMergeSiblingJournal + ":(no journal id)"
	case ChangeTypeBookFileRetire, ChangeTypeBookVersionCreate, ChangeTypeRetiredVersionRehome:
		return retireRowLabel(c)
	case "metadata_update":
		if IsRevertableBookField(c.FieldName) {
			return ""
		}
		field := c.FieldName
		if field == "" {
			field = "(no field)"
		}
		return "metadata_update:" + field
	}
	return c.ChangeType
}

// IsLedgerOnly reports whether c records no change to its book at all, only
// evidence an operation keeps for itself (a Repairs plan record, a refused
// primary hand-off, a Repairs owner-apply audit note). User-facing per-book
// change lists leave such rows out;
// the operation's own change list keeps them.
func IsLedgerOnly(c *database.OperationChange) bool {
	return c != nil && (c.ChangeType == ChangeTypeRepairPlanRecord || c.ChangeType == ChangeTypeBookPrimaryHandoffRefused ||
		c.ChangeType == ChangeTypeRepairOwnerApply || c.ChangeType == ChangeTypeAIScanResultApplied)
}

// IsRestorable reports whether the revert engine can reverse c.
func IsRestorable(c *database.OperationChange) bool {
	return NotRestorableLabel(c) == ""
}

// CountsTowardRevert reports whether row c is one a revert of its operation
// restores (or already restored): it describes a write that happened (not
// Voided), is not ledger-only (IsLedgerOnly), and the engine can reverse it.
func CountsTowardRevert(c *database.OperationChange) bool {
	return c != nil && !c.Voided && !IsLedgerOnly(c) && IsRestorable(c)
}

// OperationRevertible reports whether a revert of the operation whose rows
// are changes can succeed: at least one row counts toward it
// (CountsTowardRevert). audiobooks.RevertService.RevertOperation refuses an
// operation without one, and the Repairs fragment fixer offers "revert" on
// a held row only for operations this holds for, so the two cannot drift.
func OperationRevertible(changes []*database.OperationChange) bool {
	if RetireRevertBlock("", changes) != nil {
		return false // refused as a whole (retire_revert_block.go)
	}
	return slices.ContainsFunc(changes, CountsTowardRevert)
}

// Prefixes of a ChangeTypeBookPrimaryHandoff row's OldValue, naming the
// member the hand-off left primary:
//   - handOffWrotePrefix: the hand-off WROTE that member's explicit true;
//   - handOffKeptPrefix: the member already carried it (nothing written);
//   - handOffCrownedPrefix: the ambiguous 2026-10-02..06 form, written for
//     both; read, never written by a hand-off any more.
const (
	handOffWrotePrefix   = "wrote:"
	handOffKeptPrefix    = "kept:"
	handOffCrownedPrefix = "crowned:"
)

// HandOffCrownedValue is the ambiguous "crowned:<id>" OldValue a hand-off
// note carried from 2026-10-02 to 2026-10-06 (it does not say whether the
// member's flag was written), or "" when id is not known. Hand-offs journal
// HandOffNoteValue; this stays for reading and for tests of old rows.
func HandOffCrownedValue(id string) string {
	if id == "" {
		return ""
	}
	return handOffCrownedPrefix + id
}

// HandOffNoteValue is the OldValue a hand-off note journals for the member
// it left primary (id): "wrote:<id>" when the hand-off wrote id's explicit
// true (wrote; versionprimary.HandoffResult.WrotePrimary), "kept:<id>" when
// id already carried it. "" when id is not known.
func HandOffNoteValue(id string, wrote bool) string {
	switch {
	case id == "":
		return ""
	case wrote:
		return handOffWrotePrefix + id
	default:
		return handOffKeptPrefix + id
	}
}

// HandOffCrowned returns the member a hand-off note (c) recorded leaving
// primary, in any of its forms (wrote, kept, or the ambiguous crowned), and
// false for a row that names none (journaled before the field existed, or by
// a hand-off that did not know its winner). HandOffWrote and HandOffKept
// tell the unambiguous forms apart.
func HandOffCrowned(c *database.OperationChange) (string, bool) {
	if c == nil || c.ChangeType != ChangeTypeBookPrimaryHandoff {
		return "", false
	}
	for _, p := range []string{handOffWrotePrefix, handOffKeptPrefix, handOffCrownedPrefix} {
		if id, ok := strings.CutPrefix(c.OldValue, p); ok {
			return id, id != ""
		}
	}
	return "", false
}

// HandOffWrote reports whether hand-off note c records that the hand-off
// WROTE the named member's explicit true ("wrote:<id>"). Only this form
// proves the operation wrote that flag; the ambiguous "crowned:<id>" does
// not.
func HandOffWrote(c *database.OperationChange) (string, bool) {
	if c == nil || c.ChangeType != ChangeTypeBookPrimaryHandoff {
		return "", false
	}
	id, ok := strings.CutPrefix(c.OldValue, handOffWrotePrefix)
	return id, ok && id != ""
}

// HandOffKept reports whether hand-off note c names a member the hand-off
// left primary WITHOUT writing it ("kept:<id>"): its explicit true predates
// the operation, so the operation's revert never demotes it to re-crown the
// retired book.
func HandOffKept(c *database.OperationChange) (string, bool) {
	if c == nil || c.ChangeType != ChangeTypeBookPrimaryHandoff {
		return "", false
	}
	id, ok := strings.CutPrefix(c.OldValue, handOffKeptPrefix)
	return id, ok && id != ""
}
