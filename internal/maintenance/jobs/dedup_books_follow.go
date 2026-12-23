// file: internal/maintenance/jobs/dedup_books_follow.go
// guid: cc0810ed-5a9a-4bff-95e0-a94190110ff0

package jobs

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/audioguard"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
)

// What dedup-books carries when it retires a duplicate, and how a revert of
// the run takes it back.
//
// Until 2026-12-23 the job moved a dup's files, external ids and user tags to
// the keeper and soft-deleted it, and nothing else: every user's position,
// progress and bookmarks stayed on the dup, a book the trash purge removes,
// and an Audiobookshelf client (AudioBooth, Absorb) that had cached the dup's
// item id got a missing item. None of it was journaled either, so the run
// could not be reverted.
//
// Now, under merge.LockMergeRMW (ddMergeDuplicateBookSim), the dup's state
// follows onto the keeper (merge.FollowAbsorbedJournaled: positions, book
// state, bookmarks, the sync-item redirect dup -> keeper), and every step that
// takes something off the dup is journaled under the run's operation, before
// it is written, as the shared retire of the Repairs fixers journals it
// (internal/plugins/maintenance/retire_into.go):
//
//	user_state_follow     the follow (always, even for a dup nobody listened
//	                      to, so a revert clears the redirect)
//	book_file_reassign    one per book_file row moved to the keeper
//	external_id_reassign  one per external id moved to the keeper
//	book_primary_demote   when the soft-delete demotes the dup
//	book_path_update      the file_path the soft-delete clears
//	book_soft_delete      the soft-delete, NewValue its stamp
//	book_primary_handoff  the member the retire left primary, after it
//
// The revert (audiobooks.RevertService.RevertOperation, undo.PlanRevert)
// moves the rows back first and only then restores the dup, its path, its
// ids and its state, newest row first.
//
// What a revert does not take back, because it is a copy that loses nothing
// where it stays: the user tags copied to the keeper, and the keeper fields
// the fill gave a value the keeper lacked. A groupless keeper that the fill
// put into the dup's version group stays in it (version_group_id is not a
// field a revert restores, undo/restorable.go). And the moved files' ABS
// inos (sync_file ids) stay under the keeper: the book_file_reassign revert
// moves the row back but not its sync_file id, so the restored dup's files
// get new inos when they are next listed, and a client that cached the old
// ones loses its place in them (pinned by
// TestDDMergeDuplicateBook_ListenedDupFollowsAndRevertRestoresIt).

// errDDCannotCarry is a dup kept because its listening state cannot follow
// to the keeper: the store has no sync layer and the dup has state, the dup
// is a listened piece of the keeper with no known place in it, or the run
// has no operation to journal the follow under.
var errDDCannotCarry = errors.New("its listening state cannot be carried to the keeper")

// ddJournal records one run's change rows, under the run's operation id.
type ddJournal struct {
	store database.OperationChangeCreator
	opID  string
}

func (j *ddJournal) row(bookID, changeType, field, oldV, newV string) error {
	if err := database.RecordOperationChange(j.store, &database.OperationChange{
		OperationID: j.opID, BookID: bookID, ChangeType: changeType,
		FieldName: field, OldValue: oldV, NewValue: newV,
	}); err != nil {
		return fmt.Errorf("journal %s of %s: %w", changeType, bookID, err)
	}
	return nil
}

// ddFollowPlan is how a dup's state will follow: the store it follows
// through, and the slice of the keeper's timeline the dup is (nil for a whole
// copy).
type ddFollowPlan struct {
	um    merge.UserProgressMerger
	slice *merge.SliceMapping
}

// ddPlanFollow is the follow's refusal, checked in both modes before anything
// is written, so a refused dup is left exactly as it was and a dry-run count
// matches apply. A dup is refused (errDDRefused) when the run has no
// operation to journal under (apply only), when the store cannot carry
// listening state at all, when it has no sync layer and somebody has
// listened to the dup, or when the dup is a slice of the keeper whose place
// in the keeper's timeline is unknown (ddSliceOffset) and somebody has
// listened to it: followed, such a position would land nowhere and be gone
// from both books. A failed read of the dup's state is a failure.
func ddPlanFollow(store ddMergeStore, opID string, keeper, dup *database.Book, keepFiles, dupFiles []database.BookFile, dryRun bool) (ddFollowPlan, error) {
	if !dryRun && opID == "" {
		return ddFollowPlan{}, fmt.Errorf("%w: dup %s: %w: this run has no operation to journal the follow under", errDDRefused, dup.ID, errDDCannotCarry)
	}
	um, ok := database.AsCapability[merge.UserProgressMerger](store)
	if !ok {
		return ddFollowPlan{}, fmt.Errorf("%w: dup %s: %w: the store keeps no listening state", errDDRefused, dup.ID, errDDCannotCarry)
	}
	if database.AsSyncIdentityStore(um) == nil {
		has, err := merge.BookHasUserProgress(um, dup.ID)
		if err != nil {
			return ddFollowPlan{}, fmt.Errorf("read listening state of dup %s: %w", dup.ID, err)
		}
		if has {
			return ddFollowPlan{}, fmt.Errorf("%w: dup %s: %w: the store has no sync layer", errDDRefused, dup.ID, errDDCannotCarry)
		}
	}
	slice := ddFollowSlice(keeper, dup, keepFiles, dupFiles)
	if slice != nil && !slice.Mappable {
		has, err := merge.BookHasCarryableUserState(um, dup.ID)
		if err != nil {
			return ddFollowPlan{}, fmt.Errorf("read listening state of dup %s: %w", dup.ID, err)
		}
		if has {
			return ddFollowPlan{}, fmt.Errorf("%w: dup %s: %w: it is a piece of keeper %s whose place in the keeper is unknown (a missing or shared track number, or an unknown earlier length), and somebody has listened to it",
				errDDRefused, dup.ID, errDDCannotCarry, keeper.ID)
		}
	}
	return ddFollowPlan{um: um, slice: slice}, nil
}

// ddFollowSlice says whether dup is a whole copy of keeper (nil: the
// whole-book rule of a merge, merge/user_state_merge.go, as CombineBooks
// follows an absorbed book) or a piece of it (a slice of the keeper's
// timeline, as the chapter merges follow one).
//
// Phase 3 groups books by their title with a leading chapter number stripped
// ("01 - Title" and "02 - Title" are one group), and ddRefuseLosingAudio lets
// a dup short enough to be a chapter merge without the keeper holding its
// audio. Followed as a whole copy, such a chapter would hand its Finished to
// the whole book and land its position at the same second of the keeper's
// first chapter. So a dup is a copy only when it is long enough to be a whole
// book (the audio guard then proved the keeper holds all of it), when it has
// no rows and names the keeper's path or none (a second record of the
// keeper's audio), or when the two books hold each other's audio. Anything
// else is a slice: no Finished is carried, and its position lands at its
// offset in the keeper's timeline (ddSliceOffset). A rowless dup at another
// path has no place in the keeper's timeline, so its slice is unmappable;
// ddPlanFollow refuses an unmappable slice somebody has listened to.
func ddFollowSlice(keeper, dup *database.Book, keepFiles, dupFiles []database.BookFile) *merge.SliceMapping {
	if len(dupFiles) == 0 {
		if dup.FilePath == "" || dup.FilePath == keeper.FilePath {
			return nil
		}
		return &merge.SliceMapping{}
	}
	sec, size := audioguard.Total(dupFiles)
	if audioguard.MaybeWholeBook(sec, size, dedup.RepairChapterMaxSec()) != "" {
		return nil
	}
	if audioguard.NotHeldBy(dup, dupFiles, keeper, keepFiles) == "" && audioguard.NotHeldBy(keeper, keepFiles, dup, dupFiles) == "" {
		return nil
	}
	s := ddSliceOffset(keepFiles, dupFiles)
	return &s
}

// ddSliceOffset is where the dup's audio starts in the keeper's timeline once
// its rows join the keeper's: the summed duration of every row of the two
// books with a lower track number than the dup's first. Any row with no track
// number, a track number two rows share, or an unknown duration before the
// dup's first row makes it unmappable, and then no position is carried, never
// a wrong one. Chapter books whose rows all say track 1 are unmappable.
func ddSliceOffset(keepFiles, dupFiles []database.BookFile) merge.SliceMapping {
	first := 0
	for i := range dupFiles {
		if t := dupFiles[i].TrackNumber; t > 0 && (first == 0 || t < first) {
			first = t
		}
	}
	if first == 0 {
		return merge.SliceMapping{}
	}
	seen := map[int]bool{}
	var off float64
	for _, rows := range [][]database.BookFile{keepFiles, dupFiles} {
		for i := range rows {
			t := rows[i].TrackNumber
			if t <= 0 || seen[t] {
				return merge.SliceMapping{}
			}
			seen[t] = true
			if t < first {
				sec, known := rows[i].DurationSec()
				if !known {
					return merge.SliceMapping{}
				}
				off += float64(sec)
			}
		}
	}
	return merge.SliceMapping{OffsetSeconds: off, Mappable: true}
}

// ddFollowDup carries every user's listening state on dup onto keeper, with
// the dup's sync identity (a redirect dup -> keeper), and journals it as a
// user_state_follow row on dup. The caller holds merge.LockMergeRMW and both
// books' locks (booklock), and nothing of the dup has moved yet: an error
// keeps the dup, with its files, live.
//
// The row is journaled before the follow writes anything, every time, even
// for a dup nobody listened to: the follow records the redirect whenever the
// store can, and this row is the one the revert (merge.RestoreFollowedProgress)
// clears it from. A follow that fails half way leaves the revert what it
// needs. When there was progress a second row, the after-snapshot, records
// what the revert takes back off the keeper.
//
// A nil error from the follow does not mean everything moved: a user whose
// rows could not be read is skipped, and a move that failed but left its
// pending-repair record returns nil too. So the dup is read again afterwards
// (merge.BookHasCarryableUserState, which also counts bookmarks no live book
// has) and kept when anything is left on it or the read fails. A kept dup's
// redirect is taken back (ddKeepIdentity). Its pending-repair record, if one
// was left, stays: the merge package's sweep does not drain a live loser
// (merge.ErrPendingLoserLive), and a rerun of this job completes it.
//
// A redirect write that fails while its pending-repair record was written is
// not an error here: the dup is retired and the sweep records the redirect
// later, as for every merge (merge.followOneLoser).
func ddFollowDup(plan ddFollowPlan, j *ddJournal, keeperID, dupID string) error {
	record := func(progress []merge.CombineUserProgress) error {
		if progress == nil {
			// "[]", never "null": undo.DecodeUserStateFollow refuses a row
			// with no progress value, and this row must revert to clear the
			// redirect.
			progress = []merge.CombineUserProgress{}
		}
		raw, err := json.Marshal(progress)
		if err != nil {
			return err
		}
		v, err := json.Marshal(undo.UserStateFollowRecord{SyncRedirected: true, Progress: raw})
		if err != nil {
			return err
		}
		return j.row(dupID, undo.ChangeTypeUserStateFollow, undo.SurvivorField(keeperID), "", string(v))
	}
	// The follow calls persist before it writes anything, every time: the row
	// journaled there is what lets a revert clear a redirect the follow then
	// writes, so it is journaled even when nobody listened to the dup.
	before := ddSyncTargetOf(plan.um, dupID)
	progress, _, err := merge.FollowAbsorbedJournaled(plan.um, keeperID, dupID, plan.slice, record)
	if errors.Is(err, merge.ErrNoSyncFollower) {
		// Nothing was written. A dup nobody listened to loses nothing by
		// being retired without a follow (ddPlanFollow refused one with
		// state; this re-reads it under the lock).
		has, herr := merge.BookHasUserProgress(plan.um, dupID)
		if herr != nil {
			return fmt.Errorf("%w (and its progress is unreadable: %v)", errDDCannotCarry, herr)
		}
		if has {
			return fmt.Errorf("%w: the store has no sync layer", errDDCannotCarry)
		}
		return nil
	}
	if err != nil {
		return ddKeepIdentity(plan.um, dupID, keeperID, before, fmt.Errorf("follow: %w", err))
	}
	if len(progress) > 0 {
		// The after-snapshot: what the revert takes back off the keeper.
		if err := record(progress); err != nil {
			return ddKeepIdentity(plan.um, dupID, keeperID, before, err)
		}
	}
	left, err := merge.BookHasCarryableUserState(plan.um, dupID)
	if err != nil {
		return ddKeepIdentity(plan.um, dupID, keeperID, before, fmt.Errorf("re-read its listening state after the follow: %w", err))
	}
	if left {
		return ddKeepIdentity(plan.um, dupID, keeperID, before,
			errors.New("listening state is still on it after the follow (a user's rows could not be read or moved; a pending repair holds them)"))
	}
	return nil
}

// ddSyncTargetOf is the book dupID's ABS item id opens now: dupID itself when
// it has no sync id yet or its item does not redirect, "" when that cannot be
// read.
func ddSyncTargetOf(um merge.UserProgressMerger, dupID string) string {
	ids := database.AsSyncIdentityStore(um)
	if ids == nil {
		return ""
	}
	syncID, has, err := ids.GetSyncIDForBook(dupID)
	if err != nil {
		return ""
	}
	if !has {
		return dupID
	}
	item, err := ids.ResolveSyncItem(syncID)
	if err != nil || item == nil {
		return ""
	}
	return item.CurrentBookID
}

// ddKeepIdentity is the keep path after a follow that wrote: the dup stays
// live, so its ABS item id must open the dup, not the keeper. The follow
// records the redirect whether or not every user's state moved, so a
// redirect to the keeper that the follow wrote (the dup opened itself
// before) is cleared here. The users whose state did move stay on the
// keeper; the follow rows journaled under the run's operation are what a
// revert of it puts back. A redirect that cannot be cleared is added to the
// error, which keeps the dup.
func ddKeepIdentity(um merge.UserProgressMerger, dupID, keeperID, before string, cause error) error {
	if before != dupID || ddSyncTargetOf(um, dupID) != keeperID {
		return cause
	}
	clearer, ok := database.AsCapability[syncRedirectClearer](um)
	if !ok {
		return fmt.Errorf("%w; and its ABS item id still opens keeper %s: the store cannot clear a sync redirect", cause, keeperID)
	}
	if _, _, err := clearer.ClearSyncRedirect(dupID); err != nil {
		return fmt.Errorf("%w; and its ABS item id still opens keeper %s: clear the redirect: %v", cause, keeperID, err)
	}
	return cause
}

// ddMoveDupFiles journals one book_file_reassign row per row of dup, then
// moves them all to keeper in one write, then carries each moved file's
// sync_file identity (its ino, which an ABS client caches in download URLs)
// with it, as CombineBooks does (merge.FollowFileMove; best effort, logged).
func ddMoveDupFiles(store ddMergeStore, j *ddJournal, keeperID, dupID string, files []database.BookFile) error {
	if len(files) == 0 {
		return nil
	}
	ids := make([]string, len(files))
	for i := range files {
		ids[i] = files[i].ID
		if err := j.row(keeperID, undo.ChangeTypeBookFileReassign, "book_file:"+files[i].ID, dupID, keeperID); err != nil {
			return err
		}
	}
	if err := store.MoveBookFilesToBook(ids, dupID, keeperID); err != nil {
		return fmt.Errorf("move %d file(s) from dup %s to keeper %s: %w", len(ids), dupID, keeperID, err)
	}
	merge.FollowFileMove(store, dupID, keeperID, ids)
	return nil
}

// ddMoveDupExternalIDs journals one external_id_reassign row for every
// mapping dup owns (tombstoned ones too: ReassignExternalIDs moves the same
// set, database.PebbleStore.externalIDsForBook), then moves them in one
// write.
func ddMoveDupExternalIDs(store ddMergeStore, j *ddJournal, keeperID, dupID string) error {
	exts, err := store.GetExternalIDsForBook(dupID)
	if err != nil {
		return fmt.Errorf("read external IDs of dup %s: %w", dupID, err)
	}
	if len(exts) == 0 {
		return nil
	}
	for _, e := range exts {
		if err := j.row(dupID, undo.ChangeTypeExternalIDReassign, "external_id:"+e.Source+"/"+e.ExternalID, dupID, keeperID); err != nil {
			return err
		}
	}
	if err := store.ReassignExternalIDs(dupID, keeperID); err != nil {
		return fmt.Errorf("reassign external IDs %s -> %s: %w", dupID, keeperID, err)
	}
	return nil
}

// ddRetireRows journals the rows of one retire attempt of dup (fresh, read
// for that attempt) that an earlier attempt did not already journal with the
// same values: the demote when the soft-delete will demote it (in a group and
// read as primary, ddSoftDeleteBook's rule; OldValue "true" for an unset flag
// too, so the revert crowns it back), the cleared path, and the soft-delete
// with its stamp. A refused attempt that never wrote leaves rows the revert
// finds already restored.
type ddRetireRows struct {
	j     *ddJournal
	stamp time.Time
	done  map[string]string
}

func (r *ddRetireRows) journal(fresh *database.Book) error {
	put := func(changeType, field, oldV, newV string) error {
		key := changeType + "\x00" + field
		if v, ok := r.done[key]; ok && v == oldV+"\x00"+newV {
			return nil
		}
		if err := r.j.row(fresh.ID, changeType, field, oldV, newV); err != nil {
			return err
		}
		r.done[key] = oldV + "\x00" + newV
		return nil
	}
	if fresh.VersionGroupID != nil && *fresh.VersionGroupID != "" && ddCountsAsPrimary(fresh) {
		if err := put(undo.ChangeTypeBookPrimaryDemote, "is_primary_version", "true", "false"); err != nil {
			return err
		}
	}
	if fresh.FilePath != "" {
		if err := put(undo.ChangeTypeBookPathUpdate, "file_path", fresh.FilePath, ""); err != nil {
			return err
		}
	}
	return put(undo.ChangeTypeBookSoftDelete, "marked_for_deletion", "", undo.SoftDeleteStamp(r.stamp))
}
