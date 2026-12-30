// file: internal/readstatus/readstatus.go
// guid: 6e2f8a1d-4c5b-4f70-a9c7-2d8e0f1b9a57
//
// RecomputeUserBookStateLocked derives a UserBookState from the current
// UserPosition rows for a given (user, book), honoring the
// status_manual override flag per spec 3.6 §6-7.
//
// Flow:
//   1. Load all book_files for the book (for segment durations)
//   2. Load all UserPosition rows for (user, book)
//   3. Sum listened-seconds: for each position, use min(position,
//      segment_duration). Total duration = sum of all segment
//      durations (including ones without positions).
//   4. Progress pct = 100 * listened / total (clamped 0..100).
//   5. If status_manual is true on the existing state, keep the
//      stored status and only refresh the activity fields.
//      Otherwise auto-derive:
//        - total_duration > 0 AND listened / total ≥ 0.95 → finished
//        - listened > 0 → in_progress
//        - else → unstarted
//      `abandoned` is never auto-computed — user-set only.

// Extracted from internal/server/ to internal/readstatus/ (pre-work P5)
// so internal/itunes/service/ could call it without a cyclic dep; that
// caller (the iTunes position sync) was deleted on 2026-10-18.

package readstatus

import (
	"errors"
	"fmt"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// Store is what this package reads and writes to derive a read status.
//
// Measured with an empty-interface compiler probe: exactly these four, with no
// assignability constraints. Both functions below previously declared an
// ANONYMOUS composite of database.BookFileStore + database.UserPositionStore
// inline in their signatures -- roughly 86 methods for these four.
//
// An anonymous interface in a parameter position is the worst shape for this:
// it cannot be narrowed without editing every signature that repeats it, it
// cannot carry a //nolint, and interfacebloat never reports it because it is
// not a declaration. Naming it is what makes the width reviewable at all, and
// it is why callers had to satisfy the full surfaces to call a four-method
// function.
type Store interface {
	GetBookFiles(bookID string) ([]database.BookFile, error)
	ListUserPositionsForBook(userID, bookID string) ([]database.UserPosition, error)
	GetUserBookState(userID, bookID string) (*database.UserBookState, error)
	SetUserBookState(state *database.UserBookState) error
}

// ErrStateUnreadable is returned when the stored user_book_state row could not
// be read (I/O or decode error). That is NOT "no row yet": writing a fresh row
// over it would silently drop the fields only the stored row carries (manual
// status, hide-from-continue-listening, the progress-reset tombstone, the
// rating), so
// nothing is written. Handlers map it to 503.
var ErrStateUnreadable = errors.New("readstatus: stored book state is unreadable")

// ErrPositionsUnreadable is returned when the user's stored positions could
// not be read. Not "no positions yet": deriving a status from an empty list
// would reset a listened book to unstarted. Nothing is written; handlers map
// it to 503.
var ErrPositionsUnreadable = errors.New("readstatus: stored positions are unreadable")

// ErrBookFilesUnreadable is returned when the book's files (the durations
// the status is derived from) could not be read. Nothing is written; 503.
var ErrBookFilesUnreadable = errors.New("readstatus: book files are unreadable")

// RecomputeUserBookStateLocked reads positions + segment durations and
// updates user_book_state with fresh auto-computed fields. Returns the new
// state (or nil if there's nothing to record — e.g. a user who's never
// touched this book).
//
// The caller holds database.LockUserBookState for (userID, bookID) across
// this call -- and across the position write that usually precedes it (the
// web heartbeat, handlers.ReadingHandler.SetPosition, its only production
// caller). Without the stripe its read of the positions and the state and
// its write of the derived state are not one step: a locked read-decide-write
// (an ABS sync, the merge undo's put-back) could land between them and be
// overwritten by a state derived from what it replaced. There is no locking
// wrapper: the one caller that ran it without the stripe, the never-wired
// iTunes position sync, was deleted on 2026-10-18.
func RecomputeUserBookStateLocked(store Store, userID, bookID string) (*database.UserBookState, error) {
	if store == nil || userID == "" || bookID == "" {
		return nil, nil
	}
	positions, err := store.ListUserPositionsForBook(userID, bookID)
	if err != nil {
		return nil, fmt.Errorf("%w: %s/%s: %w", ErrPositionsUnreadable, userID, bookID, err)
	}
	existing, err := store.GetUserBookState(userID, bookID)
	if err != nil {
		return nil, fmt.Errorf("%w: %s/%s: %w", ErrStateUnreadable, userID, bookID, err)
	}

	// If no existing state and no positions, there's nothing to record.
	if len(positions) == 0 && existing == nil {
		return nil, nil
	}
	state, err := deriveState(store, userID, bookID, existing, positions)
	if err != nil {
		return nil, err
	}
	// An undated record: positions are there but none carries a timestamp
	// (legacy rows written before positions were stamped read as the zero
	// time), and the stored row has no LastActivityAt either. Written as is,
	// the merge rule (merge.restoreOrder / lastUpdate) cannot place it in
	// time and treats it as older than any dated side, so a state the user
	// is producing now would lose to a stale copy. The recompute runs in
	// response to activity (a position heartbeat, an iTunes bookmark seed),
	// so it is dated now. Only here, not in deriveState: RebuildUserBookState
	// and SetManualStatus's back-to-auto share deriveState and are not
	// listening activity. A state with no positions is not dated: it holds
	// no listening to date (a drained merge residue would otherwise read as
	// the newest side and win the next merge).
	if state.LastActivityAt.IsZero() && len(positions) > 0 {
		state.LastActivityAt = time.Now()
	}
	if err := store.SetUserBookState(state); err != nil {
		return nil, err
	}
	return state, nil
}

// deriveState computes the auto fields of a UserBookState IN MEMORY from the
// positions and the book's file durations, starting from a copy of existing
// (which keeps status_manual, an explicit status and the fields this package
// does not own) or a fresh row. It writes nothing. The files read fails
// closed: without durations the derived status and percent are wrong.
func deriveState(store Store, userID, bookID string, existing *database.UserBookState, positions []database.UserPosition) (*database.UserBookState, error) {
	files, err := store.GetBookFiles(bookID)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrBookFilesUnreadable, bookID, err)
	}
	segDuration := make(map[string]float64, len(files))
	var totalDuration float64
	for _, f := range files {
		// BookFile.Duration is stored in seconds (per scanner convention).
		sec, _ := f.DurationSec() // unknown contributes 0, as before
		segDuration[f.ID] = float64(sec)
		totalDuration += float64(sec)
	}

	var listened float64
	var lastActivity time.Time
	var lastSegment string
	for _, pos := range positions {
		// Cap each contribution at the segment's duration — a client
		// could report a position past the end of a file.
		cap := segDuration[pos.SegmentID]
		p := pos.PositionSeconds
		if cap > 0 && p > cap {
			p = cap
		}
		listened += p
		if pos.UpdatedAt.After(lastActivity) {
			lastActivity = pos.UpdatedAt
			lastSegment = pos.SegmentID
		}
	}

	var state *database.UserBookState
	if existing != nil {
		copied := *existing
		state = &copied
	} else {
		state = &database.UserBookState{UserID: userID, BookID: bookID}
	}
	state.TotalListenedSeconds = listened
	if totalDuration > 0 {
		state.ProgressPct = min(max(int((listened/totalDuration)*100), 0), 100)
	} else {
		state.ProgressPct = 0
	}
	if !lastActivity.IsZero() {
		state.LastActivityAt = lastActivity
		state.LastSegmentID = lastSegment
	}

	// Auto-derive status unless user has manually overridden.
	if !state.StatusManual {
		switch {
		case totalDuration > 0 && listened/totalDuration >= database.FinishedThreshold:
			state.Status = database.UserBookStatusFinished
		case listened > 0:
			state.Status = database.UserBookStatusInProgress
		default:
			state.Status = database.UserBookStatusUnstarted
		}
	}
	return state, nil
}

// SetManualStatus records a user-forced status (Finished, Unstarted,
// Abandoned, or back to InProgress) and flips StatusManual=true so
// RecomputeUserBookStateLocked leaves it alone going forward. Passing
// empty string reverts to auto — next Recompute call derives a
// fresh status from positions.
//
// The read and the write are one step under database.LockUserBookState, the
// per-(user, book) stripe the ABS write paths, the Repairs writer and the
// revert hold. It takes no other lock while holding it.
func SetManualStatus(store Store, userID, bookID, status string) (*database.UserBookState, error) {
	return SetManualStatusAt(store, userID, bookID, status, nil)
}

// SetManualStatusAt is SetManualStatus with the date the person finished the
// book, which also corrects the date of a book already finished. finishedOn
// (see ParseFinishedOn) is only allowed with Finished; nil keeps an existing
// date and dates a new finish now.
//
// With a date, the last activity is that date only when the book has no later
// one: marking an old read must not lift the book to the top of "recent".
func SetManualStatusAt(store Store, userID, bookID, status string, finishedOn *time.Time) (*database.UserBookState, error) {
	if store == nil {
		return nil, nil
	}
	if finishedOn != nil && status != database.UserBookStatusFinished {
		return nil, ErrFinishDateNeedsFinished
	}
	defer database.LockUserBookState(userID, bookID)()
	existing, err := store.GetUserBookState(userID, bookID)
	if err != nil {
		return nil, fmt.Errorf("%w: %s/%s: %w", ErrStateUnreadable, userID, bookID, err)
	}
	var state *database.UserBookState
	if existing != nil {
		copied := *existing
		state = &copied
	} else {
		state = &database.UserBookState{UserID: userID, BookID: bookID}
	}
	if status == "" {
		// Back to auto: derive the new state IN MEMORY with the flag cleared
		// and write it ONCE. Every read happens before the write, so a failed
		// read leaves the stored row (flag included) untouched.
		positions, err := store.ListUserPositionsForBook(userID, bookID)
		if err != nil {
			return nil, fmt.Errorf("%w: %s/%s: %w", ErrPositionsUnreadable, userID, bookID, err)
		}
		state.StatusManual = false
		derived, err := deriveState(store, userID, bookID, state, positions)
		if err != nil {
			return nil, err
		}
		if err := store.SetUserBookState(derived); err != nil {
			return nil, err
		}
		return derived, nil
	}
	state.Status = status
	state.StatusManual = true
	if finishedOn == nil {
		state.LastActivityAt = time.Now()
		if err := store.SetUserBookState(state); err != nil {
			return nil, err
		}
		return state, nil
	}
	corrector, ok := database.AsCapability[database.UserBookFinishCorrector](store)
	if !ok {
		return nil, errors.New("readstatus: this store cannot set a finish date")
	}
	at := *finishedOn
	state.FinishedAt = &at
	if state.LastActivityAt.Before(at) {
		state.LastActivityAt = at
	}
	if err := corrector.CorrectUserBookFinish(state); err != nil {
		return nil, err
	}
	return state, nil
}

// SetRating changes the user's own rating of a book and returns it. It touches
// nothing else on the row: rating a book is not listening to it, so status and
// last activity stay, and a row made here has neither.
func SetRating(store Store, userID, bookID string, edit database.RatingEdit) (*database.UserRating, error) {
	if err := edit.Check(); err != nil {
		return nil, err
	}
	defer database.LockUserBookState(userID, bookID)()
	existing, err := store.GetUserBookState(userID, bookID)
	if err != nil {
		return nil, fmt.Errorf("%w: %s/%s: %w", ErrStateUnreadable, userID, bookID, err)
	}
	state := database.UserBookState{UserID: userID, BookID: bookID}
	if existing != nil {
		state = *existing
	}
	rating, changed := edit.Apply(state.Rating, time.Now())
	if !changed {
		return rating, nil
	}
	state.Rating = rating
	if err := store.SetUserBookState(&state); err != nil {
		return nil, err
	}
	return rating, nil
}

// ErrFinishDateNeedsFinished refuses a finish date with any other status.
var ErrFinishDateNeedsFinished = errors.New("a finish date only goes with the status finished")

// FinishDateError says what is wrong with a finish date, for the person who
// gave it.
type FinishDateError struct{ Msg string }

func (e *FinishDateError) Error() string { return e.Msg }

// ParseFinishedOn reads a finish date: a day (2024-07-31) or a full time. A
// day is noon UTC, so no time zone shows it as the day before or after. A day
// that has begun anywhere on Earth is not in the future; its time is cut to
// now.
func ParseFinishedOn(s string, now time.Time) (time.Time, error) {
	at, err := time.Parse(time.DateOnly, s)
	if err == nil {
		if at.After(now.Add(14 * time.Hour)) { // the most eastern clock
			return time.Time{}, &FinishDateError{s + " is in the future"}
		}
		at = at.Add(12 * time.Hour)
		if at.After(now) {
			at = now
		}
	} else if at, err = time.Parse(time.RFC3339, s); err != nil {
		return time.Time{}, &FinishDateError{"finished_on must be a day such as 2024-07-31"}
	} else if at.After(now) {
		return time.Time{}, &FinishDateError{s + " is in the future"}
	}
	if at.Year() < 1900 {
		return time.Time{}, &FinishDateError{s + " is too long ago"}
	}
	return at.UTC(), nil
}

// RebuildReport describes one RebuildUserBookState run.
type RebuildReport struct {
	UserID        string `json:"user_id"`
	BookID        string `json:"book_id"`
	StateReadable bool   `json:"state_readable"`
	StateError    string `json:"state_error,omitempty"`
	WouldRebuild  bool   `json:"would_rebuild"`
	Applied       bool   `json:"applied"`
	// Rebuilt is the state derived from positions (the preview on a dry run).
	Rebuilt *database.UserBookState `json:"rebuilt,omitempty"`
	// Lost names what an undecodable row carried that positions cannot
	// restore; it is gone either way, the rebuild only makes that explicit.
	Lost []string `json:"lost,omitempty"`
}

// RebuildUserBookState is the repair path for an UNREADABLE user_book_state
// row. Every state write fails closed on such a row (ErrStateUnreadable, 503),
// so without this the book stays unwritable for that user forever.
//
// A readable row is never touched, and neither is one whose read failed for
// any reason other than a decode error (database.ErrUserBookStateUndecodable):
// that is ErrStateUnreadable, nothing written. For an undecodable row it derives a fresh
// state from the positions (exactly as RecomputeUserBookStateLocked would for a
// user with no stored state) and, only when apply is true, writes it over the
// bad row. Dry run by default at the call sites. Fields only the lost row
// carried (a manual status, hide-from-continue-listening, the progress-reset
// tombstone) cannot be recovered and are listed in Lost. Positions and files
// must be readable: this never guesses.
//
// The read of the row and the write over it are one step under
// database.LockUserBookState, so a write that makes the row readable again
// (or a newer one) cannot land between the "undecodable" read and the
// rebuild's overwrite. Its only caller (the web status repair) holds no
// stripe.
func RebuildUserBookState(store Store, userID, bookID string, apply bool) (RebuildReport, error) {
	rep := RebuildReport{UserID: userID, BookID: bookID}
	if store == nil || userID == "" || bookID == "" {
		return rep, fmt.Errorf("readstatus: rebuild needs a store, user and book")
	}
	defer database.LockUserBookState(userID, bookID)()
	_, err := store.GetUserBookState(userID, bookID)
	if err == nil {
		rep.StateReadable = true
		return rep, nil
	}
	rep.StateError = err.Error()
	if !errors.Is(err, database.ErrUserBookStateUndecodable) {
		// A transient read error says nothing about the row, which may be
		// good: never overwrite it. 503 via ErrStateUnreadable; retry.
		return rep, fmt.Errorf("%w: %s/%s: %w", ErrStateUnreadable, userID, bookID, err)
	}
	positions, err := store.ListUserPositionsForBook(userID, bookID)
	if err != nil {
		return rep, fmt.Errorf("%w: %s/%s: %w", ErrPositionsUnreadable, userID, bookID, err)
	}
	rebuilt, err := deriveState(store, userID, bookID, nil, positions)
	if err != nil {
		return rep, err
	}
	rep.WouldRebuild = true
	rep.Rebuilt = rebuilt
	rep.Lost = []string{"status_manual", "hide_from_continue_listening", "progress_reset_at", "progress_reset_positions", "finished_at", "rating"}
	if !apply {
		return rep, nil
	}
	if err := store.SetUserBookState(rebuilt); err != nil {
		return rep, err
	}
	rep.Applied = true
	return rep, nil
}
