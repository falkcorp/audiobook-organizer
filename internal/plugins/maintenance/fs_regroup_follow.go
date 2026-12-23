// file: internal/plugins/maintenance/fs_regroup_follow.go
// guid: 8c857540-e7f2-4fb1-9675-8316271b074c

package maintenance

import (
	"encoding/json"
	"errors"
	"fmt"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
)

// fsShellFollower carries a shell fs-regroup-xml retires onto the book it is
// retired into: every user's listening state (position, progress, bookmarks)
// and the shell's ABS sync identity, so an ABS client (AudioBooth, Absorb)
// that cached the shell's item id lands on the survivor instead of a deleted
// item, and nobody's place in the book is lost when the purge removes the
// shell. Until 2026-12-23 the retire soft-deleted the shell with none of
// this, and with no merged_into either, so the repair-merged-user-state pass
// could not find the survivor later.
type fsShellFollower interface {
	FollowRetiredShell(opID, shellID, survivorID string, slice merge.SliceMapping) error
}

// errFSNoUserStateStore is followRetiredShell's refusal when the store can
// carry no listening state or sync identity. The caller keeps the shell
// unless the shell has nothing to carry.
var errFSNoUserStateStore = errors.New("store cannot carry listening state or sync identity")

// followRetiredShell is FollowRetiredShell's one body, for every writer of
// group 4 (the gated books writer and the test shells), over the run's own
// store src.
//
// The shell is always a SLICE of the survivor, never a second copy of the
// whole book: a fragment shell is one chapter of it and a duplicate shell is
// one file the owner already has. So the follow always takes slice (an
// unmappable one carries no position), and a finished chapter never
// finishes the survivor (merge.followSliceFor).
//
// It journals a user_state_follow row under opID on the shell (BookID) every
// time, even for a shell nobody listened to: the follow records a sync
// redirect shell -> survivor whenever the store can, and that row is the one
// the revert (RestoreFollowedProgress) clears the redirect from. Without it a
// reverted regroup would bring the shell back while its sync id still sent
// ABS clients to the survivor. The before-snapshot is journaled first, as
// retire_into's followUserStateInto does, when there is progress to put back;
// a follow that fails after it leaves undo what it needs.
//
// The caller holds merge.LockMergeRMW and both books' locks (booklock).
func followRetiredShell(src any, opID, shellID, survivorID string, slice merge.SliceMapping) error {
	if opID == "" {
		return errors.New("no operation id to journal the follow under")
	}
	um, ok := database.AsCapability[merge.UserProgressMerger](src)
	if !ok {
		return errFSNoUserStateStore
	}
	journal, ok := database.AsCapability[database.OperationChangeCreator](src)
	if !ok {
		return errors.New("store cannot journal the follow")
	}
	record := func(progress []merge.CombineUserProgress) error {
		if progress == nil {
			// "[]", never "null": DecodeUserStateFollow refuses a row with no
			// progress value, and this row must revert to clear the redirect.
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
		return database.RecordOperationChange(journal, &database.OperationChange{
			OperationID: opID, BookID: shellID, ChangeType: undo.ChangeTypeUserStateFollow,
			FieldName: undo.SurvivorField(survivorID), NewValue: string(v),
		})
	}
	persistBefore := func(progress []merge.CombineUserProgress) error {
		if len(progress) == 0 {
			return nil
		}
		return record(progress)
	}
	progress, _, err := merge.FollowAbsorbedJournaled(um, survivorID, shellID, &slice, persistBefore)
	if errors.Is(err, merge.ErrNoSyncFollower) {
		// Nothing was written. A shell with no state loses nothing by being
		// retired without a follow; one with state must be kept.
		has, herr := merge.BookHasUserProgress(um, shellID)
		if herr != nil {
			return fmt.Errorf("%w (and its progress is unreadable: %v)", errFSNoUserStateStore, herr)
		}
		if has {
			return errFSNoUserStateStore
		}
		return nil
	}
	if err != nil {
		return err
	}
	return record(progress)
}

// fsStoreFollower is fsShellFollower over a plain store: the HEAD shell and
// the tests, which hand the apply the store itself rather than a gated writer.
type fsStoreFollower struct{ src any }

func (f fsStoreFollower) FollowRetiredShell(opID, shellID, survivorID string, slice merge.SliceMapping) error {
	return followRetiredShell(f.src, opID, shellID, survivorID, slice)
}

// fsShellSlice is where shell's file starts in the timeline of the book it
// is retired into, from that book's rows as they are now (after the moves
// and the track renumbering): the summed duration of every row with a lower
// track number, as the consolidation fixers compute it (leftoverSlice). A
// shell path no row of the book holds, or any missing or repeated track
// number or unknown earlier duration, gives an unmappable slice: then no
// position is carried, and the rest of the state (progress short of
// finished, bookmarks, the sync identity) still is.
func fsShellSlice(rows []database.BookFile, shellPath string) merge.SliceMapping {
	cores := make([]database.BookFileCore, 0, len(rows))
	twin := -1
	for i := range rows {
		cores = append(cores, rows[i].Core())
		if shellPath != "" && rows[i].FilePath == shellPath {
			if twin >= 0 {
				return merge.SliceMapping{}
			}
			twin = i
		}
	}
	if twin < 0 {
		return merge.SliceMapping{}
	}
	return leftoverSlice(cores, cores[twin])
}
