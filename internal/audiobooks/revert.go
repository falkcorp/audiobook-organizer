// file: internal/audiobooks/revert.go
// guid: d4e5f6a7-b8c9-d0e1-f2a3-b4c5d6e7f8a9

package audiobooks

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/organizer"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"
	"github.com/falkcorp/audiobook-organizer/internal/tagger"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
	"github.com/falkcorp/audiobook-organizer/internal/util"
	"github.com/falkcorp/audiobook-organizer/internal/versionprimary"
)

// revertServiceStore is the slice of the store this service uses: the ledger
// and book calls, the series calls the referent checks and rename-back need,
// and the book_file calls the fs-regroup-xml reversals need. It is split into
// those three pieces to stay within the interfacebloat limit that
// scripts/check-interface-width.sh ratchets. The method set is what every
// caller and stub must provide, whatever the grouping.
//
// It previously embedded database.BookReader, database.BookWriter and
// database.OperationStore wholesale -- the comment above it called that "the
// narrow slice", which it was only relative to database.Store.
type revertServiceStore interface {
	revertLedgerStore
	// RecordMetadataChange records the history row of every book column a
	// revert restores (modifyBook), so readers of a book's history (the
	// queued-apply check) see the revert.
	RecordMetadataChange(record *database.MetadataChangeRecord) error
	revertSeriesStore
	revertBookFileStore
	revertAuthorStore
	revertFieldStateStore
	revertTagStore
	revertSettleStore
}

// revertSettleStore is what the settle pass needs beyond the ledger: it
// re-crowns a restored primary and demotes the rest of its group
// (versionprimary.Crown), or hands the group off, and its iTunes guard
// (itunesguard.MayWrite) reads a member's external ids (the member's
// book_file rows come from revertBookFileStore).
type revertSettleStore interface {
	versionprimary.EnsureStore
	GetExternalIDsForBook(bookID string) ([]database.ExternalIDMapping, error)
}

// revertTagStore reads and removes book tags: the revert of a repair's
// book_tag_add row (undo.ChangeTypeBookTagAdd).
type revertTagStore interface {
	GetBookTagsDetailed(bookID string) ([]database.BookTag, error)
	RemoveBookTag(bookID, tag string) error
}

// revertLedgerStore reads the operation's ledger, marks rows reverted, and
// reads and writes the books those rows name.
type revertLedgerStore interface {
	GetBookByID(id string) (*database.Book, error)
	// ModifyBook is every book write the revert makes: each restore is a
	// compare-and-set on the row as read under the book's write stripe, never
	// a whole-row UpdateBook of an earlier read.
	ModifyBook(id string, fn func(*database.Book) error) (*database.Book, error)
	GetOperationChanges(operationID string) ([]*database.OperationChange, error)
	MarkOperationChangesReverted(operationID string, changeIDs []string) error

	// Needed by the embedded isProtectedPath call in revertTagWrite
	// (SERVER-GLOBAL-STORE-AUDIT phase 6).
}

// revertFieldStateStore lifts the field lock a repair set (revertFieldLock).
type revertFieldStateStore interface {
	GetMetadataFieldStates(bookID string) ([]database.MetadataFieldState, error)
	UpsertMetadataFieldState(state *database.MetadataFieldState) error
}

// revertAuthorStore restores a book's author credits and removes an author
// row a title-as-author relink created (revertTitleRelinkCredits,
// revertTitleRelinkAuthorCreate, revertJunkAuthorCredits).
type revertAuthorStore interface {
	ModifyBookAuthors(bookID string, fn func([]database.BookAuthor) ([]database.BookAuthor, error)) ([]database.BookAuthor, error)
	GetAuthorByID(id int) (*database.Author, error)
	GetAuthorByName(name string) (*database.Author, error)
	GetBooksByAuthorIDForRelinkCore(authorID int) ([]database.BookCore, error)
	DeleteAuthor(id int) error
}

// revertAuthorRestoreStore is what the revert of an author merge or reclassify
// needs beyond revertAuthorStore: the aliases a restored author gets back and the
// narrator link a reclassify added. It is resolved as a capability at use (with
// database.AuthorRestorer, which brings the row back), so the many stores that
// implement revertServiceStore for the other row types are not widened.
type revertAuthorRestoreStore interface {
	CreateAuthorAlias(authorID int, aliasName string, aliasType string) (*database.AuthorAlias, error)
	GetAuthorAliases(authorID int) ([]database.AuthorAlias, error)
	GetBookNarrators(bookID string) ([]database.BookNarrator, error)
	SetBookNarrators(bookID string, narrators []database.BookNarrator) error
}

// revertSeriesStore is needed by undo.CheckRestoreReferent
// (revertMetadataUpdate, revertSeriesRename) and by the series rename-back.
type revertSeriesStore interface {
	GetSeriesByID(id int) (*database.Series, error)
	GetSeriesByName(name string, authorID *int) (*database.Series, error)
	// RenameSeriesIf is the rename-back. It repeats CheckRestoreReferent's
	// current-name and name-free checks under the store's series name-index
	// lock, so nothing can land between check and write.
	RenameSeriesIf(id int, expectCurrent, newName string) error
}

// revertBookFileStore is needed by the maintenance.fs-regroup-xml reversals:
// a reassigned book_file row moves back, a track number is restored in place,
// and an external id moved onto the survivor moves back one at a time.
type revertBookFileStore interface {
	MoveBookFilesToBook(fileIDs []string, sourceBookID, targetBookID string) error
	// GetBookFiles finds the rows a file_move revert repoints.
	GetBookFiles(bookID string) ([]database.BookFile, error)
	GetBookFileByID(bookID, fileID string) (*database.BookFile, error)
	UpdateBookFile(id string, file *database.BookFile) error
	// ModifyBookFile is the read-modify-write the repair_book_create revert
	// re-indexes a path with, so no snapshot overwrites a concurrent update.
	ModifyBookFile(bookID, fileID string, fn func(*database.BookFile) error) (*database.BookFile, error)
	// ClaimBookFilePathKey hands a vacated path's single-owner key back to a
	// row still at the path, writing nothing else (reindexVacatedPath).
	ClaimBookFilePathKey(bookID, fileID, path string) (bool, error)
	GetBookByExternalID(source, externalID string) (string, error)
	ReassignExternalID(source, externalID, newBookID string) error
}

var revertLog = logger.New("revert")

// revertPathLocker is the server's per-path file-write lock
// (writeBackPathLocks, the table organize write-back and metafetch share).
var revertPathLocker atomic.Pointer[func(path string) func()]

// SetRevertPathLocker wires the process-wide per-path write lock into every
// RevertService made afterwards. A revert that renames a file or rewrites its
// tags then never runs at the same moment as a write-back or apply on the
// same path. nil removes it.
func SetRevertPathLocker(lock func(path string) func()) {
	if lock == nil {
		revertPathLocker.Store(nil)
		return
	}
	revertPathLocker.Store(&lock)
}

// RevertService handles reverting operations by undoing recorded changes.
type RevertService struct {
	db revertServiceStore
	// ReadTags reads a file's current tag values by write key, in the same
	// form the organizer recorded its pre-write values in
	// (metadata.ReadTagProperties: a plain value for a one-property key, a
	// per-property snapshot for artist and narrator). A tag revert is a
	// compare-and-set against it.
	ReadTags func(path string) (map[string]string, error)
	// WriteTags writes tags into one file.
	WriteTags func(path string, tags map[string]any) error
	// LockPath takes the per-path write lock and returns its release. It is
	// a leaf lock, taken before the book's write stripe, the order write-back
	// uses. nil takes none.
	LockPath func(path string) func()
	// ComputeITunesPath recomputes a repointed book_file's iTunes path.
	ComputeITunesPath func(localPath string) string
	// UndoApplyBatch undoes one metadata apply's history batch
	// (metafetch.Service.UndoApplyBatch): the revert of a
	// undo.ChangeTypeMetadataApply row. nil refuses such rows.
	UndoApplyBatch func(bookID, batchID string) (*metafetch.UndoApplyResult, error)
	// combineUndo undoes a merge's combine journal: the revert of an
	// undo.ChangeTypeMergeCombineJournal row. nil means merge.NewService
	// over db (combineUndoerFor).
	combineUndo combineUndoer
	// siblingUndo undoes a merge's sibling-move journal: the revert of an
	// undo.ChangeTypeMergeSiblingJournal row. nil means merge.NewService
	// over db (siblingUndoerFor).
	siblingUndo siblingUndoer
	// mergeLockHeld: the caller already holds the merge lock
	// (merge.LockMergeRMW, a counted non-re-entrant mutex), so the cases that
	// take it themselves must not (lockMerge). Set only on the copy the combine
	// undo's retire reversal runs (retireUndoer).
	mergeLockHeld bool
	// actor is who asked for the revert (WithActor). The zero value is a revert
	// no user asked for, which the decision records it writes read as automatic.
	actor RevertActor
}

// RevertActor is the user whose request a revert runs for. Its decision records
// (the retired-versions `undone` record) name the user, so they read as a human
// decision. The zero value is no user.
type RevertActor struct {
	// UserID is the authenticated user's id, "" for none.
	UserID string
	// Name is their display name (the username), "" when unknown.
	Name string
}

// WithActor returns a copy of the service that runs its reverts for actor,
// including the combine undo's retire reversal, which works on a copy of it.
// The receiver is left as it was, so a shared service is never made to carry
// one request's user.
func (rs *RevertService) WithActor(actor RevertActor) *RevertService {
	c := *rs
	c.actor = actor
	return &c
}

// NewRevertService creates a new RevertService.
func NewRevertService(db revertServiceStore) *RevertService {
	rs := &RevertService{
		db:                db,
		ReadTags:          metadata.ReadTagProperties,
		WriteTags:         defaultRevertWriteTags,
		ComputeITunesPath: metafetch.ComputeITunesPath,
		UndoApplyBatch:    defaultApplyBatchUndoer(db),
	}
	if lock := revertPathLocker.Load(); lock != nil {
		rs.LockPath = *lock
	}
	return rs
}

// It writes each key to every file property it names and reads the file back
// (metadata.WriteTagProperties): a key with no property, a value the writer
// did not store, or a removal it did not make is an error, so the row fails
// instead of being marked reverted. The write-back's tag map could not be
// used: it drops "" and turns one key into several properties.
//
// Every write it makes is part of RevertOperation, so it runs under
// tagger.WithoutBackup: the revert journal (the operation's recorded
// changes) is the safety net, and a .bak-* sibling per tag row would copy
// the file once per reverted tag (owner decision D69, applied to reverts).
func defaultRevertWriteTags(path string, tags map[string]any) error {
	values := make(map[string]string, len(tags))
	for k, v := range tags {
		values[k] = fmt.Sprint(v)
	}
	return metadata.WriteTagPropertiesContext(tagger.WithoutBackup(context.Background()), path, values)
}

// lockPaths takes the per-path lock on each distinct non-empty path, in
// sorted order so two reverts can never take them in opposite orders, and
// returns one release for all of them.
func (rs *RevertService) lockPaths(paths ...string) func() {
	if rs.LockPath == nil {
		return func() {}
	}
	var keys []string
	for _, p := range paths {
		if p != "" && !slices.Contains(keys, p) {
			keys = append(keys, p)
		}
	}
	sort.Strings(keys)
	releases := make([]func(), 0, len(keys))
	for _, k := range keys {
		releases = append(releases, rs.LockPath(k))
	}
	return func() {
		for _, release := range slices.Backward(releases) {
			release()
		}
	}
}

// RevertResult reports what RevertOperation did with each row of the
// operation's change ledger. Only the Restored rows are marked reverted in the
// store; Failed and NotRestorable rows keep a nil RevertedAt so the ledger
// never claims an undo that did not happen.
type RevertResult struct {
	OperationID string `json:"operation_id"`
	// Total is the number of change rows the operation recorded.
	Total int `json:"total"`
	// Restored rows were reversed (or were no-op markers with nothing to
	// reverse) and are now marked reverted.
	Restored int `json:"restored"`
	// Failed rows have a change type the engine can reverse, but the reversal
	// returned an error. They are not marked reverted.
	Failed int `json:"failed"`
	// NotRestorable rows are ones the engine has no reversal for, as decided by
	// undo.NotRestorableLabel: record-only author_delete / narrator_delete
	// rows, a metadata_update on a field it cannot restore, or a change type it
	// does not recognise. They are not marked reverted.
	NotRestorable int `json:"not_restorable"`
	// NotRestorableTypes counts NotRestorable rows by their label (a change
	// type, or "metadata_update:<field>").
	NotRestorableTypes map[string]int `json:"not_restorable_types,omitempty"`
	// AlreadyReverted rows are restorable rows an earlier revert already
	// restored and marked; this call skipped them.
	AlreadyReverted int `json:"already_reverted"`
	// RestoredTypes counts this call's Restored rows by change type, so a
	// caller can drop the caches a restore made stale (the server clears the
	// series caches when a series_rename row was restored).
	RestoredTypes map[string]int `json:"restored_types,omitempty"`
	// PartiallyRestored counts Restored tag_write rows whose tags were put
	// back only in part: a tag another tool changed after the operation was
	// kept, and Kept names each one.
	PartiallyRestored int `json:"partially_restored,omitempty"`
	// AuthorsPartlyRestored counts Failed author delete rows whose author row
	// DID come back but some of what the delete moved did not
	// (undo.AuthorPartlyRestoredError). Nothing in RestoredTypes shows them, and
	// the restored author is still a write a caller's caches must see.
	AuthorsPartlyRestored int `json:"authors_partly_restored,omitempty"`
	// CombinesUndoneInPart counts Restored merge_combine_journal rows whose
	// undo finished but left something as it is (merge.CombineUndoResult
	// .Warnings): a credit or lock someone added since, a created file row
	// with no book to return to, an author the combine created that no book
	// credits any more. Kept names each one, and Summary (the message the
	// Library toast and the Activity log show) lists them. Counted apart
	// from PartiallyRestored, whose wording is about tags.
	CombinesUndoneInPart int `json:"combines_undone_in_part,omitempty"`
	// combineKept is what those combine undos left, for Summary.
	combineKept []RevertNote
	// Kept lists, per partially restored row, what was left as it is: the
	// tags (or metadata fields) that changed since the operation, or what a
	// combine's undo could not put back (a created file row with no book to
	// return to, a survivor field changed since).
	Kept []RevertNote `json:"kept,omitempty"`
	// ChangedSince counts the Failed rows the compare-and-set refused because
	// their target no longer holds what the operation wrote
	// (undo.ReasonChangedSince, or undo.ReasonSeriesRenamedSince for a
	// series_rename): the revert left a later edit in place instead of
	// overwriting it.
	ChangedSince int `json:"changed_since,omitempty"`
	// AlreadyRestored counts the Restored rows that needed no write: the
	// target already held OldValue (undo.ErrAlreadyRestored). A Repairs apply
	// journals each step BEFORE its write, so a step whose write never
	// happened (a cut-off run, a failed write) lands here, not in Failed.
	AlreadyRestored int `json:"already_restored,omitempty"`
	// Superseded counts rows marked reverted with NO write, because what
	// they would restore no longer applies, and SupersededDetail says why
	// for each. Not counted in Restored. Two cases: a primary-flag demote
	// of a book that is retired now (soft-deleted, or merged into a live
	// survivor), so the restored flag could crown nobody; the book's
	// soft-delete revert brings it back non-primary under its group's
	// incumbent instead (revertBookPrimaryDemote); and a collection or
	// playlist row of a retire's carry whose book a newer retire took out of
	// the list again, which stands (also named in Kept).
	Superseded       int      `json:"superseded,omitempty"`
	SupersededDetail []string `json:"superseded_detail,omitempty"`
	// Markers counts survivor-side marker rows of a retire's carry
	// (user_content_follow kinds collection-held, collection-took and the
	// playlist ones) marked reverted with no write: they record that a
	// survivor stands in a list for a retired book, for another operation's
	// revert to read, and restore nothing themselves. Not counted in Restored.
	Markers int `json:"markers,omitempty"`
	// RestoredByIndex counts Restored collection and playlist rows of a
	// retire's carry that went back to their recorded index because the
	// neighbours recorded beside them could not be found in the list (or the
	// row records no neighbour anchors). The position is a best guess for
	// those, not the exact original slot, so Kept names each one.
	RestoredByIndex int `json:"restored_by_index,omitempty"`
	// ListsEditedByHand counts Restored collection and playlist rows of a
	// retire's carry that were put back beside books someone arranged by hand
	// since: the survivor was found listed somewhere the retire did not put it
	// (and was left there), or the slot the survivor held could not be
	// confirmed against the records. The book is back and nothing was lost, but
	// its position is as good as the records allow, so Kept names each one.
	ListsEditedByHand int `json:"lists_edited_by_hand,omitempty"`
	// SurvivorsReleased counts collection and playlist rows of a retire's carry
	// whose book was already back in its list, and whose survivor was taken out
	// of the list because the row had borrowed it and nothing else stands on it
	// (the survivor was left there by an earlier revert of the row that died
	// before it stamped it). The row counts AlreadyRestored; Kept names each.
	SurvivorsReleased int `json:"survivors_released,omitempty"`
	// OrphanMarkers counts survivor-side marker rows of a retire's carry that the
	// revert ignored because they account for no live retire: no non-voided row
	// of the retired book pairs with them (a crash or a failed write left the
	// marker without its row), or a later marker names the same retire. Believed,
	// such a marker would keep its survivor listed for every other retire; ignored
	// it changes nothing, and Kept names each one (once per revert) so it is
	// never silent. A marker of the operation being reverted that has no row is
	// stamped reverted here too and counted.
	OrphanMarkers int `json:"orphan_markers,omitempty"`
	// SeriesKept counts series_create rows whose series the revert did NOT
	// delete: it was renamed, held, referenced by a book the operation did not
	// move in, or already gone by the time the revert reached it. A series still
	// holding a book the operation's OWN unrestored row moved in is not counted
	// here: that row stays owed (revertSeriesCreate). A kept row counts Restored
	// (a retry could only delete a series that is somebody else's now); Kept
	// names each one.
	SeriesKept int `json:"series_kept,omitempty"`
	// BooksLeftOut counts collection and playlist rows of a retire's carry
	// whose retired book was NOT put back: it was itself a survivor, listed
	// only for retires that have all been reverted since, so it never belonged
	// to the list on its own. The row counts Restored; Kept names each.
	BooksLeftOut int `json:"books_left_out,omitempty"`
	// HandOffFailed lists the version groups the settle pass after the rows
	// (settleGroups) could not leave with one primary: group, the
	// operation's originals and the error, and whether the retry was
	// recorded. The rows themselves are restored and marked; the result is
	// Partial, and the next revert of the operation retries the recorded
	// groups even when every row is already reverted.
	HandOffFailed []string `json:"hand_off_failed,omitempty"`
	// SettleSkipped lists the version groups the settle pass left as they
	// stand because settling them would write an iTunes book's primary flag
	// (itunesguard; versionprimary.ErrWriteRefused), which is never done:
	// group, originals and the member refused. Not recorded for retry. The
	// rows are restored and marked, except that the originals the refused
	// crown would have re-crowned come back explicit non-primary (never a
	// second primary beside the operation's hand-off); the result is
	// Partial.
	SettleSkipped []string `json:"settle_skipped,omitempty"`
}

// RestoredSeriesRows reports whether the revert wrote anything the series
// caches list: a renamed series put back, a series the operation created removed
// or one it deleted recreated, or a book's series link restored.
func (r *RevertResult) RestoredSeriesRows() bool {
	if r == nil {
		return false
	}
	for _, t := range []string{undo.ChangeTypeSeriesRename, undo.ChangeTypeSeriesCreate, undo.ChangeTypeSeriesRowDelete, undo.RestoredSeriesLink} {
		if r.RestoredTypes[t] > 0 {
			return true
		}
	}
	return false
}

// Partial reports whether any row of the operation was left un-reverted, or
// a group it changed was left unsettled.
func (r *RevertResult) Partial() bool {
	return r.Failed > 0 || r.NotRestorable > 0 || len(r.HandOffFailed) > 0 || len(r.SettleSkipped) > 0
}

// Summary is a one-line human-readable account of the result, used both in the
// log and as the HTTP response message.
func (r *RevertResult) Summary() string {
	var b strings.Builder
	if r.Partial() {
		fmt.Fprintf(&b, "operation partially reverted: %d of %d changes restored", r.Restored, r.Total)
	} else {
		fmt.Fprintf(&b, "operation reverted: %d of %d changes restored", r.Restored, r.Total)
	}
	if r.AlreadyReverted > 0 {
		fmt.Fprintf(&b, "; %d already reverted earlier", r.AlreadyReverted)
	}
	if r.PartiallyRestored > 0 {
		fmt.Fprintf(&b, "; %d restored in part (tags changed since the operation were left as they are)", r.PartiallyRestored)
	}
	if r.CombinesUndoneInPart > 0 {
		fmt.Fprintf(&b, "; %d combine(s) undone with some things left as they are: %s", r.CombinesUndoneInPart, joinSampled(noteTexts(r.combineKept), combineNotesShown))
	}
	if r.Markers > 0 {
		fmt.Fprintf(&b, "; %d marker row(s) cleared (nothing to restore)", r.Markers)
	}
	if r.RestoredByIndex > 0 {
		fmt.Fprintf(&b, "; %d list position(s) put back by recorded index, not by neighbours (see kept)", r.RestoredByIndex)
	}
	if r.ListsEditedByHand > 0 {
		fmt.Fprintf(&b, "; %d list position(s) restored beside books arranged by hand since, where the records could not confirm the slot (see kept)", r.ListsEditedByHand)
	}
	if r.SeriesKept > 0 {
		fmt.Fprintf(&b, "; %d created series kept: a book it did not move still references it, or it was renamed, held or already deleted (see kept)", r.SeriesKept)
	}
	if r.SurvivorsReleased > 0 {
		fmt.Fprintf(&b, "; %d survivor(s) taken out of a list they were left in (see kept)", r.SurvivorsReleased)
	}
	if r.BooksLeftOut > 0 {
		fmt.Fprintf(&b, "; %d book(s) not put back in a list they never belonged to on their own (see kept)", r.BooksLeftOut)
	}
	if r.OrphanMarkers > 0 {
		fmt.Fprintf(&b, "; %d survivor marker(s) with no live row of their retire ignored (see kept)", r.OrphanMarkers)
	}
	if r.Superseded > 0 {
		fmt.Fprintf(&b, "; %d superseded and left as they are (%s)", r.Superseded, strings.Join(r.SupersededDetail, "; "))
	}
	if len(r.HandOffFailed) > 0 {
		fmt.Fprintf(&b, "; %d version group(s) not settled to one primary (%s)", len(r.HandOffFailed), strings.Join(r.HandOffFailed, " | "))
	}
	if len(r.SettleSkipped) > 0 {
		fmt.Fprintf(&b, "; %d version group(s) left unsettled to protect an iTunes book (%s)", len(r.SettleSkipped), strings.Join(r.SettleSkipped, " | "))
	}
	if r.Failed > 0 {
		fmt.Fprintf(&b, "; %d failed to restore", r.Failed)
		if r.ChangedSince > 0 {
			fmt.Fprintf(&b, " (%d changed since the operation and were left as they are)", r.ChangedSince)
		}
	}
	if r.NotRestorable > 0 {
		fmt.Fprintf(&b, "; %d cannot be undone automatically (%s)", r.NotRestorable, formatTypeCounts(r.NotRestorableTypes))
	}
	return b.String()
}

// RevertNote is one line of RevertResult.Kept (or of the combine notes
// Summary lists): what a revert left as it is. UserIDs names the accounts whose
// own data the line carries (a user's listening progress), set by the code that
// built the line from the merge undo's warnings (merge.Warning.UserIDs); empty
// means the line is library data. WithoutUserData withholds by this field and
// never by what the text says: a line can use the word "user" for another
// reason, and can name an account without it.
//
// It serves as the bare string it always was; the account ids stay server
// side.
type RevertNote struct {
	Text    string
	UserIDs []string
}

// NamesUser reports whether the line carries a user's data.
func (n RevertNote) NamesUser() bool { return len(n.UserIDs) > 0 }

// MarshalJSON writes the note's text alone, the shape Kept has always had.
func (n RevertNote) MarshalJSON() ([]byte, error) { return json.Marshal(n.Text) }

// UnmarshalJSON reads the text form; a note read back names no user, since
// the ids are never written.
func (n *RevertNote) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	*n = RevertNote{Text: s}
	return nil
}

// noteTexts is the text of each note, in order.
func noteTexts(ns []RevertNote) []string {
	out := make([]string, len(ns))
	for i, n := range ns {
		out[i] = n.Text
	}
	return out
}

// revertNotesFromWarnings carries each merge warning, with the accounts it
// names, into a revert note.
func revertNotesFromWarnings(ws []merge.Warning) []RevertNote {
	out := make([]RevertNote, len(ws))
	for i, w := range ws {
		out[i] = RevertNote{Text: w.Text, UserIDs: w.UserIDs}
	}
	return out
}

// warningUserIDs is the accounts the warnings name, each once, in first-seen
// order.
func warningUserIDs(ws []merge.Warning) []string {
	var out []string
	for _, w := range ws {
		for _, id := range w.UserIDs {
			if !slices.Contains(out, id) {
				out = append(out, id)
			}
		}
	}
	return out
}

// userNotesWithheld is the line WithoutUserData leaves where it dropped notes,
// so a list that had entries does not read as one that never did (and Summary
// does not end in an empty list).
const userNotesWithheld = "%d note(s) that name a user withheld (users.manage shows them)"

// WithoutUserData is r as a caller who may not manage users may read it. The
// merge undo's warnings (Kept, and the combine notes Summary lists) carry a
// user's id and what they were listening to ("user <id> progress on ...");
// every note that names a user (RevertNote.UserIDs, set where the note is
// produced) is dropped, each list that lost some ends with a count so it is not
// silently shorter, and Summary, built from the same lists, follows. The other
// lists (SupersededDetail, HandOffFailed, SettleSkipped) are version-group and
// primary-flag notes no producer attaches a user to, and stay. The counts and
// types stay. r is not modified.
func (r *RevertResult) WithoutUserData() *RevertResult {
	if r == nil {
		return nil
	}
	strip := func(in []RevertNote) []RevertNote {
		var out []RevertNote
		dropped := 0
		for _, n := range in {
			if n.NamesUser() {
				dropped++
				continue
			}
			out = append(out, n)
		}
		if dropped > 0 {
			out = append(out, RevertNote{Text: fmt.Sprintf(userNotesWithheld, dropped)})
		}
		return out
	}
	out := *r
	out.Kept = strip(r.Kept)
	out.combineKept = strip(r.combineKept)
	return &out
}

// NotRestorableError is returned by RevertOperation when no row of the
// operation has a change type the engine can reverse -- e.g. every row of a
// maintenance.purge-empty-authors run is an author_delete record. Nothing is
// reversed and nothing is marked reverted.
type NotRestorableError struct {
	OperationID string
	Total       int
	Types       map[string]int
}

func (e *NotRestorableError) Error() string {
	return fmt.Sprintf("this operation's changes are a record only and cannot be undone automatically: %s",
		formatTypeCounts(e.Types))
}

// RevertOperation undoes the restorable changes of an operation in reverse
// order and marks exactly those rows reverted.
//
//   - No row restorable: returns *NotRestorableError; nothing is touched.
//   - Some rows not restorable: the restorable ones are reversed and marked;
//     the rest are left unmarked and counted in the result.
//   - A restorable row whose reversal fails is left unmarked, counted in
//     Failed, and RevertOperation returns the result with a non-nil error.
//   - A restorable row an earlier revert already marked is skipped on its
//     own, so rows a partial or failed revert left unmarked can be retried.
//     Only when every restorable row is marked does it report "already been
//     reverted".
//
// Rows are classified by undo.NotRestorableLabel, the same classifier
// undo.PreflightUndoConflictsFromChanges uses for the confirmation the UI shows first.
func (rs *RevertService) RevertOperation(operationID string) (*RevertResult, error) {
	// One revert of an operation at a time: the owed-settle record is read,
	// rewritten and cleared across the whole run.
	defer lockOperation(operationID)()
	return rs.revertOperation(operationID, nil)
}

// RevertOperationForBooks is RevertOperation for the rows of an operation that
// concern the named books only. The books named must be SHELLS of the operation
// (a book a retire took rows from, or a trashed holder it rehomed a version
// off): the book_file_retire rows whose shell (the book the rows left) is one of
// them, the retired versions created from those shells, the rehomes of those
// versions and the rehomes that took a version off one of them, and every other
// non-ledger row whose BookID is one of them (the shell's external-id moves and
// merged-into pointer). It selects by shell and version, never by a retire row's
// BookID, which is the holder: a retire op that retired several shells into one
// holder is reversed one shell at a time. A book the operation never names as a
// shell (the holder, say) is refused rather than selected, because it would
// pick up every holder-keyed row of every other type.
//
// The operation's ledger-only rows (the plan record) are never selected and
// never marked: they are marked only together with the whole operation, by a
// RevertOperation that finds every other row reverted. Everything else
// (ordering, gating, refusals, marking) is RevertOperation's. The owed-settle
// record a scoped run reads and writes is its own (revertScope.recordID), so it
// never clears or rewrites the whole operation's.
func (rs *RevertService) RevertOperationForBooks(operationID string, bookIDs []string) (*RevertResult, error) {
	if len(bookIDs) == 0 {
		return nil, errors.New("revert for books: no books named")
	}
	defer lockOperation(operationID)()
	return rs.revertOperation(operationID, newRevertScope(bookIDs))
}

// revertOperation is the body of RevertOperation and RevertOperationForBooks;
// scope nil reverts the whole operation. The caller holds the operation lock
// (or, for the combine undo's retire reversal, took it with tryLockOperation:
// see retireUndoer).
func (rs *RevertService) revertOperation(operationID string, scope *revertScope) (*RevertResult, error) {
	changes, err := rs.db.GetOperationChanges(operationID)
	if err != nil {
		return nil, fmt.Errorf("failed to get operation changes: %w", err)
	}
	return rs.revertLoaded(operationID, scope, changes)
}

// revertLoaded is revertOperation over the operation's rows already read, for
// the combine undo's retire reversal, which has read them once to plan the
// reversal and must not decode a whole retire op again under the merge lock.
func (rs *RevertService) revertLoaded(operationID string, scope *revertScope, changes []*database.OperationChange) (*RevertResult, error) {
	// Refuse an operation holding a retire row the engine cannot read as a
	// whole, before any branch below writes or marks a row (see
	// undo.RetireRevertBlock).
	if blocked := undo.RetireRevertBlock(operationID, changes); blocked != nil {
		revertLog.Warn("revert refused: operation holds retire rows the undo cannot read: operation=%s types=%s",
			logger.SanitizeLogValue(operationID), formatTypeCounts(blocked.Types))
		return nil, blocked
	}
	if scope != nil {
		if err := scope.requireShellsOf(operationID, changes); err != nil {
			return nil, err
		}
		if changes = scope.filter(changes); len(changes) == 0 {
			return nil, fmt.Errorf("operation %s has no rows for the named books", operationID)
		}
	}
	// The owed-settle state this run reads and writes: the operation's own
	// record, or a scoped run's (revertScope.recordID). It is read once and
	// nothing is written to it before the settle, so an early return below
	// moves no intent: a whole-operation run reads the scoped records a dead
	// scoped run left and folds them in memory, a scoped run reads the
	// operation record's pending groups (loadSettleView).
	view := rs.loadSettleView(operationID, scope)

	result := &RevertResult{OperationID: operationID, Total: len(changes)}
	retryOwed := func() (*RevertResult, error) {
		if msgs := rs.settleGroups(operationID, settleInput{
			crowned: handOffEvidenceOf(changes), view: view,
		}, result); len(msgs) > 0 {
			return result, fmt.Errorf("partially reverted with %d errors: %s", len(msgs), joinRevertErrors(msgs))
		}
		return result, nil
	}
	if len(changes) == 0 {
		if view.hasOwed() {
			// The rows are gone (purged) but a group settle is owed.
			return retryOwed()
		}
		return nil, fmt.Errorf("no changes found for operation %s", operationID)
	}

	var restorable []*database.OperationChange
	// ledger are the operation's un-reverted ledger-only rows (a Repairs plan
	// record, undo.IsLedgerOnly). They restore nothing, and they are marked
	// reverted only together with the whole operation: a plan record
	// marked while a move or retire of its run still stands would drop the
	// hold that keeps the run's leftover books from regrouping around
	// another survivor (review 8). They count in neither total.
	var ledger []string
	// scanNotesOnly: every ledger row is an AI scan apply's "result applied"
	// note, none a Repairs plan record.
	scanNotesOnly := true
	restorableTotal := 0
	for _, c := range changes {
		if c.Voided {
			continue // the write it describes never happened
		}
		if undo.IsLedgerOnly(c) {
			result.Total--
			if c.RevertedAt == nil {
				ledger = append(ledger, c.ID)
				scanNotesOnly = scanNotesOnly && c.ChangeType == undo.ChangeTypeAIScanResultApplied
			}
			continue
		}
		if label := undo.NotRestorableLabel(c); label != "" {
			result.NotRestorable++
			if result.NotRestorableTypes == nil {
				result.NotRestorableTypes = map[string]int{}
			}
			result.NotRestorableTypes[label]++
			continue
		}
		restorableTotal++
		if c.RevertedAt != nil {
			result.AlreadyReverted++
			continue
		}
		restorable = append(restorable, c)
	}

	// undo.OperationRevertible is the same rule the Repairs fragment fixer
	// asks before it offers this revert on a held row; restorableTotal
	// counts exactly its rows.
	if !undo.OperationRevertible(changes) && len(ledger) > 0 && scanNotesOnly {
		// An AI scan apply whose results were all merged already (by an earlier
		// apply or by hand): it changed no author, and only marked the results
		// applied. There is nothing to put back, and no hold to clear.
		return nil, fmt.Errorf("operation %s changed nothing that can be undone: every result it applied was already merged, so it only marked them applied",
			operationID)
	}
	if !undo.OperationRevertible(changes) && len(ledger) > 0 {
		// Only the plan record is left (the run's other rows were pruned,
		// or the op wrote nothing else): nothing here can be restored, and
		// reporting it restored would clear the run's hold.
		return nil, fmt.Errorf("operation %s has nothing left to revert but its plan record: the rows its run wrote are gone, so nothing can be restored; finish the run's books by hand to clear its hold",
			operationID)
	}
	if !undo.OperationRevertible(changes) {
		revertLog.Warn("revert refused: no restorable changes: operation=%s not_restorable=%d types=%s",
			logger.SanitizeLogValue(operationID), result.NotRestorable, formatTypeCounts(result.NotRestorableTypes))
		return nil, &NotRestorableError{OperationID: operationID, Total: result.Total, Types: result.NotRestorableTypes}
	}
	if len(restorable) == 0 {
		if view.hasOwed() {
			// Every row is reverted but a group settle failed last time:
			// retry it (settleGroups).
			return retryOwed()
		}
		// A pending intent alone is stale here (rows are marked only after
		// their settle ran): drop it, nothing is owed.
		view.clear()
		if len(ledger) > 0 {
			// Every other row is reverted: the whole run is undone, so its
			// plan record goes with it.
			if err := rs.db.MarkOperationChangesReverted(operationID, ledger); err != nil {
				return nil, fmt.Errorf("mark the plan record of %s reverted: %w", operationID, err)
			}
		}
		return nil, fmt.Errorf("operation %s has already been reverted: all %d restorable changes are marked reverted",
			operationID, restorableTotal)
	}

	// The order and the retired-book gate are undo.PlanRevert's, shared with
	// the preflight (undo.PreflightUndoConflictsFromChanges) so it predicts the same
	// refusals: newest first, except that every row of a retired book waits
	// for, and is refused without, the rows that moved or repointed its file
	// elsewhere.
	var errMsgs []string
	var restoredIDs []string
	// markedIDs are rows marked reverted without being restored
	// (supersededRestore).
	var markedIDs []string
	// deferredMarkers are the survivor-side marker rows met in the loop; see
	// the pairing after it.
	var deferredMarkers []*database.OperationChange
	// touched: the rows that wrote in this run and can change who a version
	// group's primary is; the settle pass after the loop reads them.
	var touched []settleTouch
	refusedDemote := map[string]bool{}
	// orphansSeen: the markers already reported, so each is named once per revert
	// however many rows of its list the run reverts.
	orphansSeen := map[string]bool{}
	noteOrphan := func(id, detail string) {
		if orphansSeen[id] {
			return
		}
		orphansSeen[id] = true
		result.OrphanMarkers++
		result.Kept = append(result.Kept, RevertNote{Text: detail})
		revertLog.Warn("revert: %s", detail)
	}
	// Recreate every purged shell the retire rows write back to before any
	// row runs (see prepassShells).
	rs.prepassShells(restorable)
	plan, err := undo.PlanRevert(restorable, rs.db.GetBookFiles)
	if err != nil {
		return nil, err
	}
	// Settle intent, per group: a group goes into the pending record the
	// first time a settle row of a book in it WRITES (markSettlePending), so
	// a run that dies, or whose mark fails, between its rows and its settle
	// leaves exactly the groups it changed. The next run counts a row it
	// finds already restored as evidence only when the book's group is in
	// that earlier run's pending set (priorPending).
	priorPending := view.priorPending
	pendingNow := map[string]bool{}
	plan.NoteHandOffs(changes)
	plan.NoteRetiredInto(changes)
	for _, c := range plan.Order {
		err := plan.Gate(c)
		already := false
		if err == nil {
			err = rs.revertChangeIn(c, plan)
			if ign, ok := errors.AsType[*orphansIgnored](err); ok {
				// Markers of the list that stand on no live retire were left out
				// of the decisions; said so, never silently. The row's own
				// outcome is the wrapped one.
				for _, m := range ign.markers {
					noteOrphan(m.ID, fmt.Sprintf("%s %s: %s", ign.kind, ign.listID, m.Detail()))
				}
				err = ign.err
			}
			if errors.Is(err, undo.ErrAlreadyRestored) {
				already, err = true, nil
			}
		}
		if superseded, ok := errors.AsType[*supersededRestore](err); ok {
			// Nothing was written and nothing is owed: the row is done, so
			// it is marked reverted, but it is not reported Restored.
			result.Superseded++
			result.SupersededDetail = append(result.SupersededDetail, fmt.Sprintf("change %s: %s", c.ID, superseded.detail))
			revertLog.Info("revert of change %s superseded: %s", c.ID, superseded.detail)
			plan.Record(c, nil)
			markedIDs = append(markedIDs, c.ID)
			continue
		}
		if _, ok := errors.AsType[*markerRestore](err); ok {
			// A marker row restores nothing, but it is not done until the row
			// it belongs to is: a marker says "this retire's book stands in
			// this list", and the rows of other operations read it that way
			// (undo.SurvivorStandFor). Decided after the loop, once every row
			// has run, so a marker visited before its row is not stamped
			// while that row is still owed.
			deferredMarkers = append(deferredMarkers, c)
			plan.Record(c, nil)
			continue
		}
		if kept, ok := errors.AsType[*seriesKept](err); ok {
			// The row is done: the series is not the operation's to delete. Said
			// so, never silently.
			result.SeriesKept++
			result.Kept = append(result.Kept, RevertNote{Text: fmt.Sprintf("change %s: %s", c.ID, kept.detail)})
			revertLog.Warn("revert of change %s: %s", c.ID, kept.detail)
			err = nil
		}
		if released, ok := errors.AsType[*survivorReleased](err); ok {
			// The book was already back; what an interrupted earlier revert of
			// this row left behind (the survivor still listed) was repaired.
			result.SurvivorsReleased++
			result.Kept = append(result.Kept, RevertNote{Text: fmt.Sprintf("change %s: %s", c.ID, released.detail)})
			revertLog.Warn("revert of change %s: %s", c.ID, released.detail)
			already, err = true, nil
		}
		if left, ok := errors.AsType[*retiredLeftOut](err); ok {
			// The row is done: the book belongs in the list only for retires
			// that no longer stand, so it stays out. Said so, never silently.
			result.BooksLeftOut++
			result.Kept = append(result.Kept, RevertNote{Text: fmt.Sprintf("change %s: %s", c.ID, left.detail)})
			revertLog.Warn("revert of change %s: %s", c.ID, left.detail)
			err = nil
		}
		if byIndex, ok := errors.AsType[*indexRestore](err); ok {
			// The row is restored: the book is back in its list, at the
			// slot its recorded index names. Said so, never silently.
			result.RestoredByIndex++
			result.Kept = append(result.Kept, RevertNote{Text: fmt.Sprintf("change %s: %s", c.ID, byIndex.detail)})
			revertLog.Warn("revert of change %s restored by index: %s", c.ID, byIndex.detail)
			err = nil
		}
		if edited, ok := errors.AsType[*handEdited](err); ok {
			// The row is restored, beside books arranged by hand since. Said
			// so, never silently.
			result.ListsEditedByHand++
			result.Kept = append(result.Kept, RevertNote{Text: fmt.Sprintf("change %s: %s", c.ID, edited.detail)})
			revertLog.Warn("revert of change %s restored beside hand-arranged books: %s", c.ID, edited.detail)
			err = nil
		}
		if partial, ok := errors.AsType[*partialTagRestore](err); ok {
			// Every tag that still held what the operation wrote was put
			// back; the rest are later changes and stay. The row is done:
			// a retry could only overwrite those later changes. A combine
			// row is counted on its own, with its own wording.
			if partial.combineNotes != nil {
				result.CombinesUndoneInPart++
				result.combineKept = append(result.combineKept, revertNotesFromWarnings(partial.combineNotes)...)
			} else {
				result.PartiallyRestored++
			}
			result.Kept = append(result.Kept, RevertNote{Text: fmt.Sprintf("change %s: %s", c.ID, partial.detail), UserIDs: partial.userIDs})
			revertLog.Warn("revert of change %s restored in part: %s", c.ID, partial.detail)
			err = nil
		}
		plan.Record(c, err)
		if err != nil {
			if c.ChangeType == undo.ChangeTypeBookPrimaryDemote {
				refusedDemote[c.BookID] = true
			}
			if _, ok := errors.AsType[*undo.AuthorPartlyRestoredError](err); ok {
				result.AuthorsPartlyRestored++
			}
			result.Failed++
			switch undo.RefusalReason(err) {
			case undo.ReasonChangedSince, undo.ReasonSeriesRenamedSince:
				result.ChangedSince++
			}
			errMsgs = append(errMsgs, fmt.Sprintf("change %s: %v", c.ID, err))
			revertLog.Warn("revert failed for change %s: %v", c.ID, err)
			continue
		}
		restoredIDs = append(restoredIDs, c.ID)
		if already {
			result.AlreadyRestored++
		}
		if t, ok := settleNote(c); ok {
			gid := rs.bookGroup(c.BookID)
			switch {
			case !already:
				touched = append(touched, t)
				if gid != "" && !pendingNow[gid] {
					pendingNow[gid] = true
					rs.markPending(view, gid)
				}
			case gid != "" && priorPending[gid]:
				touched = append(touched, t)
			}
		}
		if result.RestoredTypes == nil {
			result.RestoredTypes = map[string]int{}
		}
		result.RestoredTypes[c.ChangeType]++
		if c.ChangeType == "metadata_update" && c.FieldName == "series_id" {
			result.RestoredTypes[undo.RestoredSeriesLink]++
		}
	}

	result.Restored = len(restoredIDs)

	// A marker is stamped reverted only with its row: restored in this run (the
	// row's own revert already stamped it, see revertListFollow; restating it
	// here is a no-op), or reverted earlier. A marker whose row failed, was
	// refused or was never reached stays standing, so the retry reads the
	// truth, and the ledger rows below stay unmarked (the count would not add
	// up) so the operation is not reported fully reverted.
	restoredSet := make(map[string]bool, len(restoredIDs))
	for _, id := range restoredIDs {
		restoredSet[id] = true
	}
	for _, m := range deferredMarkers {
		// A marker with no paired row among the operation's rows (the row was
		// never journaled, or is voided) is stamped here: nothing can restore
		// it later, and left standing it would keep the survivor listed for
		// every other retire. A marker whose row IS here is stamped by the
		// row's own revert, in the batch that writes the list.
		row := undo.PairedRow(changes, m)
		if row == nil {
			noteOrphan(m.ID, fmt.Sprintf("marker %s (%s on book %s, retired book %s) had no live row in operation %s: it is stamped reverted and accounted for nothing",
				m.ID, m.FieldName, m.BookID, m.NewValue, m.OperationID))
		}
		if row != nil && row.RevertedAt == nil && !restoredSet[row.ID] {
			revertLog.Warn("marker %s left standing: its row %s is not restored", m.ID, row.ID)
			continue
		}
		result.Markers++
		markedIDs = append(markedIDs, m.ID)
	}

	// One settle per version group the operation changed, after every row
	// has run (see revert_settle.go for why not per row), and BEFORE the
	// rows are marked: a mark that fails leaves the rows to be found
	// already restored by the next run, with the groups already settled.
	errMsgs = append(errMsgs, rs.settleGroups(operationID, settleInput{
		plan: plan, touched: touched, refusedDemote: refusedDemote, crowned: handOffEvidenceOf(changes),
		view: view,
	}, result)...)

	// Mark only the rows that were actually restored, and the superseded
	// ones (done, with nothing to write). The ledger rows go only when every
	// other row of the operation is now reverted (no failure, nothing left
	// from an earlier partial run).
	mark := append(append([]string(nil), restoredIDs...), markedIDs...)
	if len(ledger) > 0 && len(errMsgs) == 0 && result.Failed == 0 &&
		len(restoredIDs)+len(markedIDs) == len(restorable) {
		mark = append(mark, ledger...)
	}
	if len(mark) > 0 {
		if err := rs.markRevertedUnderListLocks(operationID, mark, changes); err != nil {
			return nil, fmt.Errorf("restored %d changes but failed to mark them reverted: %w", len(restoredIDs), err)
		}
	}

	revertLog.Info("revert finished: operation=%s total=%d restored=%d failed=%d not_restorable=%d types=%s",
		logger.SanitizeLogValue(operationID), result.Total, result.Restored, result.Failed,
		result.NotRestorable, formatTypeCounts(result.NotRestorableTypes))

	if len(errMsgs) > 0 {
		return result, fmt.Errorf("partially reverted with %d errors: %s", len(errMsgs), joinRevertErrors(errMsgs))
	}
	return result, nil
}

// markRevertedUnderListLocks marks ids (rows of operation operationID, among
// changes) reverted. The rows of a collection or playlist (a main row and its
// survivor-side marker) are stamped under that list's lock (undo.LockList), one
// list at a time in a fixed order: the journal clock's ordering of a list's rows
// rests on every writer that stamps them holding the list lock
// (pebble_store_journal_clock.go, SEQUENCE). Most of these rows are already
// stamped by the list write that restored them (revertListFollow, in the same
// batch), and the store skips a row that is stamped; this covers the ones that
// were not (a row with no standing marker, a marker stamped here). The other
// rows go last, with the plan record, so a failure on a list leaves the
// operation not fully reverted.
func (rs *RevertService) markRevertedUnderListLocks(operationID string, ids []string, changes []*database.OperationChange) error {
	byID := make(map[string]*database.OperationChange, len(changes))
	for _, c := range changes {
		byID[c.ID] = c
	}
	type listRef struct{ kind, id string }
	lists := map[listRef][]string{}
	var rest []string
	for _, id := range ids {
		if c := byID[id]; c != nil {
			if kind, listID, ok := undo.ListOf(c); ok {
				ref := listRef{kind, listID}
				lists[ref] = append(lists[ref], id)
				continue
			}
		}
		rest = append(rest, id)
	}
	refs := make([]listRef, 0, len(lists))
	for ref := range lists {
		refs = append(refs, ref)
	}
	slices.SortFunc(refs, func(a, b listRef) int {
		return cmp.Or(cmp.Compare(a.kind, b.kind), cmp.Compare(a.id, b.id))
	})
	for _, ref := range refs {
		err := func() error {
			defer undo.LockList(ref.kind, ref.id)()
			return rs.db.MarkOperationChangesReverted(operationID, lists[ref])
		}()
		if err != nil {
			return err
		}
	}
	if len(rest) == 0 {
		return nil
	}
	return rs.db.MarkOperationChangesReverted(operationID, rest)
}

// revertErrorsShown is how many refusals a revert error spells out.
const revertErrorsShown = 5

// joinRevertErrors lists the first revertErrorsShown refusals and counts
// the rest, so an operator sees every kind of refusal a revert met, not only
// the first.
func joinRevertErrors(msgs []string) string {
	return joinSampled(msgs, revertErrorsShown)
}

// combineNotesShown is how many of the things combine undos left as they are
// Summary spells out. An operation that undid many combines can leave
// hundreds, and Summary is the message the Library toast and the Activity
// log show; Kept carries the full list.
const combineNotesShown = 5

// joinSampled joins the first shown of msgs with "; " and counts the rest.
func joinSampled(msgs []string, shown int) string {
	if len(msgs) <= shown {
		return strings.Join(msgs, "; ")
	}
	return strings.Join(msgs[:shown], "; ") + fmt.Sprintf("; and %d more", len(msgs)-shown)
}

// formatTypeCounts renders {"author_delete": 3} as "3 author_delete rows",
// sorted by type so the output is stable.
func formatTypeCounts(counts map[string]int) string {
	types := make([]string, 0, len(counts))
	for t := range counts {
		types = append(types, t)
	}
	sort.Strings(types)
	parts := make([]string, 0, len(types))
	for _, t := range types {
		noun := "rows"
		if counts[t] == 1 {
			noun = "row"
		}
		parts = append(parts, fmt.Sprintf("%d %s %s", counts[t], t, noun))
	}
	return strings.Join(parts, ", ")
}

// revertChangeIn reverts one row of the operation plan orders (nil: the row
// alone, with only its own soft-delete stamp and no knowledge of what the
// rest of the operation restored).
func (rs *RevertService) revertChangeIn(c *database.OperationChange, plan *undo.RevertPlan) error {
	var stamps undo.SoftDeleteStamps
	if plan != nil {
		stamps = plan.Stamps
	}
	switch c.ChangeType {
	case "file_move", "organize_rename":
		// organize_rename writes the same (OldValue, NewValue) shape as
		// file_move — old path → new path, Book.file_path updated. The
		// reversal is identical: move the file back and restore
		// Book.file_path.
		return rs.revertFileMove(c)
	case "metadata_update":
		return rs.revertMetadataUpdate(c, plan)
	case "tag_write":
		return rs.revertTagWrite(c)
	case undo.ChangeTypeSeriesRename:
		return rs.revertSeriesRename(c)
	case undo.ChangeTypeSeriesRowDelete:
		return rs.revertSeriesRowDelete(c)
	case undo.ChangeTypeSeriesCreate:
		return rs.revertSeriesCreate(c, plan)
	case undo.ChangeTypeBookFileReassign:
		return rs.revertBookFileReassign(c, plan)
	case database.ChangeTypeBookFileRepoint:
		return rs.revertBookFileRepoint(c)
	case database.ChangeTypeBookFileModify:
		return rs.revertBookFileModify(c)
	case database.ChangeTypeBookAuthorsModify:
		return rs.revertBookAuthorsModify(c)
	case undo.ChangeTypeBookFileTrack:
		return rs.revertBookFileTrack(c)
	case undo.ChangeTypeBookPathUpdate:
		return rs.revertBookPathUpdate(c)
	case undo.ChangeTypeITunesPathClear:
		return rs.revertITunesPathClear(c)
	case undo.ChangeTypeBookFileMove:
		return rs.revertBookFileMove(c)
	case undo.ChangeTypeBookSoftDelete:
		return rs.revertBookSoftDelete(c, stamps)
	case undo.ChangeTypeBookPrimaryDemote:
		return rs.revertBookPrimaryDemote(c)
	case undo.ChangeTypeBookPrimaryHandoff, undo.ChangeTypeBookPrimaryHandoffRefused:
		// A note: the primary demote row's revert undoes the hand-off (a
		// refused one wrote nothing).
		return nil
	case undo.ChangeTypeExternalIDReassign:
		return rs.revertExternalIDReassign(c)
	case undo.ChangeTypeBookMergedInto:
		return rs.revertBookMergedInto(c)
	case undo.ChangeTypeUserStateFollow:
		return rs.revertUserStateFollow(c)
	case undo.ChangeTypeTitleRelinkCredits:
		return rs.revertTitleRelinkCredits(c)
	case undo.ChangeTypeTitleRelinkAuthorCreate:
		return rs.revertTitleRelinkAuthorCreate(c)
	case undo.ChangeTypeJunkAuthorCredits:
		return rs.revertJunkAuthorCredits(c)
	case undo.ChangeTypeJunkAuthorCreate:
		return rs.revertJunkAuthorCreate(c)
	case undo.ChangeTypeCreditsBackfill:
		return rs.revertCreditsBackfill(c)
	case undo.ChangeTypeAuthorRename:
		return rs.revertAuthorRename(c)
	case undo.ChangeTypeAuthorIDRepoint:
		return rs.revertAuthorIDRepoint(c)
	case undo.ChangeTypeMergeCarryAuthor:
		return rs.revertMergeCarryAuthor(c)
	case undo.ChangeTypeMergeCarryNarrator:
		return rs.revertMergeCarryNarrator(c)
	case undo.ChangeTypeNarratorMergeCredits:
		return rs.revertNarratorMergeCredits(c)
	case undo.ChangeTypeNarratorMergeDelete:
		return rs.revertNarratorMergeDelete(c)
	case undo.ChangeTypePublisherMergeBook:
		return rs.revertPublisherMergeBook(c)
	case undo.ChangeTypePublisherMergeRecords:
		return rs.revertPublisherMergeRecords(c)
	case undo.ChangeTypeAuthorMergeCredits:
		return rs.revertAuthorMergeCredits(c)
	case undo.ChangeTypeAuthorMergeDelete:
		return rs.revertAuthorMergeDelete(c)
	case undo.ChangeTypeAuthorReclassifyCredits:
		return rs.revertAuthorReclassifyCredits(c)
	case undo.ChangeTypeAuthorReclassifyDelete:
		return rs.revertAuthorReclassifyDelete(c)
	case undo.ChangeTypeRepairBookCreate:
		return rs.revertRepairBookCreate(c)
	case undo.ChangeTypeRepairVersionGroupJoin:
		return rs.revertRepairVersionGroupJoin(c)
	case undo.ChangeTypeFieldLock:
		return rs.revertFieldLock(c)
	case undo.ChangeTypeBookTagAdd:
		return rs.revertBookTagAdd(c)
	case undo.ChangeTypeMasterListElsewhereCreate:
		return rs.revertMasterListElsewhereCreate(c)
	case undo.ChangeTypeUserContentFollow:
		return rs.revertUserContentFollow(c)
	case undo.ChangeTypeUserBookStateSet:
		return rs.revertUserBookStateSet(c)
	case undo.ChangeTypeMetadataApply:
		return rs.revertMetadataApply(c)
	case undo.ChangeTypeMetadataCacheCopy:
		return rs.revertMetadataCacheCopy(c)
	case undo.ChangeTypeMergeCombineJournal:
		return rs.revertMergeCombineJournal(c)
	case undo.ChangeTypeMergeSiblingJournal:
		return rs.revertMergeSiblingJournal(c)
	case undo.ChangeTypeBookFileRetire:
		return rs.revertBookFileRetire(c)
	case undo.ChangeTypeBookVersionCreate:
		return rs.revertBookVersionCreate(c, plan)
	case undo.ChangeTypeRetiredVersionRehome:
		return rs.revertRetiredVersionRehome(c)
	case "organize_failed", "organize_skipped", "organize_summary",
		undo.ChangeTypeRepairPlanRecord, undo.ChangeTypeRepairOwnerApply, undo.ChangeTypeAIScanResultApplied:
		// No filesystem or DB mutation recorded; nothing to reverse.
		return nil
	default:
		// Unreachable from RevertOperation, which filters on undo.NotRestorableLabel.
		return fmt.Errorf("unknown change type: %s", c.ChangeType)
	}
}

// seriesLinkOf returns the operation's series_id row for c's book when c is
// a series_sequence row (nil otherwise): from the plan, or, for a lone row
// reverted without one, from the operation's journal.
func (rs *RevertService) seriesLinkOf(c *database.OperationChange, plan *undo.RevertPlan) (*database.OperationChange, error) {
	if c.FieldName != "series_sequence" {
		return nil, nil
	}
	if plan != nil {
		return plan.SeriesLinkOf(c), nil
	}
	all, err := rs.db.GetOperationChanges(c.OperationID)
	if err != nil {
		return nil, fmt.Errorf("read the journal of %s: %w", c.OperationID, err)
	}
	var link *database.OperationChange
	for _, o := range all {
		if o.BookID == c.BookID && o.ChangeType == "metadata_update" && o.FieldName == "series_id" && !o.Voided {
			link = o
		}
	}
	return link, nil
}

// pairedFieldLocks returns the lock rows undo.CheckPairedFieldLock reads for
// a metadata_update row: from the plan (every row of the operation), or, for
// a lone row reverted without a plan, from the operation's journal. It reads
// the journal, so it runs before the field-state stripe is taken (nothing
// slow runs under that stripe).
func (rs *RevertService) pairedFieldLocks(c *database.OperationChange, plan *undo.RevertPlan) ([]*database.OperationChange, error) {
	if plan != nil {
		return plan.FieldLocksOf(c), nil
	}
	all, err := rs.db.GetOperationChanges(c.OperationID)
	if err != nil {
		return nil, fmt.Errorf("read the journal of %s: %w", c.OperationID, err)
	}
	return all, nil
}

// checkPairedFieldLock runs undo.CheckPairedFieldLock against the book's
// field state as it stands now. The caller holds the book's field-state
// stripe (database.LockMetadataState) across this check AND the value write
// it gates, so a person's take-over of the lock lands either before the check
// (and refuses the revert) or after the value is back.
func (rs *RevertService) checkPairedFieldLock(c *database.OperationChange, locks []*database.OperationChange) error {
	states, err := rs.db.GetMetadataFieldStates(c.BookID)
	if err != nil {
		return fmt.Errorf("read field states of %s: %w", c.BookID, err)
	}
	return undo.CheckPairedFieldLock(locks, states, c)
}

// revertFieldLock lifts the lock a repair operation set on one field, while
// the field still carries exactly that operation's lock
// (undo.CheckFieldLockCurrent): no override is already restored, and a
// person's override or lock, or another operation's lock, is refused. Only
// the lock changes; the provider value and the row's UpdatedAt stay, so the
// swapped title/author fixer's same-record check still compares the times the
// fields' values were recorded. Runs under the book's field-state stripe
// (database.LockMetadataState), like every other read-modify-write of it.
func (rs *RevertService) revertFieldLock(c *database.OperationChange) error {
	if _, err := rs.loadBook(c.BookID); err != nil {
		return err
	}
	unlock := database.LockMetadataState(c.BookID)
	defer unlock()
	states, err := rs.db.GetMetadataFieldStates(c.BookID)
	if err != nil {
		return fmt.Errorf("read field states of %s: %w", c.BookID, err)
	}
	if err := undo.CheckFieldLockCurrent(states, c); err != nil {
		return err
	}
	for i := range states {
		if states[i].Field != c.FieldName {
			continue
		}
		st := states[i]
		// Back to what the row recorded: no lock, or the earlier repair
		// operation's lock this one took over.
		st.OverrideLocked, st.LockSource = false, ""
		if src, taken := undo.FieldLockTakenSource(c.OldValue); taken {
			st.OverrideLocked, st.LockSource = true, src
		}
		if err := rs.db.UpsertMetadataFieldState(&st); err != nil {
			return fmt.Errorf("unlock %s of %s: %w", c.FieldName, c.BookID, err)
		}
		return nil
	}
	return undo.ErrAlreadyRestored
}

// revertBookTagAdd removes the tag a repair added, while the book still
// carries it with the source the repair wrote (undo.CheckBookTagAdd): a tag
// that is gone is already restored, one a person claimed since is refused.
// Tags are database rows only; nothing on disk changes.
func (rs *RevertService) revertBookTagAdd(c *database.OperationChange) error {
	if _, err := rs.loadBook(c.BookID); err != nil {
		return err
	}
	tags, err := rs.db.GetBookTagsDetailed(c.BookID)
	if err != nil {
		return fmt.Errorf("read tags of %s: %w", c.BookID, err)
	}
	if err := undo.CheckBookTagAdd(tags, c); err != nil {
		return err
	}
	if err := rs.db.RemoveBookTag(c.BookID, c.FieldName); err != nil {
		return fmt.Errorf("remove tag %q of %s: %w", c.FieldName, c.BookID, err)
	}
	return nil
}

// revertMasterListElsewhereCreate deletes the read-elsewhere record a
// master-list import created (undo.ChangeTypeMasterListElsewhereCreate), only
// while it is still exactly what the import made. A record that is gone counts
// restored. The row names no book, so no book is read.
func (rs *RevertService) revertMasterListElsewhereCreate(c *database.OperationChange) error {
	want, err := undo.DecodeMasterListElsewhereCreate(c)
	if err != nil {
		return err
	}
	st := database.NewMasterListStoreFromStore(rs.db)
	if st == nil {
		return fmt.Errorf("this store cannot hold read-elsewhere records (change %s)", c.ID)
	}
	cur, err := st.GetElsewhere(want.ID)
	switch {
	case errors.Is(err, database.ErrElsewhereNotFound):
		cur = nil
	case err != nil:
		return fmt.Errorf("read read-elsewhere record %s: %w", want.ID, err)
	}
	if err := undo.CheckMasterListElsewhereCreate(cur, want); err != nil {
		return err
	}
	if err := st.DeleteElsewhere(want.ID); err != nil && !errors.Is(err, database.ErrElsewhereNotFound) {
		return fmt.Errorf("delete read-elsewhere record %s: %w", want.ID, err)
	}
	return nil
}

// userContentRevertAttempts bounds the read-modify-write retry of a static
// playlist, whose store write is a compare-and-swap on Version.
const userContentRevertAttempts = 5

// revertUserContentFollow puts back what a retire carried from the retired
// book onto its survivor (undo.ChangeTypeUserContentFollow): the survivor's
// ratings while they still hold exactly what the retire wrote, and the
// retired book's place in a static collection or playlist. Database rows only.
func (rs *RevertService) revertUserContentFollow(c *database.OperationChange) error {
	kind, id, ok := undo.UserContentFromField(c.FieldName)
	if !ok {
		return fmt.Errorf("user_content_follow row %s is malformed (field %q)", c.ID, c.FieldName)
	}
	switch kind {
	case undo.UserContentRating:
		return rs.modifyBook(c.OperationID, id, func(survivor *database.Book) error {
			// Only the fields this row filled are put back, each while the
			// survivor still holds what the row wrote (undo.RestoreRating).
			restored, err := undo.RestoreRating(undo.RatingOf(survivor), c)
			if err != nil {
				return err
			}
			restored.Apply(survivor)
			return nil
		})
	case undo.UserContentCollection:
		return rs.revertCollectionFollow(c, id)
	case undo.UserContentPlaylist:
		return rs.revertPlaylistFollow(c, id)
	default:
		// A survivor-side marker (undo.IsMarker): it wrote nothing, so there
		// is nothing to restore. The row is marked reverted and counted
		// apart from the restored rows (RevertResult.Markers).
		return &markerRestore{}
	}
}

// listWrite is what revertListFollow hands the write of one list: the part the
// survivor and the retired book play in it (undo.MemberRole), the graph that
// places the book, and the rows to stamp reverted in the same batch as the list
// (nil when there are none).
type listWrite struct {
	role undo.MemberRole
	g    *undo.MembershipGraph
	mark *database.OperationMark
}

// listWritten is what a list write reports: what RestoreMember did besides
// writing the list, and whether the stamp landed in the same batch as the list.
type listWritten struct {
	undo.MemberResult
	marked bool
}

// revertListFollow is the revert of one collection or playlist row c of a
// retire's carry into list listID of kind, whose slot is written by write.
// Under the list's lock (undo.LockList, the same one the carry takes around its
// journal and write) it:
//
//  1. reads the journal of the list (undo.ListJournalReader: every row any retire
//     into it wrote, in one call), and decides the roles from it
//     (undo.MemberRoleOf): the survivor's part from the survivor-side markers,
//     and whether the retired book comes back at all (a book that was itself a
//     survivor, listed only for retires that have been reverted since, does not).
//     The neighbours that place the book are resolved by undo.MembershipGraph,
//     built from the same rows, so no record it needs can sit in a journal it did
//     not read;
//  2. writes the list, and in the same batch stamps the row and its survivor-side
//     marker reverted (database.CollectionMembershipMarkStore,
//     database.UserPlaylistMarkStore, both required). A marker stands until its
//     row is restored, so a row that failed or was refused leaves it standing
//     for the retry and the next row of this run (or another operation's) sees
//     the truth; and a row stamped with its list can never be retried against a
//     list a newer retire has changed since;
//  3. on finding the book already listed (the owner put it back by hand while
//     the retire stood): when the row borrowed the survivor and nothing else
//     stands on it, the survivor is in the list only because of this retire and
//     is taken out with it (survivorReleased); otherwise the marker is stamped.
//
// A survivor-side marker that stands on no live retire (no non-voided row of the
// retired book pairs with it, or a later marker names the same retire) is left
// out of every decision above (undo.MembershipGraph.Ignored) and reported with the row's
// outcome (orphansIgnored, counted in RevertResult.OrphanMarkers).
//
// A book placed by its recorded index, not its neighbours, is reported
// (indexRestore) after the write; so is a retired book left out of the list
// (retiredLeftOut), and so is a list the owner arranged by hand since, where a
// survivor was left where it was put or the slot could not be confirmed
// (handEdited, counted in RevertResult.ListsEditedByHand and named in Kept).
//
// Lock order: the operation's lock, then the list lock, then the list store's
// own lock. The carry takes the merge lock, then the list lock, then the list
// store's lock.
func (rs *RevertService) revertListFollow(c *database.OperationChange, kind, listID string,
	write func(w listWrite) (listWritten, error)) error {
	journal, ok := database.AsCapability[undo.ListJournalReader](rs.db)
	if !ok {
		return fmt.Errorf("store cannot read the journal of %s %s", kind, listID)
	}
	defer undo.LockList(kind, listID)()
	rows, err := journal.GetListChanges(kind, listID)
	if err != nil {
		return fmt.Errorf("read the journal of %s %s: %w", kind, listID, err)
	}
	var mark *database.OperationMark
	if m := undo.MarkerOf(rows, c, kind, listID); m != nil && m.RevertedAt == nil {
		// The row is stamped with its marker: stamped apart, a death between
		// the two would let a retry put the book back although a newer retire
		// has taken it out since.
		mark = &database.OperationMark{OperationID: m.OperationID, ChangeIDs: []string{m.ID, c.ID}}
	}
	g := undo.NewMembershipGraph(c.NewValue, kind, listID)
	g.SetRow(c)
	g.AddRows(rows)
	res, err := write(listWrite{role: undo.MemberRoleOf(rows, c, kind, listID), g: g, mark: mark})
	// The markers of the list the decisions left out (they stand on no live
	// retire): every outcome below is wrapped so RevertOperation reports them.
	var orphans []undo.IgnoredMarker
	for _, m := range g.Ignored() {
		if m.Standing {
			orphans = append(orphans, m)
		}
	}
	return rs.withOrphans(orphans, kind, listID, rs.finishListFollow(c, kind, listID, mark, res, err))
}

// orphansIgnored carries the outcome of one list row (err, possibly nil) with
// the standing survivor-side markers of its list that the decisions ignored
// (undo.MembershipGraph.Ignored), up to RevertOperation, which reports them
// (RevertResult.OrphanMarkers) and continues with err.
type orphansIgnored struct {
	markers      []undo.IgnoredMarker
	kind, listID string
	err          error
}

func (o *orphansIgnored) Error() string {
	if o.err == nil {
		return "orphan markers ignored"
	}
	return o.err.Error()
}

func (o *orphansIgnored) Unwrap() error { return o.err }

// withOrphans wraps err (nil too) so the markers reach RevertOperation; with
// none it is err itself.
func (rs *RevertService) withOrphans(markers []undo.IgnoredMarker, kind, listID string, err error) error {
	if len(markers) == 0 {
		return err
	}
	return &orphansIgnored{markers: markers, kind: kind, listID: listID, err: err}
}

// finishListFollow is the end of revertListFollow: stamping the marker when the
// list write did not, and the report of what RestoreMember did besides.
func (rs *RevertService) finishListFollow(c *database.OperationChange, kind, listID string, mark *database.OperationMark, res listWritten, err error) error {
	if err != nil && !errors.Is(err, undo.ErrAlreadyRestored) {
		return err
	}
	if mark != nil && !res.marked {
		if markErr := rs.db.MarkOperationChangesReverted(mark.OperationID, mark.ChangeIDs); markErr != nil {
			// The list is as the revert left it; the next revert of the row
			// finds the book listed and stamps the marker then.
			return fmt.Errorf("handled book %s in %s %s but failed to mark its marker %s reverted: %w", c.BookID, kind, listID, mark.ChangeIDs[0], markErr)
		}
	}
	switch {
	case res.Released:
		return &survivorReleased{detail: fmt.Sprintf("%s %s: book %s was already listed; survivor %s, which the row had borrowed and nothing else stands on, was taken out of the list", kind, listID, c.BookID, c.NewValue)}
	case res.LeftOut:
		return &retiredLeftOut{detail: fmt.Sprintf("%s %s: book %s was not put back: it was itself a survivor, listed only for retires that have all been reverted since", kind, listID, c.BookID)}
	case err == nil && res.Note != "":
		detail := res.Note
		if res.Kept != "" {
			detail = res.Kept + "; " + detail
		}
		return &indexRestore{detail: fmt.Sprintf("%s %s: %s", kind, listID, detail)}
	case err == nil && res.Kept != "":
		return &handEdited{detail: fmt.Sprintf("%s %s: %s", kind, listID, res.Kept)}
	}
	return err
}

// revertCollectionFollow puts the retired book back in static collection id.
// A collection deleted since, or one that is no longer static, has no member
// list to restore into and counts restored. The store must write the list and
// stamp the rows in one batch (database.CollectionMembershipMarkStore); one that
// cannot is refused, since the revert's order guarantees rest on the stamp
// landing with the list.
func (rs *RevertService) revertCollectionFollow(c *database.OperationChange, collectionID string) error {
	rec, err := undo.DecodeMembership(c.OldValue)
	if err != nil {
		return &undo.ReferentError{Reason: undo.ReasonOldValueUnparsable, Detail: err.Error()}
	}
	marks, ok := database.AsCapability[database.CollectionMembershipMarkStore](rs.db)
	if !ok {
		return fmt.Errorf("store cannot edit collection members together with the journal marks; book %s left out of collection %s", c.BookID, collectionID)
	}
	return rs.revertListFollow(c, undo.UserContentCollection, collectionID,
		func(w listWrite) (listWritten, error) {
			var res listWritten
			fn := func(cur []string) ([]string, error) {
				res = listWritten{}
				next, r, err := undo.RestoreMember(cur, c.BookID, c.NewValue, rec, w.role, w.g)
				res.MemberResult = r
				return next, err
			}
			var mark database.OperationMark
			if w.mark != nil {
				mark = *w.mark
			}
			_, err := marks.UpdateCollectionBooksAndMark(collectionID, fn, mark)
			res.marked = err == nil && w.mark != nil
			if errors.Is(err, database.ErrCollectionNotFound) || errors.Is(err, database.ErrCollectionNotStatic) {
				return listWritten{}, undo.ErrAlreadyRestored
			}
			if err != nil {
				return listWritten{}, err
			}
			return res, nil
		})
}

// revertPlaylistFollow puts the retired book back in static playlist id,
// retrying on a version conflict. A playlist deleted since counts restored.
// The store must write the playlist and stamp the rows in one batch
// (database.UserPlaylistMarkStore), as for a collection.
func (rs *RevertService) revertPlaylistFollow(c *database.OperationChange, playlistID string) error {
	rec, err := undo.DecodeMembership(c.OldValue)
	if err != nil {
		return &undo.ReferentError{Reason: undo.ReasonOldValueUnparsable, Detail: err.Error()}
	}
	pls, ok := database.AsCapability[database.UserPlaylistReader](rs.db)
	if !ok {
		return fmt.Errorf("store cannot read playlists; book %s left out of playlist %s", c.BookID, playlistID)
	}
	marks, ok := database.AsCapability[database.UserPlaylistMarkStore](rs.db)
	if !ok {
		return fmt.Errorf("store cannot edit playlists together with the journal marks; book %s left out of playlist %s", c.BookID, playlistID)
	}
	return rs.revertListFollow(c, undo.UserContentPlaylist, playlistID,
		func(w listWrite) (listWritten, error) {
			for range userContentRevertAttempts {
				pl, err := pls.GetUserPlaylist(playlistID)
				if err != nil {
					return listWritten{}, fmt.Errorf("read playlist %s: %w", playlistID, err)
				}
				if pl == nil || pl.Type != database.UserPlaylistTypeStatic {
					return listWritten{}, undo.ErrAlreadyRestored
				}
				next, r, err := undo.RestoreMember(pl.BookIDs, c.BookID, c.NewValue, rec, w.role, w.g)
				if err != nil {
					return listWritten{}, err
				}
				pl.BookIDs = next
				var mark database.OperationMark
				if w.mark != nil {
					mark = *w.mark
				}
				err = marks.UpdateUserPlaylistAndMark(pl, mark)
				if errors.Is(err, database.ErrUserPlaylistVersionConflict) {
					continue
				}
				if err != nil {
					return listWritten{}, err
				}
				return listWritten{MemberResult: r, marked: w.mark != nil}, nil
			}
			return listWritten{}, fmt.Errorf("playlist %s kept changing during the revert", playlistID)
		})
}

// userStateRevertStore is what the revert of a user_book_state_set row
// writes. ReplaceUserPositions and DeleteUserBookState are not on
// database.Store, so the surface is resolved with database.AsCapability
// (user state is not search-indexed, so reaching past the production
// decorator skips nothing it does).
//
// The positions go back through database.UserPositionReplacer: one atomic
// batch that drops the current rows and writes the old ones with their own
// timestamps. Until 2026-10-06 this was ClearUserPositions followed by one
// SetUserPositionAt per row, so a write failing (or the process dying)
// between the two left the user with no position on the book at all. A
// store without the replacer is refused outright; there is deliberately no
// clear-then-write fallback.
type userStateRevertStore interface {
	undo.UserStateReader
	SetUserBookState(state *database.UserBookState) error
	database.UserPositionReplacer
	database.UserBookStateDeleter
}

// revertUserBookStateSet puts back one user's listening state on one book as
// it was before a repair wrote it (the Audible read-status import), part by
// part, while each part still holds exactly what the repair wrote
// (undo.CheckUserBookStateSet). A later listen, mark or reset refuses the
// whole row and writes nothing. A state row the repair created is deleted;
// one it changed is written back whole (status, flags, stamps), and the
// positions are replaced by the old ones with their own timestamps. Runs
// under the merge lock, like the other user-state restores, so a merge
// follow cannot move the rows between the check and the write. The book
// itself need not exist: user state outlives it.
func (rs *RevertService) revertUserBookStateSet(c *database.OperationChange) error {
	if _, ok := undo.UserFromStateField(c.FieldName); !ok {
		return &undo.ReferentError{Reason: undo.ReasonOldValueUnparsable, Detail: fmt.Sprintf("no user in field %q", c.FieldName)}
	}
	// The change names the account as it was when it was recorded. If an admin
	// has merged that account into another since, its rows are the other
	// account's now: the change is re-homed there and the compare-and-set
	// below refuses (never overwrites) unless that account still holds exactly
	// what the change wrote.
	user, c, err := undo.ResolveUserStateChange(rs.db, c)
	if err != nil {
		return &undo.ReferentError{Reason: undo.ReasonOldValueUnparsable, Detail: err.Error()}
	}
	old, err := undo.DecodeUserStateSnapshot(c.OldValue)
	if err != nil {
		return &undo.ReferentError{Reason: undo.ReasonOldValueUnparsable, Detail: err.Error()}
	}
	db, ok := database.AsCapability[userStateRevertStore](rs.db)
	if !ok {
		return fmt.Errorf("store cannot restore user listening state; %s on %s left as the import wrote it", user, c.BookID)
	}
	defer rs.lockMerge()()
	// And the per-(user, book) lock the ABS write paths and the Repairs
	// writer hold, so a device sync cannot land between the check and the
	// restore. Always taken inside the merge lock, never around it.
	defer database.LockUserBookState(user, c.BookID)()
	cur, err := undo.ReadUserStateSnapshot(db, user, c.BookID)
	if err != nil {
		return &undo.ReferentError{Reason: undo.ReasonFieldUnreadable, Detail: err.Error()}
	}
	parts, err := undo.CheckUserBookStateSet(cur, c)
	if err != nil {
		return err
	}
	if parts.Positions {
		// All or nothing: a failure leaves the current rows as they are.
		if err := db.ReplaceUserPositions(user, c.BookID, old.Positions); err != nil {
			return fmt.Errorf("restore positions of %s on %s (current positions left as they are): %w", user, c.BookID, err)
		}
	}
	if parts.State {
		if old.State == nil {
			if err := db.DeleteUserBookState(user, c.BookID); err != nil {
				return fmt.Errorf("delete the listening state of %s on %s: %w", user, c.BookID, err)
			}
		} else {
			st := *old.State
			if err := db.SetUserBookState(&st); err != nil {
				return fmt.Errorf("restore the listening state of %s on %s: %w", user, c.BookID, err)
			}
		}
	}
	return nil
}

// loadBook returns the change's book, or a refusal when it cannot be read or no
// longer exists. PebbleStore.GetBookByID answers a missing id with (nil, nil);
// without this guard every restore path dereferenced that nil and panicked
// inside the revert endpoint instead of counting the row Failed. It is
// undo.CheckRestoreBook, the check the preflight runs, so the preflight never
// offers a row this refuses.
func (rs *RevertService) loadBook(id string) (*database.Book, error) {
	return undo.CheckRestoreBook(rs.db, id)
}

// revertFileMove moves an organized file (or book folder) back from NewValue
// to OldValue and points the book and every book_file row under it back too.
//
// The book's path is compare-and-set: the move runs only while the book still
// points at NewValue, and the ModifyBook that writes OldValue checks it again
// under the book's write stripe, moving the file back to NewValue if that
// check fails. Nothing is moved when the file is gone from NewValue or
// something now occupies OldValue; both fail the row instead of marking it
// reverted. A book already pointing at OldValue (an earlier revert that moved
// the file but failed on a book_file row) only has its book_file rows
// finished.
//
// The file I/O and the book_file updates (UpdateBookFile recomputes the book's
// aggregates, a book write) run outside the ModifyBook callback, per the LOCK
// RULES in database/pebble_store_book_lock.go.
func (rs *RevertService) revertFileMove(c *database.OperationChange) error {
	// Both paths are held from the checks through the rename, the book write
	// (and its rollback rename) and the book_file repoint, so no write-back
	// or apply writes into either place mid-move.
	release := rs.lockPaths(c.NewValue, c.OldValue)
	defer release()
	book, err := rs.loadBook(c.BookID)
	if err != nil {
		return err
	}
	_, newErr := os.Lstat(c.NewValue)
	_, oldErr := os.Lstat(c.OldValue)
	newThere, oldThere := newErr == nil, oldErr == nil
	switch {
	case book.FilePath == c.OldValue && oldThere && !newThere:
		return rs.repointBookFiles(c.BookID, c.NewValue, c.OldValue)
	case book.FilePath != c.NewValue:
		return driftRefusal("book %s path is %q, not %q as the operation left it", book.ID, book.FilePath, c.NewValue)
	case !newThere:
		return fmt.Errorf("file is no longer at %s; nothing moved back", c.NewValue)
	case oldThere:
		return fmt.Errorf("%s is occupied again; refusing to move %s over it", c.OldValue, c.NewValue)
	}

	if err := os.MkdirAll(filepath.Dir(c.OldValue), 0o775); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(c.OldValue), err)
	}
	// Exclusive, like the move it undoes: the Lstat above is a check, and a
	// file landing at OldValue after it must not be overwritten.
	if err := organizer.MoveExclusive(c.NewValue, c.OldValue); err != nil {
		return fmt.Errorf("failed to move file back from %s to %s: %w", c.NewValue, c.OldValue, err)
	}
	if err := rs.modifyBook(c.OperationID, c.BookID, func(b *database.Book) error {
		if b.FilePath != c.NewValue {
			return driftRefusal("book %s path changed to %q during the revert", b.ID, b.FilePath)
		}
		b.FilePath = c.OldValue
		return nil
	}); err != nil {
		if rbErr := os.Rename(c.OldValue, c.NewValue); rbErr != nil {
			return fmt.Errorf("%w; moving the file back to %s also failed: %v", err, c.NewValue, rbErr)
		}
		return err
	}
	return rs.repointBookFiles(c.BookID, c.NewValue, c.OldValue)
}

// repointBookFiles points every book_file row of the book at from (a file) or
// under from (a book folder) at the same place under to. Each row is re-read
// in full before it is written: UpdateBookFile replaces the whole record.
func (rs *RevertService) repointBookFiles(bookID, from, to string) error {
	files, err := rs.filesIncludingRetired(bookID)
	if err != nil {
		return fmt.Errorf("list book_file rows of %s: %w", bookID, err)
	}
	var errs []error
	for _, listed := range files {
		if _, ok := repointPath(listed.FilePath, from, to); !ok {
			continue
		}
		bf, gerr := rs.db.GetBookFileByID(bookID, listed.ID)
		if gerr != nil || bf == nil {
			errs = append(errs, fmt.Errorf("re-read book_file %s: %v", listed.ID, gerr))
			continue
		}
		np, ok := repointPath(bf.FilePath, from, to)
		if !ok {
			continue
		}
		bf.FilePath = np
		// An iTunes-linked row's location follows the file back.
		if bf.ITunesPath != "" && rs.ComputeITunesPath != nil {
			if ip := rs.ComputeITunesPath(np); ip != "" {
				bf.ITunesPath = ip
			}
		}
		if uerr := rs.db.UpdateBookFile(bf.ID, bf); uerr != nil {
			errs = append(errs, fmt.Errorf("repoint book_file %s: %w", bf.ID, uerr))
		}
	}
	return errors.Join(errs...)
}

// repointPath maps p from under from to under to. p == from maps to to.
func repointPath(p, from, to string) (string, bool) {
	if p == from {
		return to, true
	}
	if rest, ok := strings.CutPrefix(p, strings.TrimSuffix(from, string(os.PathSeparator))+string(os.PathSeparator)); ok {
		return filepath.Join(to, rest), true
	}
	return "", false
}

// RevertHistorySource is the Source of the history rows a revert records for
// the book columns it restores. The operation id goes in the row's BatchID,
// never in Source, so every revert reads as one source.
const RevertHistorySource = "operation_revert"

// modifyBook runs fn inside ModifyBook, turns "the book is gone" into the
// same refusal loadBook gives, and records one history row per tracked
// column the write changed (database.RecordBookEditHistory, so series_id and
// author_id rows carry their refs), Source RevertHistorySource, BatchID the
// operation id, change type "undo" (metafetch.ChangeTypeApplyUndo, which
// "undo last apply" never treats as an apply).
//
// WHY: a revert used to restore columns with no history row. A series link
// journaled with an empty old value (junk-author linkSeries, dedup
// MergeSeries) was reverted to nil while the newest history still said "set
// to X", so the (since retired) maintenance.relink-stale-series fixer read the
// history as agreeing and re-proposed the link the owner had just reverted.
//
// The write has committed when history is recorded; a history failure is
// logged at Error and does not fail the restore.
func (rs *RevertService) modifyBook(opID, id string, fn func(*database.Book) error) error {
	updated, err := recordedModifyBook(rs.db, opID, id, fn)
	if err != nil {
		return err
	}
	if updated == nil {
		return &undo.ReferentError{Reason: undo.ReasonBookMissing, Detail: fmt.Sprintf("book %s no longer exists", id)}
	}
	return nil
}

// markRevertedNames marks a book for write-back when a revert changed its author,
// narrator or series: the merge being undone may have reached the files, which
// then hold the undone name. A revert of a rename marks inside the store's rename.
func markRevertedNames(before, after *database.Book, creditsChanged bool) {
	if creditsChanged || !sameIntPtr(before.AuthorID, after.AuthorID) || !sameIntPtr(before.SeriesID, after.SeriesID) ||
		derefStr(before.Narrator) != derefStr(after.Narrator) {
		database.MarkTagChanges(before, after, true)
	}
}

// recordedModifyBook is db.ModifyBook plus the history rows of what the
// committed attempt changed (see modifyBook). It returns ModifyBook's own
// result, so it can stand in for ModifyBook (revertHistoryStore). A refused
// write (fn's error, ErrSkipBookWrite) records nothing.
func recordedModifyBook(db revertServiceStore, opID, id string, fn func(*database.Book) error) (*database.Book, error) {
	var before, after *database.Book
	var at time.Time
	updated, err := db.ModifyBook(id, func(book *database.Book) error {
		before, after = nil, nil
		snap, serr := database.SnapshotBook(book)
		if serr != nil {
			return serr
		}
		if ferr := fn(book); ferr != nil {
			return ferr
		}
		markRevertedNames(snap, book, false)
		post, perr := database.SnapshotBook(book)
		if perr != nil {
			return perr
		}
		// Captured on every invocation, so a retried callback leaves the
		// values (and the time) of the attempt that committed. The time is
		// taken here, beside the write, not after the store returns.
		before, after, at = snap, post, time.Now()
		return nil
	})
	if err != nil || updated == nil || before == nil || after == nil {
		return updated, err
	}
	if _, herr := database.RecordBookEditHistory(revertHistoryRecorder{db, opID}, before, after,
		metafetch.ChangeTypeApplyUndo, RevertHistorySource, at, nil, nil); herr != nil {
		revertLog.Error("revert of operation %s restored book %s but its history was not fully recorded: %s",
			logger.SanitizeLogValue(opID), logger.SanitizeLogValue(id), logger.SanitizeLogValue(herr.Error()))
	}
	return updated, nil
}

// recordedModifyBookCredits is m.ModifyBookCredits plus the history rows of what
// the committed attempt changed on the book row, as recordedModifyBook records
// them: a revert that restores a tracked column (the narrator, the primary
// author) in the same commit as the credit lists must leave the same history a
// column-only restore leaves. A refused write (fn's error, ErrSkipBookWrite)
// records nothing.
func recordedModifyBookCredits(db revertServiceStore, m database.BookCreditsModifier, opID, id string,
	fn func(*database.Book, *database.BookCreditsEdit) error) (*database.Book, error) {
	var before, after *database.Book
	var at time.Time
	updated, _, err := m.ModifyBookCredits(id, func(book *database.Book, credits *database.BookCreditsEdit) error {
		before, after = nil, nil
		snap, serr := database.SnapshotBook(book)
		if serr != nil {
			return serr
		}
		authors, narrators := slices.Clone(credits.Authors), slices.Clone(credits.Narrators)
		if ferr := fn(book, credits); ferr != nil {
			return ferr
		}
		markRevertedNames(snap, book, !undo.SameJunction(authors, credits.Authors) || !undo.SameNarratorRows(narrators, credits.Narrators))
		post, perr := database.SnapshotBook(book)
		if perr != nil {
			return perr
		}
		before, after, at = snap, post, time.Now()
		return nil
	})
	if err != nil || updated == nil || before == nil || after == nil {
		return updated, err
	}
	if _, herr := database.RecordBookEditHistory(revertHistoryRecorder{db, opID}, before, after,
		metafetch.ChangeTypeApplyUndo, RevertHistorySource, at, nil, nil); herr != nil {
		revertLog.Error("revert of operation %s restored book %s but its history was not fully recorded: %s",
			logger.SanitizeLogValue(opID), logger.SanitizeLogValue(id), logger.SanitizeLogValue(herr.Error()))
	}
	return updated, nil
}

// revertHistoryStore is the revert's store with every ModifyBook recorded
// (recordedModifyBook). It is handed to the versionprimary helpers the
// version-group settle calls (Crown, EnsureSinglePrimary), whose writes of
// is_primary_version would otherwise leave no history. versionprimary's other
// callers keep their own stores.
type revertHistoryStore struct {
	revertServiceStore
	opID string
}

func (s revertHistoryStore) ModifyBook(id string, fn func(*database.Book) error) (*database.Book, error) {
	return recordedModifyBook(s.revertServiceStore, s.opID, id, fn)
}

// revertHistoryRecorder stamps the operation id into every history row's
// BatchID on its way to the store.
type revertHistoryRecorder struct {
	db    revertServiceStore
	batch string
}

func (r revertHistoryRecorder) RecordMetadataChange(rec *database.MetadataChangeRecord) error {
	rec.BatchID = r.batch
	return r.db.RecordMetadataChange(rec)
}

func (r revertHistoryRecorder) GetAuthorByID(id int) (*database.Author, error) {
	return r.db.GetAuthorByID(id)
}

func (r revertHistoryRecorder) GetSeriesByID(id int) (*database.Series, error) {
	return r.db.GetSeriesByID(id)
}

// revertBookFileReassign moves one book_file row from the book it was moved
// onto (BookID) back to the book it came from (OldValue). The store refuses the
// move when the row is no longer under BookID, so a row something else has
// moved since fails the change instead of being taken from its new owner.
// Nothing is deleted either way.
//
// A source book that is retired now is moved back onto when THIS operation
// retired it (one of its book_soft_delete rows still matches the book,
// undo.CheckSoftDeleteCurrent: the revert restores that book after its rows
// are back), or when it was already retired before this move (its deletion
// is older than the row: the move took the file off a retired book, as the
// fragment fixer's carry row takes a run's files off a survivor a dedup
// merge retired, and moving it back is exactly the state before). A source
// something else retired after the move (a user merge that finished an
// interrupted repair by hand, a dedup merge) is refused: the row would land
// on a deleted book, out of every view, while the book that now holds it
// stays live. A row reverted alone (plan nil) has no view of its
// operation's other rows and is not checked.
func (rs *RevertService) revertBookFileReassign(c *database.OperationChange, plan *undo.RevertPlan) error {
	fileID, ok := undo.BookFileIDFromField(c.FieldName)
	if !ok {
		return fmt.Errorf("no book_file id in field %q", c.FieldName)
	}
	if _, err := rs.loadBook(c.BookID); err != nil {
		return err
	}
	src, err := rs.loadBook(c.OldValue)
	if err != nil {
		return err
	}
	if src != nil && src.IsSoftDeleted() && plan != nil && !retiredByThisOp(src, plan) && !retiredBefore(src, c) {
		merged := ""
		if src.MergedIntoBookID != nil {
			merged = " (merged into " + *src.MergedIntoBookID + ")"
		}
		return driftRefusal("book %s, which this operation moved file %s off, was retired by something else since%s; moving the file back would leave it on a deleted book, so it stays on %s",
			c.OldValue, fileID, merged, c.BookID)
	}
	// Not found is (nil, nil); an error is a failed read, never "absent".
	onTarget, err := rs.db.GetBookFileByID(c.BookID, fileID)
	if err != nil {
		return fmt.Errorf("read book_file %s on %s: %w", fileID, c.BookID, err)
	}
	onSource, err := rs.db.GetBookFileByID(c.OldValue, fileID)
	if err != nil {
		return fmt.Errorf("read book_file %s on %s: %w", fileID, c.OldValue, err)
	}
	// A row retired since is neither "still on the target" nor "back on the
	// source": a later retire owns it, and is reversed first, never overwritten.
	for _, f := range []*database.BookFile{onTarget, onSource} {
		if f != nil && f.Retired {
			return undo.RetiredRowRefusal(f)
		}
	}
	if err := undo.CheckReassignCurrent(onTarget != nil, onSource != nil, c); err != nil {
		return err
	}
	if err := rs.db.MoveBookFilesToBook([]string{fileID}, c.BookID, c.OldValue); err != nil {
		return fmt.Errorf("move book_file %s from %s back to %s: %w", fileID, c.BookID, c.OldValue, err)
	}
	return nil
}

// retiredByThisOp reports whether retired book b was retired by the
// operation plan reverts: one of its book_soft_delete rows for b still
// matches b (the revert's own soft-delete check, so the revert restores it).
func retiredByThisOp(b *database.Book, plan *undo.RevertPlan) bool {
	for _, r := range plan.Order {
		if r.ChangeType == undo.ChangeTypeBookSoftDelete && r.BookID == b.ID &&
			undo.CheckSoftDeleteCurrent(b, r, plan.Stamps) == nil {
			return true
		}
	}
	return false
}

// retiredBefore reports whether retired book b's deletion is older than
// journal row c (the move off it): b was retired when the move ran. A book
// with no deletion time is not.
func retiredBefore(b *database.Book, c *database.OperationChange) bool {
	return b.MarkedForDeletionAt != nil && b.MarkedForDeletionAt.Before(c.CreatedAt)
}

// partialTagRestore reports a row put back only in part: a snapshot
// tag_write row whose kept properties changed since the operation, a metadata
// apply batch with fields left, or a merge_combine_journal row whose undo
// returned warnings (merge.CombineUndoResult.Warnings). RevertOperation counts
// the row restored and reports detail in RevertResult.Kept. combineNotes is
// set (to the undo's warnings) only for a combine row: RevertOperation counts
// it in CombinesUndoneInPart, not PartiallyRestored, and Summary lists the
// notes.
type partialTagRestore struct {
	detail string
	// combineNotes is set (to the undo's warnings) only for a combine row.
	combineNotes []merge.Warning
	// userIDs are the accounts detail names: the union of the accounts the
	// warnings it was built from name (merge.Warning.UserIDs). Set by whoever
	// builds detail from warnings; RevertResult.WithoutUserData withholds the
	// Kept line by it.
	userIDs []string
}

// supersededRestore is a row's revert that wrote nothing because what it
// would restore no longer applies (see RevertResult.Superseded). The row is
// marked reverted and counted Superseded, never Restored.
type supersededRestore struct {
	detail string
}

// markerRestore is what the revert of a survivor-side marker row of a retire's
// carry returns (undo.IsMarker): nothing was written and nothing is owed, so
// the row is marked reverted and counted in RevertResult.Markers, not in
// Restored.
type markerRestore struct{}

// indexRestore is what the revert of a collection or playlist row of a
// retire's carry returns AFTER it wrote the book back, when it could not find
// the slot by the recorded neighbours and used the recorded index. The row is
// restored; RevertOperation counts it in RevertResult.RestoredByIndex and
// names it in Kept.
type indexRestore struct{ detail string }

func (i *indexRestore) Error() string { return "restored by index: " + i.detail }

// handEdited is what the revert of a collection or playlist row of a retire's
// carry returns AFTER it wrote the book back, when the list had been arranged by
// hand since (undo.MemberResult.Kept). The row is restored; RevertOperation
// counts it in RevertResult.ListsEditedByHand and names it in Kept.
type handEdited struct{ detail string }

func (h *handEdited) Error() string { return "restored beside hand-arranged books: " + h.detail }

// survivorReleased is what the revert of a collection or playlist row returns
// when the retired book was already listed again and the survivor the row had
// borrowed, which nothing else stands on, was still in the list and was taken
// out (undo.RestoreMember). The row counts as already restored, the repair is
// counted in RevertResult.SurvivorsReleased and named in Kept.
type survivorReleased struct{ detail string }

// retiredLeftOut is what the revert of a collection or playlist row returns
// when the retired book was not put back because it was itself a survivor
// listed only for retires that no longer stand (undo.RetiredStaysOut). The row
// counts as restored; RevertOperation counts it in RevertResult.BooksLeftOut
// and names it in Kept.
type retiredLeftOut struct{ detail string }

func (r *retiredLeftOut) Error() string { return "retired book left out: " + r.detail }

func (s *survivorReleased) Error() string { return "survivor released: " + s.detail }

func (*markerRestore) Error() string { return "marker: nothing to restore" }

func (s *supersededRestore) Error() string { return "superseded: " + s.detail }

func (p *partialTagRestore) Error() string { return "tag restored in part: " + p.detail }

// revertTagSnapshot is revertTagWrite for a per-property snapshot row. The
// caller holds the path lock and has checked the file exists and is not
// protected.
func (rs *RevertService) revertTagSnapshot(c *database.OperationChange, tag, target string) error {
	current, err := rs.ReadTags(target)
	if err != nil {
		return fmt.Errorf("tag %s not restored: the current tags of %s cannot be read: %w", tag, target, err)
	}
	cur, known := current[tag]
	if !known {
		// ReadTagProperties leaves a key out when one of its properties
		// holds several values: none the organize wrote, so something
		// changed since, and one string per property cannot compare it.
		return driftRefusal("tag %s of %s now holds several values in one property, not %q as the organize wrote it; the later value is kept", tag, target, c.NewValue)
	}
	plan, err := metadata.PlanSnapshotRestore(tag, c.OldValue, c.NewValue, cur)
	if err != nil {
		return fmt.Errorf("tag %s not restored: %w", tag, err)
	}
	if len(plan.Restored) == 0 && len(plan.Already) == 0 {
		return driftRefusal("tag %s of %s: %s changed since the organize wrote %q; the later values are kept",
			tag, target, strings.Join(plan.Kept, ", "), c.NewValue)
	}
	if plan.Write != "" {
		if err := rs.WriteTags(target, map[string]any{tag: plan.Write}); err != nil {
			return fmt.Errorf("failed to write tag %s back to %s: %w", tag, target, err)
		}
	}
	if len(plan.Kept) > 0 {
		return &partialTagRestore{detail: fmt.Sprintf("tag %s of %s: restored %s; kept %s, changed since the organize wrote %q",
			tag, target, strings.Join(append(plan.Restored, plan.Already...), ", "), strings.Join(plan.Kept, ", "), c.NewValue)}
	}
	return nil
}

// driftRefusal refuses a row whose field no longer holds the value the
// operation wrote: restoring OldValue would overwrite a later change. The
// preflight reports the same state (undo.ReasonChangedSince).
func driftRefusal(format string, args ...any) error {
	return &undo.ReferentError{Reason: undo.ReasonChangedSince, Detail: fmt.Sprintf(format, args...)}
}

// revertBookFileTrack puts a book_file row's track number back, but only while
// the row still carries the number the operation set (compare-and-set under
// merge.LockMergeRMW, the lock the apply wrote under). The ledger is reversed
// newest first, so this runs while the row is still on BookID, before its
// book_file_reassign row moves it back.
func (rs *RevertService) revertBookFileTrack(c *database.OperationChange) error {
	fileID, ok := undo.BookFileIDFromField(c.FieldName)
	if !ok {
		return fmt.Errorf("no book_file id in field %q", c.FieldName)
	}
	old, err := strconv.Atoi(c.OldValue)
	if err != nil {
		return fmt.Errorf("track %q is not a number: %w", c.OldValue, err)
	}
	set, err := strconv.Atoi(c.NewValue)
	if err != nil {
		return fmt.Errorf("track %q is not a number: %w", c.NewValue, err)
	}
	defer rs.lockMerge()()
	f, err := rs.db.GetBookFileByID(c.BookID, fileID)
	if err != nil || f == nil {
		return driftRefusal("book_file %s is no longer on book %s (err=%v)", fileID, c.BookID, err)
	}
	if f.Retired {
		return undo.RetiredRowRefusal(f)
	}
	if f.TrackNumber != set {
		// Already the old number (a journaled step never written) is no
		// drift; anything else is.
		return undo.CheckTrackCurrent(f.TrackNumber, c)
	}
	f.TrackNumber = old
	if err := rs.db.UpdateBookFile(f.ID, f); err != nil {
		return fmt.Errorf("restore track of book_file %s: %w", fileID, err)
	}
	return nil
}

// revertBookFileRepoint puts a book_file row back at the location it had
// before a repoint that moved nothing on disk: path, Missing flag, hash and
// size, exactly as recorded. Compare-and-set: the row must still hold every
// field of the location the repoint wrote, or the revert is refused as drift.
// No file is touched.
func (rs *RevertService) revertBookFileRepoint(c *database.OperationChange) error {
	fileID, ok := undo.BookFileIDFromField(c.FieldName)
	if !ok {
		return fmt.Errorf("no book_file id in field %q", c.FieldName)
	}
	was, err := database.DecodeBookFileLocation(c.OldValue)
	if err != nil {
		return err
	}
	defer rs.lockMerge()()
	f, err := rs.db.GetBookFileByID(c.BookID, fileID)
	if err != nil || f == nil {
		return driftRefusal("book_file %s is no longer on book %s (err=%v)", fileID, c.BookID, err)
	}
	if f.Retired {
		return undo.RetiredRowRefusal(f)
	}
	// Path and Missing only (undo.CheckRepointCurrent): a hash or size a scan
	// filled in since does not make the row someone else's; a row already back
	// where it was (a journaled repoint never written) is already restored.
	if err := undo.CheckRepointCurrent(f, c); err != nil {
		return err
	}
	vacated := f.FilePath
	was.Apply(f)
	if err := rs.db.UpdateBookFile(f.ID, f); err != nil {
		return fmt.Errorf("restore location of book_file %s: %w", fileID, err)
	}
	if vacated == f.FilePath {
		return nil
	}
	// A repoint at a file another row also names (the fragment fixer's moved
	// class, the duplicate-copies fixer's repoint onto a copy's present twin)
	// took the single-owner book_file_path key from that row; moving this row
	// off the path dropped the key. Hand it back so GetBookFileByPath names a
	// row at the path again.
	set, err := database.DecodeBookFileLocation(c.NewValue)
	if err != nil {
		return err
	}
	atPath, _ := rs.db.(bookFilesAtPathReader)
	return rs.reindexVacatedPath(atPath, vacated, f.ID, set.KeyOwnerBook, set.KeyOwnerRow)
}

// reindexVacatedPath points the single-owner book_file_path key at one other
// row at path again after the row except left the path. Only the key is
// written (ClaimBookFilePathKey): no row write, no aggregate recompute, no
// change notification, so the key can go back to an iTunes copy's row
// without writing to the iTunes book.
//
// The row is the key's owner the repoint journaled (ownerBook/ownerRow),
// while it is still at path, iTunes or not, and whether its book is live or
// soft-deleted since. A repoint journaled before the owner was recorded, or an
// owner since gone or moved, falls back to the rows at path: a live book's
// first, then a soft-deleted book's. A retired BOOK FILE ROW (a version held by
// another book, database.BookFile.Retired) is never a candidate for the key
// while any non-retired row can take it (a live row always owns the key over a
// retired one: the single-owner index rule), and ClaimBookFilePathKey refuses
// it. The one retired row that does get the key back is the journaled owner,
// as a last resort, through ClaimRetiredBookFilePathKey: a retired row keeps a
// path key while no live row carries the path, so after a repoint took the key
// from it, the revert gives it back and the single-row claim read
// (GetBookFileByPathIncludingRetired) does not see the path as free. While any
// live row carries the path (an iTunes row included, which is never handed the
// key but still counts) the key is not given back to the retired row.
// The fallback never picks an iTunes row (a row or book iTunes id, a row
// iTunes path), which it cannot tell was the owner; nor does anything act on
// a path under books/itunes/**. With no eligible row the key stays dropped.
func (rs *RevertService) reindexVacatedPath(atPath bookFilesAtPathReader, path, except, ownerBook, ownerRow string) error {
	if pathutil.UnderFrozenITunesTree(path) {
		return nil
	}
	var cands []database.BookFile
	if ownerRow != "" && ownerRow != except {
		o, err := rs.db.GetBookFileByID(ownerBook, ownerRow)
		if err != nil {
			return fmt.Errorf("read the path key's owner %s: %w", ownerRow, err)
		}
		if o != nil {
			cands = append(cands, *o)
		}
	}
	if atPath != nil {
		others, err := atPath.BookFilesAtPath(path)
		if err != nil {
			return fmt.Errorf("rows at %s: %w", path, err)
		}
		cands = append(cands, others...)
	}
	var owner, live, hidden []database.BookFile
	var retiredOwner *database.BookFile
	// liveAtPath is set when any non-retired row other than except carries the
	// path, whether or not it is eligible for the key (an iTunes row never is).
	// The retired fallback below must not run then: a retired row keeps a path
	// key only while no live row carries the path.
	liveAtPath := false
	seen := map[string]bool{}
	for i := range cands {
		o := cands[i]
		if o.ID == except || seen[o.ID] || o.FilePath != path {
			continue
		}
		if o.Retired {
			if o.ID == ownerRow {
				seen[o.ID] = true
				retiredOwner = &o
			}
			continue
		}
		seen[o.ID] = true
		liveAtPath = true
		b, err := rs.db.GetBookByID(o.BookID)
		if err != nil {
			return fmt.Errorf("read %s: %w", o.BookID, err)
		}
		itunes := o.ITunesPersistentID != "" || o.ITunesPath != "" || (b != nil && b.ITunesPersistentID != nil && *b.ITunesPersistentID != "")
		switch {
		case o.ID == ownerRow && b != nil:
			owner = append(owner, o) // the key's owner before, iTunes or not, live or retired since
		case itunes:
		case b != nil && !b.IsSoftDeleted():
			live = append(live, o)
		default:
			hidden = append(hidden, o)
		}
	}
	for _, o := range append(append(owner, live...), hidden...) {
		claimed, err := rs.db.ClaimBookFilePathKey(o.BookID, o.ID, path)
		if err != nil {
			return fmt.Errorf("re-index %s at %s: %w", o.ID, path, err)
		}
		if claimed {
			return nil
		}
	}
	if retiredOwner == nil || liveAtPath {
		return nil
	}
	// No row at the path is live, so no non-retired row took the key: it goes
	// back to the retired row that held it. A store that cannot claim for a
	// retired row cannot hold one.
	claimer, ok := database.AsCapability[database.RetiredPathKeyClaimer](rs.db)
	if !ok {
		return fmt.Errorf("re-index %s at %s: the store cannot hand a path key to a retired row", retiredOwner.ID, path)
	}
	if _, err := claimer.ClaimRetiredBookFilePathKey(retiredOwner.BookID, retiredOwner.ID, path); err != nil {
		return fmt.Errorf("re-index retired %s at %s: %w", retiredOwner.ID, path, err)
	}
	return nil
}

// revertBookMergedInto puts a retired book's merged_into_book_id back
// (OldValue "" is unset) while it still names the book the operation set, and
// while the book holds no retired rows (undo.CheckNotRetiredShell). A retire's
// own operation un-retires its shell's rows first: the plan orders this row
// after them and refuses it unless each was restored (RevertPlan.Gate), so the
// store shows them back by the time this runs.
func (rs *RevertService) revertBookMergedInto(c *database.OperationChange) error {
	defer rs.lockMerge()()
	return rs.modifyBook(c.OperationID, c.BookID, func(book *database.Book) error {
		if err := undo.CheckMergedIntoCurrent(book, c); err != nil {
			return err
		}
		// Under the merge lock every retire holds, and the book's write stripe
		// (the retired-row reads are lock-free); before the write, and after
		// the currency check so a link already put back still counts restored.
		if err := undo.CheckNotRetiredShell(rs.db, c.BookID, "clear the merged-into link of"); err != nil {
			return err
		}
		if c.OldValue == "" {
			book.MergedIntoBookID = nil
		} else {
			v := c.OldValue
			book.MergedIntoBookID = &v
		}
		return nil
	})
}

// revertUserStateFollow puts every user's listening state back from a
// journaled follow (merge.RestoreFollowedProgress): the retired book's state
// and positions are written back, and the survivor's are restored only while
// they still hold what the follow left. A store without the user-progress
// surface refuses the row rather than drop the progress silently.
func (rs *RevertService) revertUserStateFollow(c *database.OperationChange) error {
	survivor, ok := undo.SurvivorFromField(c.FieldName)
	if !ok {
		return fmt.Errorf("no survivor in field %q", c.FieldName)
	}
	rec, err := undo.DecodeUserStateFollow(c.NewValue)
	if err != nil {
		return &undo.ReferentError{Reason: undo.ReasonOldValueUnparsable, Detail: err.Error()}
	}
	var progress []merge.CombineUserProgress
	if err := json.Unmarshal(rec.Progress, &progress); err != nil {
		return &undo.ReferentError{Reason: undo.ReasonOldValueUnparsable, Detail: fmt.Sprintf("progress: %v", err)}
	}
	if _, err := rs.loadBook(c.BookID); err != nil {
		return err
	}
	if _, err := rs.loadBook(survivor); err != nil {
		return err
	}
	db, ok := database.AsCapability[merge.UserProgressMerger](rs.db)
	if !ok {
		return fmt.Errorf("store cannot restore user progress; %d user(s) left on %s", len(progress), survivor)
	}
	defer rs.lockMerge()()
	warns, err := merge.RestoreFollowedProgress(db, survivor, c.BookID, rec.SyncRedirected, progress)
	for _, w := range warns {
		revertLog.Warn("revert of change %s: %s", c.ID, logger.SanitizeLogValue(w.Text))
	}
	return err
}

// revertBookPathUpdate restores a book's file_path that was changed with
// nothing moved on disk (unlike file_move, which moves the file back too), but
// only while the path is still the one the operation set. The check and the
// write both run on the row as read under the book's write stripe.
func (rs *RevertService) revertBookPathUpdate(c *database.OperationChange) error {
	defer rs.lockMerge()()
	return rs.modifyBook(c.OperationID, c.BookID, func(book *database.Book) error {
		if err := undo.CheckPathUpdateCurrent(book, c); err != nil {
			return err
		}
		book.FilePath = c.OldValue
		return nil
	})
}

// revertITunesPathClear puts back an iTunes path the stale-itunes-path
// repair cleared, on the book or on one book_file row, only while the field
// is still empty (undo.CheckITunesPathClearCurrent: a field holding the old
// path again is already restored; any other value was written since and is
// refused, never overwritten). Database only: nothing on disk or in iTunes
// is touched.
func (rs *RevertService) revertITunesPathClear(c *database.OperationChange) error {
	if !undo.ITunesPathClearValid(c) {
		return fmt.Errorf("itunes_path_clear row %s is malformed (field %q)", c.ID, c.FieldName)
	}
	defer rs.lockMerge()()
	if c.FieldName == undo.ITunesPathBookField {
		return rs.modifyBook(c.OperationID, c.BookID, func(book *database.Book) error {
			cur := ""
			//lint:ignore SA1019 the revert restores the legacy book.itunes_path column the stale-path repair cleared; it must read and write that exact column
			if book.ITunesPath != nil {
				//lint:ignore SA1019 the revert restores the legacy book.itunes_path column the stale-path repair cleared; it must read and write that exact column
				cur = *book.ITunesPath
			}
			if err := undo.CheckITunesPathClearCurrent(cur, c); err != nil {
				return err
			}
			old := c.OldValue
			//lint:ignore SA1019 the revert restores the legacy book.itunes_path column the stale-path repair cleared; it must read and write that exact column
			book.ITunesPath = &old
			return nil
		})
	}
	fileID, _ := undo.BookFileIDFromField(c.FieldName)
	f, err := rs.db.GetBookFileByID(c.BookID, fileID)
	if err != nil || f == nil {
		return driftRefusal("book_file %s is no longer on book %s (err=%v)", fileID, c.BookID, err)
	}
	if f.Retired {
		return undo.RetiredRowRefusal(f)
	}
	if err := undo.CheckITunesPathClearCurrent(f.ITunesPath, c); err != nil {
		return err
	}
	written, err := rs.db.ModifyBookFile(c.BookID, fileID, func(cur *database.BookFile) error {
		// Compare-and-set under the row's write lock: the field must still
		// be the empty value the repair left.
		if err := undo.CheckITunesPathClearCurrent(cur.ITunesPath, c); err != nil {
			return err
		}
		cur.ITunesPath = c.OldValue
		return nil
	})
	if err != nil {
		return err
	}
	if written == nil {
		return driftRefusal("book_file %s vanished from book %s", fileID, c.BookID)
	}
	return nil
}

// revertBookFileMove moves one file of a multi-file in-place organize back
// from NewValue to OldValue and repoints its book_file row. Compare-and-set on
// every side: the row must still name NewValue, the file must be there, and
// OldValue must be free; otherwise nothing moves and the row is refused. A
// failed row write moves the file forward again, so the row and the disk never
// disagree. Nothing is deleted.
func (rs *RevertService) revertBookFileMove(c *database.OperationChange) error {
	fileID, ok := undo.BookFileIDFromField(c.FieldName)
	if !ok {
		return fmt.Errorf("no book_file id in field %q", c.FieldName)
	}
	release := rs.lockPaths(c.NewValue, c.OldValue)
	defer release()
	if _, err := rs.loadBook(c.BookID); err != nil {
		return err
	}
	bf, err := rs.db.GetBookFileByID(c.BookID, fileID)
	if err != nil || bf == nil {
		return driftRefusal("book_file %s is no longer on book %s", fileID, c.BookID)
	}
	if bf.Retired {
		return undo.RetiredRowRefusal(bf)
	}
	if bf.FilePath != c.NewValue {
		if bf.FilePath == c.OldValue {
			return nil // already moved back
		}
		return driftRefusal("book_file %s path is %q, not %q as the operation left it", fileID, bf.FilePath, c.NewValue)
	}
	if _, err := os.Lstat(c.NewValue); err != nil {
		// Two rows at one path moved as one file. The first row's revert
		// put the file back; this row only needs repointing, and only when
		// a sibling row of the same book already names OldValue.
		if rs.siblingRowAt(c.BookID, bf.ID, c.OldValue) {
			bf.FilePath = c.OldValue
			if err := rs.db.UpdateBookFile(bf.ID, bf); err != nil {
				return fmt.Errorf("repoint duplicate book_file %s: %w", bf.ID, err)
			}
			return nil
		}
		return fmt.Errorf("file is no longer at %s; nothing moved back", c.NewValue)
	}
	if _, err := os.Lstat(c.OldValue); err == nil {
		return fmt.Errorf("%s is occupied again; refusing to move %s over it", c.OldValue, c.NewValue)
	}
	if err := os.MkdirAll(filepath.Dir(c.OldValue), 0o775); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(c.OldValue), err)
	}
	if err := os.Rename(c.NewValue, c.OldValue); err != nil {
		return fmt.Errorf("failed to move file back from %s to %s: %w", c.NewValue, c.OldValue, err)
	}
	bf.FilePath = c.OldValue
	if bf.ITunesPath != "" && rs.ComputeITunesPath != nil {
		if ip := rs.ComputeITunesPath(c.OldValue); ip != "" {
			bf.ITunesPath = ip
		}
	}
	if err := rs.db.UpdateBookFile(bf.ID, bf); err != nil {
		if rbErr := organizer.MoveExclusive(c.OldValue, c.NewValue); rbErr != nil {
			return fmt.Errorf("repoint book_file %s: %w; moving the file forward again also failed: %v", bf.ID, err, rbErr)
		}
		return fmt.Errorf("repoint book_file %s: %w", bf.ID, err)
	}
	return nil
}

// siblingRowAt reports whether book bookID has a book_file row other than
// exceptID at path.
func (rs *RevertService) siblingRowAt(bookID, exceptID, path string) bool {
	rows, err := rs.filesIncludingRetired(bookID)
	if err != nil {
		return false
	}
	for _, r := range rows {
		if r.ID != exceptID && r.FilePath == path {
			return true
		}
	}
	return false
}

// revertBookSoftDelete clears a book's deletion mark. A book purged since is
// refused; one already restored is left as it is.
//
// The library state follows the shared restore rule
// (database.RestoreLibraryStateFromTrash): a trash path that labelled the row
// "deleted" (reconcile's) left it labelled after the revert until 2026-10-01.
// MergedIntoBookID is NOT cleared here, unlike a user restore: an operation
// that set it journals that change itself, and reverting it restores the
// value the book had before the operation, which may be a pointer that
// predates it.
func (rs *RevertService) revertBookSoftDelete(c *database.OperationChange, stamps undo.SoftDeleteStamps) error {
	// The library state is decided on the book's LIVE rows, as the user-facing
	// restore (merge.RestoreFromTrash) and the combine undo decide it: a
	// retired version sitting under the old /books/newbooks tree says nothing
	// about whether the book's own files are organized, and counting it demoted
	// an organized holder to "imported" (out of the ABS listing). Only a book
	// with no live row at all falls back to its retired rows, so that a holder
	// whose only files are retired versions is not demoted for having none.
	files, err := rs.db.GetBookFiles(c.BookID)
	if err == nil && len(files) == 0 {
		files, err = rs.filesIncludingRetired(c.BookID)
	}
	if err != nil {
		return fmt.Errorf("read files of %s: %w", c.BookID, err)
	}
	env := merge.TrashRestoreEnv()
	defer rs.lockMerge()()
	// The group's incumbent is read and the yield written under the group's
	// lock (merge lock, then group lock, then the book's write lock, the
	// order merge.RestoreFromTrashLocked uses), so no hand-off changes the group
	// in between.
	cur, err := rs.db.GetBookByID(c.BookID)
	if err != nil {
		return fmt.Errorf("read %s: %w", c.BookID, err)
	}
	if cur != nil && database.IsInTrash(cur) {
		// A retired shell is not brought back: it would return as an empty book
		// beside the audio retired under another book. Refused under the merge
		// lock the retire holds, before the first write; the preflight asks the
		// same question (undo.CheckNotRetiredShell).
		if err := database.RefuseRetiredShell(rs.db, c.BookID, "restore"); err != nil {
			return fmt.Errorf("book %s: not restored, %w", c.BookID, err)
		}
	}
	gid, incumbent := "", ""
	if cur != nil && cur.VersionGroupID != nil {
		gid = strings.TrimSpace(*cur.VersionGroupID)
	}
	unlock := func() {}
	if gid != "" {
		unlock = versionprimary.LockGroup(gid)
		if incumbent, err = versionprimary.IncumbentExcept(rs.db, gid, c.BookID); err != nil {
			unlock()
			return err
		}
	}
	err = rs.modifyBook(c.OperationID, c.BookID, func(book *database.Book) error {
		// A live book is already restored; a stamped row is reverted only
		// while the book carries a stamp this operation journaled for it
		// (undo.CheckSoftDeleteCurrent).
		if err := undo.CheckSoftDeleteCurrent(book, c, stamps); err != nil {
			return err
		}
		notMarked := false
		book.MarkedForDeletion = &notMarked
		book.MarkedForDeletionAt = nil
		database.RestoreLibraryStateFromTrash(book, files, env)
		// Its group has had another primary since it was retired (a
		// retire's hand-off): it comes back non-primary, as a trash restore
		// does (versionprimary.YieldToIncumbent), so a stale true, or a nil
		// read as primary, never doubles the group. A demote revert later
		// in the ledger (same operation) re-crowns it deliberately, in the
		// settle pass, unless the incumbent's true is one the operation
		// never wrote (settleGroup's laterPick).
		if incumbent != "" && book.VersionGroupID != nil && strings.TrimSpace(*book.VersionGroupID) == gid {
			versionprimary.YieldToIncumbent(book, incumbent)
			if book.IsPrimaryVersion == nil {
				no := false
				book.IsPrimaryVersion = &no
			}
		}
		// A row that comes back as the loser of a live merge survivor is
		// never a primary: Crown and EnsureSinglePrimary skip it (not
		// Electable), so a true it carries (a demote revert that wrote it
		// while the book was retired) would stay, and ABSLibraryFilter,
		// which does not read MergedIntoBookID, would list it next to the
		// real primary. The survivor is read inside the callback, as close
		// to the write as it can be; holding this book's stripe does not
		// stop the survivor being trashed meanwhile (a batch soft-delete or
		// DeleteBook takes no lock this one waits on), so this narrows the
		// window rather than closing it.
		if book.MergedIntoBookID != nil && *book.MergedIntoBookID != "" && versionprimary.StoreAlive(rs.db)(*book.MergedIntoBookID) {
			no := false
			book.IsPrimaryVersion = &no
		}
		return nil
	})
	// The group's primary is settled once, after every row of the
	// operation has run (settleGroups).
	unlock()
	return err
}

// primaryFlagString renders a primary flag for a message: "nil", "true" or
// "false".
func primaryFlagString(v *bool) string {
	if v == nil {
		return "nil"
	}
	return strconv.FormatBool(*v)
}

// revertBookPrimaryDemote restores a retired book's primary flag ("" is
// nil, the never-set shape, which reads as primary) while it is still the
// false the operation wrote. It writes only the flag: re-crowning the book
// over the sibling the operation handed the group to is the settle pass's,
// once every row has run (settleGroups crowns the book whose demote this
// run reverted, or returns it explicit false when another member's true is
// one the operation never wrote), so a nil written here never stays beside
// that sibling's true, and no later row of the same book finds a flag it
// did not expect.
//
// A LIVE book merged into a live survivor is left as it is: such a loser is
// not Electable, and an explicit true on it would put it in the ABS library
// (ABSLibraryFilter does not read MergedIntoBookID) next to the group's
// primary. The row is marked reverted as Superseded (supersededRestore),
// never Restored.
func (rs *RevertService) revertBookPrimaryDemote(c *database.OperationChange) error {
	var restored *bool
	switch c.OldValue {
	case "":
	case "true", "false":
		v := c.OldValue == "true"
		restored = &v
	default:
		return &undo.ReferentError{Reason: undo.ReasonOldValueUnparsable, Detail: fmt.Sprintf("is_primary_version %q", c.OldValue)}
	}
	defer rs.lockMerge()()
	crowns := restored == nil || *restored
	return rs.modifyBook(c.OperationID, c.BookID, func(book *database.Book) error {
		live := !book.IsSoftDeleted()
		if err := undo.CheckPrimaryDemoteCurrent(book, c); err != nil {
			return err
		}
		// The survivor's liveness is read inside the callback, as close to
		// the write as it can be. It is not serialized against trashing the
		// survivor (a batch soft-delete or DeleteBook takes neither the
		// merge lock nor this book's stripe), so this narrows the window in
		// which a stale answer could be acted on; it does not close it.
		if crowns && live && book.MergedIntoBookID != nil && *book.MergedIntoBookID != "" &&
			versionprimary.StoreAlive(rs.db)(*book.MergedIntoBookID) {
			return &supersededRestore{detail: fmt.Sprintf("book %s is merged into live book %s; its primary flag is left %s",
				c.BookID, *book.MergedIntoBookID, primaryFlagString(book.IsPrimaryVersion))}
		}
		book.IsPrimaryVersion = restored
		return nil
	})
}

// revertExternalIDReassign moves one external id back from the book it was
// moved onto (NewValue) to the book it came from (OldValue), while the id
// still names NewValue, and while that book holds no retired rows
// (undo.CheckNotRetiredShell): handing the id back to a shell whose rows stay
// retired under another book would leave a live-looking book that owns no file.
// A retire's own operation un-retires its shell's rows first (the plan orders
// this row after them and refuses it unless each was restored, RevertPlan.Gate).
func (rs *RevertService) revertExternalIDReassign(c *database.OperationChange) error {
	source, extID, ok := undo.ExternalIDFromField(c.FieldName)
	if !ok {
		return fmt.Errorf("no external id in field %q", c.FieldName)
	}
	defer rs.lockMerge()()
	if _, err := rs.loadBook(c.OldValue); err != nil {
		return err
	}
	owner, err := rs.db.GetBookByExternalID(source, extID)
	if err != nil {
		return fmt.Errorf("look up external id %s/%s: %w", source, extID, err)
	}
	if err := undo.CheckExternalIDOwnerCurrent(owner, c); err != nil {
		return err
	}
	if err := undo.CheckNotRetiredShell(rs.db, c.OldValue, "give an external id back to"); err != nil {
		return err
	}
	if err := rs.db.ReassignExternalID(source, extID, c.OldValue); err != nil {
		return fmt.Errorf("move external id %s/%s back to %s: %w", source, extID, c.OldValue, err)
	}
	return nil
}

func (rs *RevertService) revertMetadataUpdate(c *database.OperationChange, plan *undo.RevertPlan) error {
	defer rs.lockMerge()()
	if _, err := rs.loadBook(c.BookID); err != nil {
		return err
	}

	// Refuse before writing anything: a series_id whose series row the same
	// operation deleted would be restored as a dangling reference. The
	// preflight runs the same check, so it reports this row as a conflict. It
	// reads series rows, so it runs before the book's write stripe is taken.
	if err := undo.CheckRestoreReferent(rs.db, c); err != nil {
		return fmt.Errorf("book %s: not restored, %w", c.BookID, err)
	}
	// A series position is paired with the operation's series link
	// (undo.CheckSequencePaired): it goes back only into the series it was
	// numbered in, together with the link when the link is still the
	// operation's. The link's referent is checked here, before the stripe,
	// like the row's own; its error matters only when the link goes back in
	// this write.
	link, err := rs.seriesLinkOf(c, plan)
	if err != nil {
		return fmt.Errorf("book %s: not restored, %w", c.BookID, err)
	}
	var linkReferent error
	if link != nil {
		linkReferent = undo.CheckRestoreReferent(rs.db, link)
	}
	// A repair that wrote a field also locked it (undo.ChangeTypeFieldLock).
	// The value goes back only while that lock is still the repair's or
	// gone: one a person took over makes the value theirs
	// (undo.CheckPairedFieldLock). The lock row is newer, so in this run it
	// was lifted first when it was still the repair's.
	//
	// The check and the value write below run under the book's field-state
	// stripe, held across both: a lock check outside it, followed by the
	// value compare-and-set, let a person's take-over land in between and be
	// left holding the junk value the revert put back. Lock order: field-state
	// stripe, then the book write stripe (modifyBook) -- see
	// database.LockMetadataState. Taken only when the operation locked
	// something, so a row with no lock rows pays nothing.
	locks, err := rs.pairedFieldLocks(c, plan)
	if err != nil {
		return fmt.Errorf("book %s: not restored, %w", c.BookID, err)
	}
	if len(locks) > 0 {
		unlock := database.LockMetadataState(c.BookID)
		defer unlock()
		if err := rs.checkPairedFieldLock(c, locks); err != nil {
			return fmt.Errorf("book %s: not restored, %w", c.BookID, err)
		}
	}
	// Compare-and-set, the same three-way check series_rename rows get, on the
	// row as read under the book's write stripe: restore only while the field
	// still holds what the operation wrote, so a user edit made since is never
	// overwritten. A field that already holds OldValue (a rescan put
	// library_state back, say) is already restored (undo.ErrAlreadyRestored):
	// nothing is written and the row is marked reverted. Anything else changed
	// since and is refused. The preflight runs the same check. Only this field
	// is written; the rest of the row is whatever the store holds now.
	return rs.modifyBook(c.OperationID, c.BookID, func(book *database.Book) error {
		withLink, perr := undo.CheckSequencePaired(book, c, link)
		if perr != nil {
			return fmt.Errorf("book %s: not restored, %w", c.BookID, perr)
		}
		if withLink && linkReferent != nil {
			return fmt.Errorf("book %s: position not restored, its series link cannot go back: %w", c.BookID, linkReferent)
		}
		if err := undo.CheckBookFieldCurrent(book, c); err != nil {
			if errors.Is(err, undo.ErrAlreadyRestored) {
				return database.ErrSkipBookWrite
			}
			return fmt.Errorf("book %s: not restored, %w", c.BookID, err)
		}
		if withLink {
			// The link goes back in this same write; its own row then finds
			// it already restored.
			if err := undo.RestoreBookField(book, link.FieldName, link.OldValue); err != nil {
				return err
			}
		}
		// Exactly OldValue goes back, typed by the Book field it names; ""
		// clears a pointer field to nil. An unparsable value is an error, not
		// a no-op, so the row is counted Failed instead of being marked
		// reverted.
		return undo.RestoreBookField(book, c.FieldName, c.OldValue)
	})
}

// revertSeriesRename renames the series a series_rename row names back to
// OldValue. CheckRestoreReferent refuses first when the series is gone, has
// been renamed again since, or its old name now belongs to another series, and
// on any store error; nothing is written in those cases. RenameSeriesIf then
// repeats the current-name and name-free checks under the store's series
// name-index lock, which CreateSeries and UpdateSeriesName also hold, so a
// create or rename that lands after the first check is refused, not clobbered.
//
// A series already named OldValue is counted restored with nothing written
// (undo.ErrAlreadyRestored), both when the first check sees it and when a
// concurrent rename-back lands between that check and RenameSeriesIf.
func (rs *RevertService) revertSeriesRename(c *database.OperationChange) error {
	if err := undo.CheckRestoreReferent(rs.db, c); err != nil {
		if errors.Is(err, undo.ErrAlreadyRestored) {
			return nil
		}
		return fmt.Errorf("series rename not reverted, %w", err)
	}
	if err := rs.db.RenameSeriesIf(*c.SeriesID, c.NewValue, c.OldValue); err != nil {
		if errors.Is(err, database.ErrRenameSeriesRenamedSince) {
			if s, gerr := rs.db.GetSeriesByID(*c.SeriesID); gerr == nil && s != nil && s.Name == c.OldValue {
				return nil
			}
		}
		return fmt.Errorf("series rename not reverted, %w", renameRefusal(err))
	}
	return nil
}

// revertSeriesRowDelete recreates a series row an operation deleted after
// emptying it, under the id it had, so the books' series_id rows (older, reverted
// after this one) have a series to go back to. It is idempotent: a row already
// live exactly as snapshotted is counted restored. A name another series took
// since, or an id live as something else, refuses the row and writes nothing.
func (rs *RevertService) revertSeriesRowDelete(c *database.OperationChange) error {
	snap, err := undo.DecodeSeriesRowDelete(c)
	if err != nil {
		return err
	}
	r, ok := database.AsCapability[database.SeriesRestorer](rs.db)
	if !ok {
		return fmt.Errorf("series row not restored: this store cannot restore series %d", snap.ID)
	}
	if err := r.RestoreSeries(snap.ID, snap.Name, snap.AuthorID); err != nil {
		switch {
		case errors.Is(err, database.ErrSeriesNameTaken):
			return &undo.ReferentError{Reason: undo.ReasonSeriesNameTaken, Detail: err.Error()}
		case errors.Is(err, database.ErrSeriesIDInUse):
			return &undo.ReferentError{Reason: undo.ReasonSeriesRenamedSince, Detail: err.Error()}
		}
		return fmt.Errorf("restore series %d: %w", snap.ID, err)
	}
	return nil
}

// revertSeriesCreate removes the series an operation created, by the id the row
// journaled, and only while it is still that series (same name and author), is
// not held, and no book names it. Rows are reverted newest first, so the books
// the operation moved into it are put back before this runs.
//
// The check and the delete are ONE store call (DeleteSeriesIfUnreferenced counts
// the references and deletes under every book write lock): a count here followed
// by a plain delete would let a book be linked into the series between the two
// and be left naming a deleted id. A series that is renamed, held, referenced or
// already gone is somebody else's by now; it is kept, and the row is reported
// kept (seriesKept) instead of passing silently. A series that still holds a
// book this operation's own series_id row moved in, with that row unrestored in
// this run, is not somebody else's: the row is owed (a plain error) until the
// book is back, so the retry removes the series instead of leaving it behind.
// A hold is not treated that way: it is kept now, and the series is left if the
// hold is released later. A store without the conditional delete fails the row
// closed rather than fall back to count-then-delete.
func (rs *RevertService) revertSeriesCreate(c *database.OperationChange, plan *undo.RevertPlan) error {
	snap, err := undo.DecodeSeriesCreate(c)
	if err != nil {
		return err
	}
	deleter, ok := database.AsCapability[database.SeriesUnreferencedDeleter](rs.db)
	if !ok {
		return fmt.Errorf("revert created series %d: this store cannot check and delete a series in one step", snap.ID)
	}
	deleted, err := deleter.DeleteSeriesIfUnreferenced(snap.ID, snap.Name, snap.AuthorID)
	switch {
	case err == nil && deleted:
		return nil
	case err == nil:
		if owed := plan.OwedSeriesLinksInto(snap.ID); len(owed) > 0 {
			// The books still in it are ones THIS operation moved in, whose own
			// rows are not restored yet (a failure or a refusal). The series is
			// not somebody else's: it is owed. Stamping the row reverted as kept
			// would let the retry put those books back and leave this series
			// behind with no row left to remove it. A plain error keeps the row
			// owed until they are back.
			return fmt.Errorf("created series %d (%q) not removed yet: %d of this operation's own book links into it are not restored (first: change %s); retry once they are",
				snap.ID, snap.Name, len(owed), owed[0].ID)
		}
		return &seriesKept{detail: fmt.Sprintf("created series %d (%q) kept: a book still references it", snap.ID, snap.Name)}
	case errors.Is(err, database.ErrSeriesNotFound):
		return &seriesKept{detail: fmt.Sprintf("created series %d (%q) kept: it no longer exists", snap.ID, snap.Name)}
	case errors.Is(err, database.ErrSeriesChanged):
		return &seriesKept{detail: fmt.Sprintf("created series %d (%q) kept: it was renamed or given another author since the operation created it", snap.ID, snap.Name)}
	case errors.Is(err, database.ErrSeriesHeld):
		return &seriesKept{detail: fmt.Sprintf("created series %d (%q) kept: it is held by a repair", snap.ID, snap.Name)}
	}
	return fmt.Errorf("delete created series %d: %w", snap.ID, err)
}

// seriesKept is what revertSeriesCreate returns when it left the series in
// place because it is no longer the operation's to delete. The row counts as
// restored (a retry could only delete somebody else's series);
// RevertOperation counts it in RevertResult.SeriesKept and names it in Kept.
type seriesKept struct{ detail string }

func (k *seriesKept) Error() string { return k.detail }

// renameRefusal turns a RenameSeriesIf refusal into the undo.ReferentError
// carrying the reason the preflight gives for the same state. Any other error
// is returned unchanged.
func renameRefusal(err error) error {
	for _, m := range []struct {
		sentinel error
		reason   string
	}{
		{database.ErrRenameSeriesNotFound, undo.ReasonSeriesDeleted},
		{database.ErrRenameSeriesRenamedSince, undo.ReasonSeriesRenamedSince},
		{database.ErrRenameSeriesNameTaken, undo.ReasonSeriesNameTaken},
	} {
		if errors.Is(err, m.sentinel) {
			return &undo.ReferentError{Reason: m.reason, Detail: err.Error()}
		}
	}
	return err
}

// revertTagWrite writes one tag's pre-organize value back into the book_file
// the organize wrote it to. The row names the file by id (undo.TagWriteField),
// so the file is found at its current path. NotRestorableLabel has already set
// aside rows with no pre-write value and legacy rows that name no file; this
// refuses them again rather than write "", which deletes the tag. A missing
// file or a protected path fails the row.
//
// It is a compare-and-set on the file properties the tag key names
// (metadata.TagProperty), under the per-path write lock: the file must still
// hold what the organize wrote (NewValue). A later write-back or apply that
// changed the tag is kept and the row refused as changed since. A file that
// already holds the pre-organize value is left alone and the row counts as
// restored. A tag that was absent before (undo.TagAbsentValue) is removed. A
// key with no property fails the row: nothing is written for it.
//
// A per-property snapshot row (artist: ARTIST and ALBUMARTIST; narrator:
// NARRATOR and PERFORMER) is compared property by property
// (metadata.PlanSnapshotRestore): each property still holding what the
// organize wrote is put back or removed, one already in its pre-write state
// is left alone, and one changed since is kept and reported
// (partialTagRestore) instead of refusing the whole row. Only when every
// property changed since is the row refused. The plain-value comparison could
// not do this: it read artist only when ARTIST and ALBUMARTIST agreed, so an
// ALBUMARTIST changed by another tool, or an ALBUMARTIST absent before the
// organize on a second revert, refused the row.
//
// Only that property is written, and the writer reads it back. The write used
// to go through the organizer's write map, which dropped "" (so an absent tag
// was never removed, yet the row was marked reverted) and turned one key into
// several properties (reverting artist wrote COMPOSER="", erasing the narrator).
func (rs *RevertService) revertTagWrite(c *database.OperationChange) error {
	tag, fileID, ok := undo.TagWriteFromField(c.FieldName)
	if !ok || c.OldValue == "" {
		return fmt.Errorf("tag_write row %s has no restorable pre-write value", c.ID)
	}
	if rs.ReadTags == nil || rs.WriteTags == nil {
		return fmt.Errorf("tag %s not restored: no tag reader or writer is configured", tag)
	}
	book, err := rs.loadBook(c.BookID)
	if err != nil {
		return err
	}
	bf, err := rs.db.GetBookFileByID(c.BookID, fileID)
	if err != nil || bf == nil {
		return driftRefusal("book_file %s is no longer on book %s (err=%v)", fileID, c.BookID, err)
	}
	if bf.Retired {
		return undo.RetiredRowRefusal(bf)
	}
	// Checked after the book and file, so a row whose book is gone reports
	// that reason; either way nothing is written and the row fails.
	if _, writable := metadata.TagProperty(tag); !writable {
		return fmt.Errorf("tag %s not restored: it maps to no file property the revert can write", tag)
	}
	// A plain pre-write value for a key that now owns several properties was
	// recorded before per-property snapshots, by an organize that wrote artist
	// to ARTIST only and narrator to NARRATOR only. It is compared and written
	// back through that one property, so ALBUMARTIST, COMPOSER and PERFORMER
	// are left as they are.
	if !metadata.IsTagSnapshot(c.OldValue) {
		if legacy, ok := metadata.LegacyTagKey(tag); ok {
			tag = legacy
		}
	}
	target := bf.FilePath
	release := rs.lockPaths(book.FilePath, target)
	defer release()
	if _, statErr := os.Stat(target); statErr != nil {
		return fmt.Errorf("tag %s not restored: %w", tag, statErr)
	}
	if isProtectedPath(target) {
		return fmt.Errorf("tag %s not restored: %s is a protected path", tag, target)
	}

	if metadata.IsTagSnapshot(c.OldValue) {
		return rs.revertTagSnapshot(c, tag, target)
	}

	restore := c.OldValue
	if restore == undo.TagAbsentValue {
		restore = ""
	}
	current, err := rs.ReadTags(target)
	if err != nil {
		return fmt.Errorf("tag %s not restored: the current tags of %s cannot be read: %w", tag, target, err)
	}
	cur, known := current[tag]
	switch {
	case !known:
		return driftRefusal("tag %s of %s cannot be read back, so whether it still holds what the organize wrote is unknown", tag, target)
	case cur == restore:
		// Already the pre-organize value (an absent tag reads ""): nothing to
		// write.
		return nil
	case cur != c.NewValue:
		return driftRefusal("tag %s of %s is %q, not %q as the organize wrote it; the later value is kept", tag, target, cur, c.NewValue)
	}
	if err := rs.WriteTags(target, map[string]any{tag: restore}); err != nil {
		return fmt.Errorf("failed to write tag %s back to %s: %w", tag, target, err)
	}
	return nil
}

// revertTitleRelinkCredits puts back a book's author credits as they were
// before author-strip-merge's title-as-author relink moved them: the junction
// exactly as journaled (order, roles, co-authors) and the primary AuthorID.
//
// Compare-and-set on both: the junction is replaced only while it still
// carries the real author the relink wrote and not the junk row it removed
// (undo.CheckTitleRelinkCreditsCurrent, under the book's author lock via
// ModifyBookAuthors), and the primary only while it names that real author or
// is already the journaled value. Anything else is a later change and fails
// the row as changed-since.
//
// The junk author row itself may have been deleted by the same run; its
// credit is restored regardless (the row id is what the book had), and
// author-id-repair / a re-run of the op handle a credit to a deleted row.
func (rs *RevertService) revertTitleRelinkCredits(c *database.OperationChange) error {
	snap, move, err := undo.DecodeTitleRelinkCredits(c)
	if err != nil {
		return err
	}
	if _, err := rs.loadBook(c.BookID); err != nil {
		return err
	}
	var primary *database.Author
	if snap.AuthorID != nil {
		a, err := rs.db.GetAuthorByID(*snap.AuthorID)
		if err != nil {
			return fmt.Errorf("load journaled primary author %d: %w", *snap.AuthorID, err)
		}
		primary = a
	}

	if _, err := rs.db.ModifyBookAuthors(c.BookID, func(cur []database.BookAuthor) ([]database.BookAuthor, error) {
		if sameCredits(cur, snap.Credits) {
			return nil, database.ErrSkipBookAuthorsWrite // an earlier revert got this far
		}
		if err := undo.CheckTitleRelinkCreditsCurrent(c.BookID, cur, move); err != nil {
			return nil, err
		}

		out := make([]database.BookAuthor, len(snap.Credits))
		copy(out, snap.Credits)
		return out, nil
	}); err != nil && !errors.Is(err, database.ErrSkipBookAuthorsWrite) {
		return err
	}
	return rs.modifyBook(c.OperationID, c.BookID, func(book *database.Book) error {
		switch {
		case sameIntPtr(book.AuthorID, snap.AuthorID):
			return database.ErrSkipBookWrite
		case book.AuthorID == nil || *book.AuthorID != move.IntoAuthorID:
			return driftRefusal("book %s primary author changed since the relink", book.ID)
		}
		book.AuthorID = nil
		book.Author = nil
		if snap.AuthorID != nil {
			id := *snap.AuthorID
			book.AuthorID = &id
			book.Author = primary
		}
		if snap.AuthorKnown {
			book.Author = snap.Author
		}
		return nil
	})
}

// revertJunkAuthorCredits puts back the junction and primary a junk-author
// repair replaced. Both are compare-and-set against EXACTLY what the repair
// wrote (the row journals the post-write junction): a credit fixed by hand, a
// co-author added or the junk row re-added since is a later change, and the
// row is refused with nothing written. The primary is checked BEFORE the
// junction is touched, so a changed primary never leaves a half-reverted
// book; both writes then re-check under their own locks. A book already back
// at the snapshot counts as restored.
func (rs *RevertService) revertJunkAuthorCredits(c *database.OperationChange) error {
	snap, move, err := undo.DecodeJunkAuthorCredits(c)
	if err != nil {
		return err
	}
	return rs.revertCreditsMove(c, snap, move.CreditsAfter, move.PrimaryChanged, move.PrimaryAfter, "junk-author repair")
}

// revertMergeCarryAuthor takes back the author a merge gave its survivor: the
// junction and the primary go back to what the carry replaced, as a
// compare-and-set against exactly what the carry wrote.
//
// A row written by the current carry (move.OneCommit) was one commit of the
// junction and the primary together, so it is reverted the same way, in ONE
// ModifyBookCredits write: the book is at the carry's state (both halves), or at
// the snapshot (nothing to do), and any mix is a later change, refused with
// nothing written. There is no half-applied state to finish.
//
// One case needs care: a survivor whose credit list already was the carry's list
// (the carry then wrote the primary alone, to finish a book an older run cut off,
// or to fill a missing or placeholder primary). Its snapshot list and the
// carry's list are the same, so the list cannot say whether the carry stands: the
// primary decides, and the list must still be that list (an edit to it is a later
// change and refuses) while the primary still stands as the carry wrote it. Once
// the primary is back at the snapshot's value the row is restored whatever the
// list holds (nothing is written: this row never wrote the list).
//
// A row written by the older two-step carry (credits, then the primary) can be
// HALF-APPLIED: junction as the carry wrote it, primary still as it was.
// revertMergeCarryAuthorTwoStep still finishes those, judging each half on its
// own.
//
// A restore that would name an author row that no longer exists (a per-book
// junk author purged since, say) is refused with that reason instead of writing
// a dangling credit: every author the snapshot names that was live when the
// carry wrote must still be live (undo.CheckAuthorLive). One that was already
// dangling at the time is restored as the dangling id it was.
func (rs *RevertService) revertMergeCarryAuthor(c *database.OperationChange) error {
	snap, move, err := undo.DecodeMergeCarryAuthor(c)
	if err != nil {
		return err
	}
	if !move.OneCommit() {
		return rs.revertMergeCarryAuthorTwoStep(c, snap, move)
	}
	const what = "merge author carry"
	if _, err := rs.loadBook(c.BookID); err != nil {
		return err
	}
	if err := rs.checkSnapshotAuthorsLive(snap, move, what); err != nil {
		return err
	}
	var primary *database.Author
	if snap.AuthorID != nil {
		if primary, err = rs.db.GetAuthorByID(*snap.AuthorID); err != nil {
			return fmt.Errorf("load journaled primary author %d: %w", *snap.AuthorID, err)
		}
	}
	m, ok := database.AsCapability[database.BookCreditsModifier](rs.db)
	if !ok {
		return fmt.Errorf("this store cannot write a book's credits and row together (ModifyBookCredits); merge author carry of %s not reverted", c.BookID)
	}
	book, err := recordedModifyBookCredits(rs.db, m, c.OperationID, c.BookID, func(b *database.Book, credits *database.BookCreditsEdit) error {
		primaryDone := false
		if perr := undo.CheckPrimaryAfterWrite(c.BookID, b.AuthorID, snap.AuthorID, move.PrimaryAfter, true, what); perr != nil {
			if !errors.Is(perr, undo.ErrAlreadyRestored) {
				return perr
			}
			primaryDone = true
		}
		if primaryDone && undo.SameJunction(snap.Credits, *move.CreditsAfter) {
			// The survivor's list already was the carry's list, so this row
			// never wrote the list, only the primary, and the primary is
			// already back at the snapshot's value: there is nothing of the
			// carry left to take back and nothing to write, whatever the list
			// holds now. This is what an older two-step row of the same
			// survivor, reverted first in a separate operation (a resumed
			// carry is its own apply run), leaves behind: it took the list
			// back and the primary was never written. Judging the list here
			// would refuse this row on every later run ("credits changed since
			// the merge author carry") although the book is already correct.
			// Accepted side effect: a primary put back by hand followed by an
			// edit to the list also classes as restored, with nothing written
			// and the list edit left alone. A third primary was refused above.
			return database.ErrSkipBookWrite
		}
		// Each half is judged against both states it can be in: the carry's
		// (to be put back) and the snapshot's (nothing of the carry left). A
		// junction at neither is a later edit, refused whatever the primary says.
		atAfter := undo.SameJunction(credits.Authors, *move.CreditsAfter)
		atSnap := undo.SameJunction(credits.Authors, snap.Credits)
		if !atAfter && !atSnap {
			return undo.CheckJunctionIs(c.BookID, credits.Authors, move.CreditsAfter, what)
		}
		junctionDone := atSnap
		if undo.SameJunction(snap.Credits, *move.CreditsAfter) {
			// The survivor's list already was the carry's list (only the
			// primary was written): the junction is at both states at once and
			// says nothing about whether the carry stands, so the primary alone
			// decides. The list must still be that list, which the check above
			// has just required.
			junctionDone = primaryDone
		}
		switch {
		case junctionDone && primaryDone:
			return database.ErrSkipBookWrite
		case junctionDone != primaryDone:
			// The carry wrote both in one commit: one half back and the other
			// not is somebody's later edit, not a state of the carry's.
			return driftRefusal("book %s credits and primary author no longer match the %s", c.BookID, what)
		}
		credits.Authors = append([]database.BookAuthor(nil), snap.Credits...)
		b.AuthorID, b.Author = nil, nil
		if snap.AuthorID != nil {
			id := *snap.AuthorID
			b.AuthorID, b.Author = &id, primary
		}
		if snap.AuthorKnown {
			b.Author = snap.Author
		}
		return nil
	})
	if err != nil {
		return err
	}
	if book == nil {
		return &undo.ReferentError{Reason: undo.ReasonBookMissing, Detail: fmt.Sprintf("book %s no longer exists", c.BookID)}
	}
	return nil
}

// checkSnapshotAuthorsLive refuses unless every author of the snapshot (primary
// and credits) that move says must be live (SnapshotAuthorMustBeLive) is.
func (rs *RevertService) checkSnapshotAuthorsLive(snap undo.TitleRelinkCreditsSnapshot, move undo.MergeCarryAuthorMove, what string) error {
	checked := map[int]bool{}
	live := func(id int) error {
		if checked[id] || !move.SnapshotAuthorMustBeLive(id) {
			return nil
		}
		checked[id] = true
		return undo.CheckAuthorLive(rs.db.GetAuthorByID, id, what)
	}
	if snap.AuthorID != nil {
		if err := live(*snap.AuthorID); err != nil {
			return err
		}
	}
	for _, cr := range snap.Credits {
		if err := live(cr.AuthorID); err != nil {
			return err
		}
	}
	return nil
}

// revertMergeCarryAuthorTwoStep reverts a merge_carry_author row written by the
// older two-step carry: the junction (journaled with the row, inside the author
// lock) and then the primary, so a run cut off or refused between them left the
// book HALF-APPLIED. The generic credit-move revert (revertCreditsMove) refuses
// that state as a hand edit; this one finishes it, because each half is judged
// on its own. Each of the junction and the primary must be at EITHER the
// snapshot's value (nothing of the carry left there) OR exactly what the carry
// wrote (to be put back); anything else is a later change and the row is
// refused with nothing written, both halves checked before the first write.
// Each write then re-checks under its own lock. A book with both halves back at
// the snapshot counts as restored.
func (rs *RevertService) revertMergeCarryAuthorTwoStep(c *database.OperationChange, snap undo.TitleRelinkCreditsSnapshot, move undo.MergeCarryAuthorMove) error {
	const what = "merge author carry"
	book, err := rs.loadBook(c.BookID)
	if err != nil {
		return err
	}
	reader, ok := database.AsCapability[interface {
		GetBookAuthors(bookID string) ([]database.BookAuthor, error)
	}](rs.db)
	if !ok {
		return fmt.Errorf("this store cannot read a book's credits (book %s)", c.BookID)
	}
	cur, err := reader.GetBookAuthors(c.BookID)
	if err != nil {
		return fmt.Errorf("read credits of book %s: %w", c.BookID, err)
	}
	junctionDone := undo.SameJunction(cur, snap.Credits)
	if !junctionDone {
		if err := undo.CheckJunctionIs(c.BookID, cur, move.CreditsAfter, what); err != nil {
			return err
		}
	}
	primaryDone := false
	if perr := undo.CheckPrimaryAfterWrite(c.BookID, book.AuthorID, snap.AuthorID, move.PrimaryAfter, true, what); perr != nil {
		if !errors.Is(perr, undo.ErrAlreadyRestored) {
			return perr
		}
		primaryDone = true
	}
	if junctionDone && primaryDone {
		return nil
	}
	if err := rs.checkSnapshotAuthorsLive(snap, move, what); err != nil {
		return err
	}
	if !junctionDone {
		if _, err := rs.db.ModifyBookAuthors(c.BookID, func(cur []database.BookAuthor) ([]database.BookAuthor, error) {
			if undo.SameJunction(cur, snap.Credits) {
				return nil, database.ErrSkipBookAuthorsWrite
			}
			if err := undo.CheckJunctionIs(c.BookID, cur, move.CreditsAfter, what); err != nil {
				return nil, err
			}
			out := make([]database.BookAuthor, len(snap.Credits))
			copy(out, snap.Credits)
			return out, nil
		}); err != nil && !errors.Is(err, database.ErrSkipBookAuthorsWrite) {
			return err
		}
	}
	if primaryDone {
		return nil
	}
	var primary *database.Author
	if snap.AuthorID != nil {
		if primary, err = rs.db.GetAuthorByID(*snap.AuthorID); err != nil {
			return fmt.Errorf("load journaled primary author %d: %w", *snap.AuthorID, err)
		}
	}
	return rs.modifyBook(c.OperationID, c.BookID, func(book *database.Book) error {
		if perr := undo.CheckPrimaryAfterWrite(c.BookID, book.AuthorID, snap.AuthorID, move.PrimaryAfter, true, what); perr != nil {
			if errors.Is(perr, undo.ErrAlreadyRestored) {
				return database.ErrSkipBookWrite
			}
			return perr
		}
		book.AuthorID, book.Author = nil, nil
		if snap.AuthorID != nil {
			id := *snap.AuthorID
			book.AuthorID, book.Author = &id, primary
		}
		return nil
	})
}

// revertNarratorStore is what the revert of a merge's narrator carry needs
// beyond the book row and its credit lists (ModifyBookCredits): the name of each
// narrator in the junction.
type revertNarratorStore interface {
	GetNarratorByID(id int) (*database.Narrator, error)
}

// revertMergeCarryNarrator takes back the narrator a merge gave its survivor:
// the narrator column and the book_narrators junction. Putting the column back
// alone (what a metadata_update row does) leaves the carried cast in the
// junction, which ABS prefers over the column.
//
// The carry wrote both in one commit, so the revert is one commit too: a single
// ModifyBookCredits write (the book's write stripe and both credit stripes)
// that judges both halves under the stripes, before it writes either, and then
// writes both. Nothing is checked on an earlier read, so a narrator credited
// since is never wiped, and there is no state with one half back and the other
// not.
//
// Each half is at the snapshot's value (nothing of the carry left there) or at
// what the carry wrote (to be put back); any other value is a later change,
// refused with nothing written. The column is the snapshot's or the carry's
// text. The junction holds the snapshot's rows already, or the rows the carry
// wrote. A row journaled with the junction it wrote (move.NarratorsAfter) is
// compared row for row; a row written by the older carry, which let the store
// derive the junction after the column write, accepts the snapshot's own rows
// plus the people the carried credit names (compared by util.FoldKey, as the
// store's sync resolves them). Those older rows revert here too, one commit
// instead of the two writes they were made with.
//
// Each half is judged and restored on its own merits: a column already back at
// the snapshot (reverted by hand, or by a metadata_update row) does not make the
// carried junction a no-op, it is exactly what is left to take back. A book with
// both halves back counts as restored.
func (rs *RevertService) revertMergeCarryNarrator(c *database.OperationChange) error {
	before, move, err := undo.DecodeMergeCarryNarrator(c)
	if err != nil {
		return err
	}
	const what = "merge narrator carry"
	if _, err := rs.loadBook(c.BookID); err != nil {
		return err
	}
	ns, ok := database.AsCapability[revertNarratorStore](rs.db)
	if !ok {
		return fmt.Errorf("this store cannot read narrators (book %s)", c.BookID)
	}
	m, ok := database.AsCapability[database.BookCreditsModifier](rs.db)
	if !ok {
		return fmt.Errorf("this store cannot write a book's credits and row together (ModifyBookCredits); merge narrator carry of %s not reverted", c.BookID)
	}
	beforeCol, carried := strings.TrimSpace(before.Narrator), strings.TrimSpace(move.Narrator)
	book, err := recordedModifyBookCredits(rs.db, m, c.OperationID, c.BookID, func(b *database.Book, credits *database.BookCreditsEdit) error {
		curCol := ""
		if b.Narrator != nil {
			curCol = strings.TrimSpace(*b.Narrator)
		}
		if curCol != beforeCol && curCol != carried {
			return driftRefusal("book %s narrator changed since the %s", c.BookID, what)
		}
		columnDone := curCol == beforeCol
		junctionDone := sameNarratorRows(credits.Narrators, *before.Narrators)
		if !junctionDone {
			if err := checkCarriedNarrators(ns, c.BookID, credits.Narrators, before, move, what); err != nil {
				return err
			}
		}
		if columnDone && junctionDone {
			return database.ErrSkipBookWrite
		}
		if !junctionDone {
			rows := make([]database.BookNarrator, len(*before.Narrators))
			copy(rows, *before.Narrators)
			for i := range rows {
				rows[i].BookID = c.BookID
			}
			credits.Narrators = rows
		}
		if !columnDone {
			b.Narrator = nil
			if beforeCol != "" {
				v := before.Narrator
				b.Narrator = &v
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if book == nil {
		return &undo.ReferentError{Reason: undo.ReasonBookMissing, Detail: fmt.Sprintf("book %s no longer exists", c.BookID)}
	}
	return nil
}

// checkCarriedNarrators refuses (a drift refusal) unless cur, a junction that is
// not the snapshot's, is what the narrator carry left: exactly the rows it wrote
// when the row journals them, else the snapshot's own rows plus the people the
// carried credit names.
func checkCarriedNarrators(ns revertNarratorStore, bookID string, cur []database.BookNarrator,
	before undo.MergeCarryNarratorBefore, move undo.MergeCarryNarratorMove, what string) error {
	if move.NarratorsAfter != nil {
		if !sameNarratorRows(cur, *move.NarratorsAfter) {
			return driftRefusal("book %s narrators changed since the %s", bookID, what)
		}
		return nil
	}
	named := map[string]bool{}
	people, _ := util.CleanNarratorCredit(strings.TrimSpace(move.Narrator), nil)
	for _, p := range people {
		named[util.FoldKey(p)] = true
	}
	kept := map[int]bool{}
	for _, bn := range *before.Narrators {
		kept[bn.NarratorID] = true
	}
	for _, bn := range cur {
		if kept[bn.NarratorID] {
			continue
		}
		n, err := ns.GetNarratorByID(bn.NarratorID)
		if err != nil {
			return fmt.Errorf("read narrator %d: %w", bn.NarratorID, err)
		}
		if n == nil || !named[util.FoldKey(n.Name)] {
			return driftRefusal("book %s narrators changed since the %s", bookID, what)
		}
	}
	return nil
}

// sameNarratorRows reports whether two junctions credit the same narrators in
// the same order.
func sameNarratorRows(a, b []database.BookNarrator) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].NarratorID != b[i].NarratorID {
			return false
		}
	}
	return true
}

// revertCreditsBackfill puts back the credit lists and the four flat
// author/narrator fields maintenance.credits-backfill replaced, in ONE
// ModifyBookCredits write: the row and both lists commit together, so a
// half-reverted book cannot be left. Compare-and-set on the whole state
// (undo.CheckCreditsBackfillCurrent), checked under the book and both credit
// stripes: the pre-image goes back only while the book still holds exactly
// what the backfill wrote; a book already back at the pre-image counts as
// restored; any other state (a credit added, an author changed, the narrator
// edited since) is refused with nothing written. Narrator records the backfill
// created stay (another book may credit them since); the empty ones are
// maintenance.purge-empty-narrators' to remove.
//
// The pre-image goes back through undo.CreditsBackfillState.Restored: rows in
// stored order, positions renumbered before the store sees them, so a
// pre-image whose positions were all 0 comes back with the same first stored
// row the organizer filed the book under, not the AuthorID-first order the
// backfill's own write used (see undo.ChangeTypeCreditsBackfill, Positions).
func (rs *RevertService) revertCreditsBackfill(c *database.OperationChange) error {
	before, write, err := undo.DecodeCreditsBackfill(c)
	if err != nil {
		return err
	}
	if _, err := rs.loadBook(c.BookID); err != nil {
		return err
	}
	m, ok := database.AsCapability[database.BookCreditsModifier](rs.db)
	if !ok {
		return fmt.Errorf("this store cannot write a book's credits and row together (ModifyBookCredits); credits backfill of %s not reverted", c.BookID)
	}
	book, _, err := m.ModifyBookCredits(c.BookID, func(b *database.Book, credits *database.BookCreditsEdit) error {
		cur := undo.CreditsBackfillStateOf(b, credits.Authors, credits.Narrators)
		if cerr := undo.CheckCreditsBackfillCurrent(c.BookID, cur, before, write.After); cerr != nil {
			if errors.Is(cerr, undo.ErrAlreadyRestored) {
				return database.ErrSkipBookWrite
			}
			return cerr
		}
		// Restored, not before as stored: the store breaks position ties with
		// AuthorID, which would change the organizer's filing author (see
		// undo.ChangeTypeCreditsBackfill, Positions).
		restored := before.Restored()
		credits.Authors = append([]database.BookAuthor(nil), restored.Authors...)
		credits.Narrators = append([]database.BookNarrator(nil), restored.Narrators...)
		before.ApplyFlatFields(b)
		return nil
	})
	if err != nil {
		return err
	}
	if book == nil {
		return &undo.ReferentError{Reason: undo.ReasonBookMissing, Detail: fmt.Sprintf("book %s no longer exists", c.BookID)}
	}
	return nil
}

// revertCreditsMove puts back the junction and primary a journaled credit move
// replaced (the junk-author repair, an author merge, an author reclassify). Both
// are compare-and-set against EXACTLY what the move wrote (after, primaryAfter):
// a credit fixed by hand, a co-author added or a removed author re-added since is
// a later change, and the row is refused with nothing written. The primary is
// checked BEFORE the junction is touched, so a changed primary never leaves a
// half-reverted book; both writes then re-check under their own locks. A book
// already back at the snapshot counts as restored. what names the writer in a
// refusal.
func (rs *RevertService) revertCreditsMove(c *database.OperationChange, snap undo.TitleRelinkCreditsSnapshot,
	after *[]database.BookAuthor, primaryChanged bool, primaryAfter *int, what string) error {
	book, err := rs.loadBook(c.BookID)
	if err != nil {
		return err
	}
	var primary *database.Author
	if snap.AuthorID != nil {
		a, err := rs.db.GetAuthorByID(*snap.AuthorID)
		if err != nil {
			return fmt.Errorf("load journaled primary author %d: %w", *snap.AuthorID, err)
		}
		primary = a
	}
	primaryDone := false
	if perr := undo.CheckPrimaryAfterWrite(c.BookID, book.AuthorID, snap.AuthorID, primaryAfter, primaryChanged, what); perr != nil {
		if !errors.Is(perr, undo.ErrAlreadyRestored) {
			return perr
		}
		primaryDone = true
	}
	// The junction: exactly the move's (or already the snapshot's), under
	// the author lock. A primary already back with the junction still the
	// move's is a hand edit, not the revert's to finish.
	creditsBack := false
	if _, err := rs.db.ModifyBookAuthors(c.BookID, func(cur []database.BookAuthor) ([]database.BookAuthor, error) {
		if undo.SameJunction(cur, snap.Credits) {
			return nil, database.ErrSkipBookAuthorsWrite
		}
		if err := undo.CheckJunctionIs(c.BookID, cur, after, what); err != nil {
			return nil, err
		}
		if primaryDone {
			return nil, driftRefusal("book %s primary author changed since the %s", c.BookID, what)
		}
		creditsBack = true
		out := make([]database.BookAuthor, len(snap.Credits))
		copy(out, snap.Credits)
		return out, nil
	}); err != nil && !errors.Is(err, database.ErrSkipBookAuthorsWrite) {
		return err
	}
	if !primaryChanged || primaryDone {
		if !creditsBack {
			return nil
		}
		return rs.modifyBook(c.OperationID, c.BookID, func(book *database.Book) error {
			was := *book
			database.MarkTagChanges(&was, book, true)
			return nil
		})
	}
	return rs.modifyBook(c.OperationID, c.BookID, func(book *database.Book) error {
		if perr := undo.CheckPrimaryAfterWrite(c.BookID, book.AuthorID, snap.AuthorID, primaryAfter, primaryChanged, what); perr != nil {
			if errors.Is(perr, undo.ErrAlreadyRestored) {
				return database.ErrSkipBookWrite
			}
			return perr
		}
		book.AuthorID = nil
		book.Author = nil
		if snap.AuthorID != nil {
			id := *snap.AuthorID
			book.AuthorID = &id
			book.Author = primary
		}
		if snap.AuthorKnown {
			book.Author = snap.Author
		}
		return nil
	})
}

// revertAuthorRename renames an author back to the name an in-place rename
// replaced, only while it is live under its own id, still carries exactly the
// name the rename wrote, and no other live author holds the name it goes back
// to (undo.CheckAuthorRename). The check runs inside the store's rename, under
// the author-name lock (database.AuthorCheckedRenamer), so nothing can take
// the name or rename the row between the check and the write. A store without
// that capability refuses: an unguarded rename could take another author's
// name entry over.
func (rs *RevertService) revertAuthorRename(c *database.OperationChange) error {
	id, from, to, err := undo.DecodeAuthorRename(c)
	if err != nil {
		return err
	}
	r, ok := database.AsCapability[database.AuthorCheckedRenamer](rs.db)
	if !ok {
		return fmt.Errorf("this store cannot rename author %d back under a name check", id)
	}
	var checkErr error
	err = r.RenameAuthorChecked(id, from, func(cur *database.Author, nameHolder int) error {
		checkErr = undo.CheckAuthorRename(cur, nameHolder, id, from, to)
		return checkErr
	})
	switch {
	case err == nil:
		return nil
	case checkErr != nil:
		// The check's own answer (a refusal, or ErrAlreadyRestored), as-is.
		return checkErr
	}
	return fmt.Errorf("rename author %d back to %q: %w", id, from, err)
}

// revertAuthorIDRepoint puts back the primary AuthorID author-id-repair
// replaced (an id naming no author) and the Author object the book carried
// with it, under the book's write lock and only while the book still carries
// exactly the id the repair wrote. The Author goes back exactly as journaled,
// nil included: ModifyBook writes a nil Author as nil, so the book does not
// keep displaying the successor the repair had named.
func (rs *RevertService) revertAuthorIDRepoint(c *database.OperationChange) error {
	old, to, err := undo.DecodeAuthorIDRepoint(c)
	if err != nil {
		return err
	}
	if _, err := rs.loadBook(c.BookID); err != nil {
		return err
	}
	return rs.modifyBook(c.OperationID, c.BookID, func(book *database.Book) error {
		if err := undo.CheckAuthorIDRepoint(c.BookID, book.AuthorID, old.AuthorID, to); err != nil {
			if errors.Is(err, undo.ErrAlreadyRestored) {
				return database.ErrSkipBookWrite
			}
			return err
		}
		id := old.AuthorID
		book.AuthorID = &id
		book.Author = old.Author
		return nil
	})
}

// revertAuthorMergeCredits puts one book's credit back on the author a merge
// folded away: the junction and primary as they were, only while the book still
// holds exactly what the merge wrote. The merged-away author must be live again
// (its author_merge_delete row, newer, is reverted first): a credit restored to a
// row that does not exist would dangle, so a refused author refuses its credits.
func (rs *RevertService) revertAuthorMergeCredits(c *database.OperationChange) error {
	snap, move, err := undo.DecodeAuthorMergeCredits(c)
	if err != nil {
		return err
	}
	if err := undo.CheckAuthorLive(rs.db.GetAuthorByID, move.FromAuthorID, "author merge"); err != nil {
		return err
	}
	if !move.PrimaryChanged {
		// A ghost book (a credit row whose book row is gone; author-id-repair
		// moves its credit) has no primary to restore and no book to load: put
		// the junction back alone, compare-and-set as revertCreditsMove does.
		book, err := rs.db.GetBookByID(c.BookID)
		if err != nil {
			return fmt.Errorf("look up book %s: %w", c.BookID, err)
		}
		if book == nil {
			return rs.revertGhostJunction(c, snap, move.CreditsAfter, "author merge")
		}
	}
	return rs.revertCreditsMove(c, snap, move.CreditsAfter, move.PrimaryChanged, move.PrimaryAfter, "author merge")
}

// revertGhostJunction puts back the junction of a book with no book row: the
// stored credits must be exactly after (or already the snapshot's).
func (rs *RevertService) revertGhostJunction(c *database.OperationChange, snap undo.TitleRelinkCreditsSnapshot,
	after *[]database.BookAuthor, what string) error {
	if _, err := rs.db.ModifyBookAuthors(c.BookID, func(cur []database.BookAuthor) ([]database.BookAuthor, error) {
		if undo.SameJunction(cur, snap.Credits) {
			return nil, database.ErrSkipBookAuthorsWrite
		}
		if err := undo.CheckJunctionIs(c.BookID, cur, after, what); err != nil {
			return nil, err
		}
		out := make([]database.BookAuthor, len(snap.Credits))
		copy(out, snap.Credits)
		return out, nil
	}); err != nil && !errors.Is(err, database.ErrSkipBookAuthorsWrite) {
		return err
	}
	return nil
}

// revertAuthorReclassifyCredits puts one book's author credit back and drops the
// narrator link the reclassify added (only a link THIS write added, and only
// the entry for that narrator: other narrators are untouched).
func (rs *RevertService) revertAuthorReclassifyCredits(c *database.OperationChange) error {
	snap, move, err := undo.DecodeAuthorReclassifyCredits(c)
	if err != nil {
		return err
	}
	if err := undo.CheckAuthorLive(rs.db.GetAuthorByID, move.FromAuthorID, "author reclassify"); err != nil {
		return err
	}
	if err := rs.revertCreditsMove(c, snap, move.CreditsAfter, move.PrimaryChanged, move.PrimaryAfter, "author reclassify"); err != nil {
		return err
	}
	if !move.NarratorAdded {
		return nil
	}
	ns, ok := database.AsCapability[revertAuthorRestoreStore](rs.db)
	if !ok {
		return fmt.Errorf("this store cannot edit a book's narrators (book %s)", c.BookID)
	}
	narrators, err := ns.GetBookNarrators(c.BookID)
	if err != nil {
		return fmt.Errorf("read narrators of book %s: %w", c.BookID, err)
	}
	var kept []database.BookNarrator
	for _, bn := range narrators {
		if bn.NarratorID != move.NarratorID {
			kept = append(kept, bn)
		}
	}
	if len(kept) == len(narrators) {
		return nil // already removed
	}
	for i := range kept {
		kept[i].Position = i
	}
	if err := ns.SetBookNarrators(c.BookID, kept); err != nil {
		return fmt.Errorf("remove narrator %d from book %s: %w", move.NarratorID, c.BookID, err)
	}
	return nil
}

// revertAuthorMergeDelete brings a merged-away author back under its own id and
// name, moves back the aliases the merge moved onto the keep author, points back
// the redirects that led to it, and drops the redirect the merge left. The credits
// are the older-in-the-journal, newer-in-the-revert rows that follow. It is
// refused when another author took the name entry it held
// (database.AuthorNameIndexOnRestore); a live author of the id already counts as
// restored, and what follows the row still runs.
func (rs *RevertService) revertAuthorMergeDelete(c *database.OperationChange) error {
	snap, v, err := undo.DecodeAuthorMergeDelete(c)
	if err != nil {
		return err
	}
	return rs.restoreAuthor(snap, v.IntoAuthorID)
}

// revertAuthorReclassifyDelete is revertAuthorMergeDelete for a reclassified
// author. The narrator row the reclassify created or reused is left in place:
// it may name other books by now, and an empty one is the purge job's.
func (rs *RevertService) revertAuthorReclassifyDelete(c *database.OperationChange) error {
	snap, _, err := undo.DecodeAuthorReclassifyDelete(c)
	if err != nil {
		return err
	}
	return rs.restoreAuthor(snap, 0)
}

// restoreAuthor recreates the author snap names, with everything its delete row
// lists, through database.AuthorRestorer (one batch). mergedInto is the author a
// merge folded it into (0 for a reclassify).
//
// A merge MOVED the aliases onto mergedInto (database.MergeDeleteAuthor) and the
// restore moves exactly those rows back; a reclassify's delete dropped them, and
// they are recreated by name here. The tail runs on a row already live too, so a
// revert that stopped part way is finished by a retry, and an alias that does not
// come back fails the row (it stays unreverted, and the result names it) instead
// of counting restored.
func (rs *RevertService) restoreAuthor(snap undo.AuthorSnapshot, mergedInto int) error {
	restorer, ok := database.AsCapability[database.AuthorRestorer](rs.db)
	if !ok {
		return fmt.Errorf("this store cannot recreate a deleted author (author %d)", snap.ID)
	}
	aliasStore, ok := database.AsCapability[revertAuthorRestoreStore](rs.db)
	if !ok {
		return fmt.Errorf("this store cannot restore an author's aliases (author %d)", snap.ID)
	}
	opts := database.AuthorRestoreOptions{
		MergedInto:        mergedInto,
		OwnedNameIndex:    !snap.SharedNameIndex,
		InboundTombstones: snap.InboundTombstones,
		DropTombstone:     mergedInto > 0,
	}
	if mergedInto > 0 {
		opts.AliasIDs = snap.AliasIDs()
	}
	res, err := restorer.RestoreAuthor(snap.ID, snap.Name, opts)
	if errors.Is(err, database.ErrAuthorNameTaken) {
		return driftRefusal("author %d %q cannot be restored: %v", snap.ID, snap.Name, err)
	}
	if err != nil {
		return fmt.Errorf("restore author %d: %w", snap.ID, err)
	}

	// Aliases to recreate by name: a reclassify's (all of them), and a merge's
	// that were deleted since. One the author already carries is not recreated.
	byID := map[int]undo.AuthorAliasSnapshot{}
	for _, al := range snap.Aliases {
		byID[al.ID] = al
	}
	var recreate []undo.AuthorAliasSnapshot
	var problems []string
	if mergedInto > 0 {
		for _, nb := range res.AliasesNotBack {
			al := byID[nb.AliasID]
			if nb.HeldBy != 0 {
				problems = append(problems, fmt.Sprintf("alias %q is on author %d now", al.Name, nb.HeldBy))
				continue
			}
			recreate = append(recreate, al)
		}
	} else {
		recreate = snap.Aliases
	}
	if len(recreate) > 0 {
		have, gerr := aliasStore.GetAuthorAliases(snap.ID)
		if gerr != nil {
			return fmt.Errorf("author %d restored, but its aliases could not be read to put them back: %w", snap.ID, gerr)
		}
		carried := map[string]bool{}
		for _, h := range have {
			carried[h.AliasName] = true
		}
		for _, al := range recreate {
			if carried[al.Name] {
				continue
			}
			if _, aerr := aliasStore.CreateAuthorAlias(snap.ID, al.Name, al.Type); aerr != nil {
				problems = append(problems, fmt.Sprintf("alias %q: %v", al.Name, aerr))
			}
		}
	}
	if len(problems) > 0 {
		// The row fails (a retry finishes it), but the author is live, so its
		// credits still go back (undo.RevertPlan.Record).
		return &undo.AuthorPartlyRestoredError{AuthorID: snap.ID, Problems: problems}
	}
	if !res.Restored {
		return undo.ErrAlreadyRestored
	}
	return nil
}

// revertJunkAuthorCreate removes the author row a junk-author repair created,
// by the ID the row journaled -- never another row of the same name -- and
// only while nothing credits it and it still has the name it was created
// with (a renamed row is someone's since). Rows are reverted newest first, so
// the credit rows that used it are put back before this runs.
func (rs *RevertService) revertJunkAuthorCreate(c *database.OperationChange) error {
	v, err := undo.DecodeJunkAuthorCreate(c)
	if err != nil {
		return err
	}
	a, err := rs.db.GetAuthorByID(v.AuthorID)
	if err != nil {
		return fmt.Errorf("look up created author %d: %w", v.AuthorID, err)
	}
	if a == nil || a.ID != v.AuthorID {
		return nil // already gone (or merged away)
	}
	if a.Name != v.Name {
		revertLog.Info("revert kept author %d: renamed since the repair created it", a.ID)
		return nil
	}
	books, err := rs.db.GetBooksByAuthorIDForRelinkCore(a.ID)
	if err != nil {
		return fmt.Errorf("read credits of created author %d: %w", a.ID, err)
	}
	if len(books) > 0 {
		revertLog.Info("revert kept author %d %q: still credited on %d books", a.ID, logger.SanitizeLogValue(a.Name), len(books))
		return nil
	}
	if err := rs.db.DeleteAuthor(a.ID); err != nil {
		return fmt.Errorf("delete created author %d: %w", a.ID, err)
	}
	return nil
}

// revertRepairBookCreate soft-deletes a book a Repairs fixer created
// (undo.ChangeTypeRepairBookCreate), only while it is still only what the
// operation made (undo.CheckRepairBookCreate). Its rows stay. The
// single-owner book_file_path index then still names the hidden book's rows
// (last writer wins), so each path is handed back to a live book's row there
// by re-writing that row. The re-index runs on every path out, the
// already-hidden one included (a book hidden by an earlier revert that was
// cut off before its re-index, or by an apply cut off before its un-hide),
// and it is idempotent; a store that cannot list a path's rows refuses
// before anything is written.
func (rs *RevertService) revertRepairBookCreate(c *database.OperationChange) error {
	st, ok := rs.db.(undo.RepairBookCreateStore)
	if !ok {
		return fmt.Errorf("revert repair_book_create %s: this store cannot check the created book", c.ID)
	}
	atPath, ok := rs.db.(bookFilesAtPathReader)
	if !ok {
		return fmt.Errorf("revert repair_book_create %s: this store cannot list a path's rows", c.ID)
	}
	defer rs.lockMerge()()
	if err := undo.CheckRepairBookCreate(st, c); err != nil {
		if errors.Is(err, undo.ErrAlreadyRestored) {
			return rs.repointPathIndexAwayFrom(atPath, c.BookID)
		}
		return err
	}
	err := rs.modifyBook(c.OperationID, c.BookID, func(book *database.Book) error {
		if book.IsSoftDeleted() {
			return database.ErrSkipBookWrite
		}
		t := true
		now := time.Now().UTC()
		book.MarkedForDeletion = &t
		book.MarkedForDeletionAt = &now
		return nil
	})
	// A book gone by now has nothing left to retire; the path index is still
	// moved off it, as before modifyBook recorded history here.
	var gone *undo.ReferentError
	if errors.As(err, &gone) && gone.Reason == undo.ReasonBookMissing {
		err = nil
	}
	if err != nil && !errors.Is(err, database.ErrSkipBookWrite) {
		return err
	}
	return rs.repointPathIndexAwayFrom(atPath, c.BookID)
}

// bookFilesAtPathReader is the multi-valued path read the re-index needs.
type bookFilesAtPathReader interface {
	BookFilesAtPath(path string) ([]database.BookFile, error)
}

// repointPathIndexAwayFrom re-writes, for each row of the hidden book
// bookID, a live book's row at the same path, so GetBookFileByPath names the
// live row again. A path no live book holds keeps the hidden row. A book
// still live is left alone (nothing hidden to re-index away from); a book
// that is gone still has its rows re-indexed away from.
func (rs *RevertService) repointPathIndexAwayFrom(atPath bookFilesAtPathReader, bookID string) error {
	hidden, err := rs.db.GetBookByID(bookID)
	if err != nil {
		return fmt.Errorf("read hidden book %s: %w", bookID, err)
	}
	if hidden != nil && !hidden.IsSoftDeleted() {
		return nil
	}
	// Live rows only. A retired row CAN hold a path key (when no live row
	// carries that path RetireBookFiles leaves the key with the retired row, so
	// restore lookups still find it), but it holds one only while no live row
	// wants it: a live row always wins the key, on retire and on any later
	// write of a retired row (the single-owner index rule,
	// database/retired_book_files.go). So the rows to re-index away from the
	// hidden book are its live ones; a key a retired row holds has no live
	// claimant to hand it to.
	rows, err := rs.db.GetBookFiles(bookID)
	if err != nil {
		return fmt.Errorf("rows of hidden book %s: %w", bookID, err)
	}
	for _, r := range rows {
		others, err := atPath.BookFilesAtPath(r.FilePath)
		if err != nil {
			return fmt.Errorf("rows at %s: %w", r.FilePath, err)
		}
		// Every live candidate gone or moved off the path leaves no live book
		// holding it, the "keeps the hidden row" case above: not an error.
		for i := range others {
			o := others[i]
			// A retired row (a version held by another book) is not a live
			// candidate: the key is never handed to it.
			if o.BookID == bookID || o.Retired {
				continue
			}
			b, err := rs.db.GetBookByID(o.BookID)
			if err != nil {
				return fmt.Errorf("read %s: %w", o.BookID, err)
			}
			if b == nil || b.IsSoftDeleted() {
				continue
			}
			// A no-op ModifyBookFile re-reads the row under its stripe and
			// re-writes it as stored, indexes included: the key moves to it
			// without overwriting a concurrent writer's update with the
			// snapshot BookFilesAtPath returned. A row that is gone (nil) or
			// that a writer outside the merge lock moved off the path is
			// skipped for the next live candidate.
			want := r.FilePath
			got, err := rs.db.ModifyBookFile(o.BookID, o.ID, func(bf *database.BookFile) error {
				if bf.FilePath != want {
					return errRepointRowMoved
				}
				return nil
			})
			if errors.Is(err, errRepointRowMoved) || (err == nil && got == nil) {
				continue
			}
			if err != nil {
				return fmt.Errorf("re-index %s at %s: %w", o.ID, r.FilePath, err)
			}
			break
		}
	}
	return nil
}

// errRepointRowMoved: a candidate row no longer names the path being
// re-indexed.
var errRepointRowMoved = errors.New("row moved off the path")

// revertTitleRelinkAuthorCreate removes an author row the relink created,
// only when nothing credits it any more. Rows are reverted newest first, so
// the credit rows the relink wrote for this author are put back before this
// runs; an author still credited (a later link, or a book whose credit revert
// was refused) is KEPT, and the row counts restored because there is nothing
// safe left to undo. The row carries the name, not the id (the id did not
// exist when it was journaled), so the author is found by name.
func (rs *RevertService) revertTitleRelinkAuthorCreate(c *database.OperationChange) error {
	a, err := rs.db.GetAuthorByName(c.NewValue)
	if err != nil {
		return fmt.Errorf("look up created author %q: %w", c.NewValue, err)
	}
	if a == nil || a.ID <= 0 {
		return nil // already gone
	}
	books, err := rs.db.GetBooksByAuthorIDForRelinkCore(a.ID)
	if err != nil {
		return fmt.Errorf("read credits of created author %d: %w", a.ID, err)
	}
	if len(books) > 0 {
		revertLog.Info("revert kept author %d %q: still credited on %d books", a.ID, logger.SanitizeLogValue(a.Name), len(books))
		return nil
	}
	if err := rs.db.DeleteAuthor(a.ID); err != nil {
		return fmt.Errorf("delete created author %d: %w", a.ID, err)
	}
	return nil
}

func sameCredits(a, b []database.BookAuthor) bool {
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

func sameIntPtr(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// revertNarratorMergeDelete brings back a narrator the narrator merge deleted,
// under its old id and name (store.NarratorRestorer), so the book rows reverted
// after it point at a narrator that exists. Already back counts as restored.
func (rs *RevertService) revertNarratorMergeDelete(c *database.OperationChange) error {
	n, _, err := undo.DecodeNarratorMergeDelete(c)
	if err != nil {
		return err
	}
	r, ok := database.AsCapability[database.NarratorRestorer](rs.db)
	if !ok {
		return fmt.Errorf("this store cannot restore narrators (narrator %d)", n.ID)
	}
	if err := r.RestoreNarrator(n); err != nil {
		if errors.Is(err, database.ErrNarratorNameTaken) || errors.Is(err, database.ErrNarratorIDTaken) {
			return &undo.ReferentError{Reason: undo.ReasonChangedSince, Detail: err.Error()}
		}
		return err
	}
	return nil
}

// revertNarratorMergeCredits puts one book's narrator column and book_narrators
// list back as they were before the narrator merge, in one ModifyBookCredits
// commit. Each half must still be what the merge wrote, or already back; any
// other value is a later change and the row is refused with nothing written.
// Every narrator the restored list names must exist (its delete row, newer,
// reverts first), or the row is refused rather than left pointing at nothing.
func (rs *RevertService) revertNarratorMergeCredits(c *database.OperationChange) error {
	before, after, err := undo.DecodeNarratorMergeCredits(c)
	if err != nil {
		return err
	}
	const what = "narrator merge"
	if _, err := rs.loadBook(c.BookID); err != nil {
		return err
	}
	ns, ok := database.AsCapability[revertNarratorStore](rs.db)
	if !ok {
		return fmt.Errorf("this store cannot read narrators (book %s)", c.BookID)
	}
	for _, bn := range *before.Narrators {
		n, nerr := ns.GetNarratorByID(bn.NarratorID)
		if nerr != nil {
			return fmt.Errorf("read narrator %d: %w", bn.NarratorID, nerr)
		}
		if n == nil {
			return &undo.ReferentError{Reason: undo.ReasonDependentNotReverted,
				Detail: fmt.Sprintf("book %s: narrator %d is not back, so its credit cannot be restored", c.BookID, bn.NarratorID)}
		}
	}
	m, ok := database.AsCapability[database.BookCreditsModifier](rs.db)
	if !ok {
		return fmt.Errorf("this store cannot write a book's credits and row together (ModifyBookCredits); narrator merge of %s not reverted", c.BookID)
	}
	beforeCol, afterCol := strings.TrimSpace(before.Narrator), strings.TrimSpace(after.Narrator)
	book, err := recordedModifyBookCredits(rs.db, m, c.OperationID, c.BookID, func(b *database.Book, credits *database.BookCreditsEdit) error {
		curCol := ""
		if b.Narrator != nil {
			curCol = strings.TrimSpace(*b.Narrator)
		}
		if curCol != beforeCol && curCol != afterCol {
			return driftRefusal("book %s narrator changed since the %s", c.BookID, what)
		}
		columnDone := curCol == beforeCol
		listDone := undo.SameNarratorRows(credits.Narrators, *before.Narrators)
		if !listDone && !undo.SameNarratorRows(credits.Narrators, *after.Narrators) {
			return driftRefusal("book %s narrators changed since the %s", c.BookID, what)
		}
		if columnDone && listDone {
			return database.ErrSkipBookWrite
		}
		if !listDone {
			rows := make([]database.BookNarrator, len(*before.Narrators))
			copy(rows, *before.Narrators)
			for i := range rows {
				rows[i].BookID = c.BookID
			}
			credits.Narrators = rows
		}
		if !columnDone {
			b.Narrator = nil
			if beforeCol != "" {
				v := before.Narrator
				b.Narrator = &v
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if book == nil {
		return &undo.ReferentError{Reason: undo.ReasonBookMissing, Detail: fmt.Sprintf("book %s no longer exists", c.BookID)}
	}
	return nil
}
