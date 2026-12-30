// file: internal/books/store/pebble_store_playback.go
// guid: 7559a9db-cb41-4281-b8d2-2e644796eeb7

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/cockroachdb/pebble/v2"

	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

var playbackLog = logger.New("database.playback")

func (p *PebbleStore) SetUserPosition(userID, bookID, segmentID string, positionSeconds float64) error {
	if userID == "" || bookID == "" || segmentID == "" {
		return fmt.Errorf("user/book/segment required")
	}
	pos := UserPosition{
		UserID: userID, BookID: bookID, SegmentID: segmentID,
		PositionSeconds: positionSeconds, UpdatedAt: time.Now(),
	}
	data, err := json.Marshal(pos)
	if err != nil {
		return err
	}
	return p.db.Set([]byte("upos:"+userID+":"+bookID+":"+segmentID), data, pebble.NoSync)
}

// UserPositionTimestampWriter writes a position row with a given UpdatedAt.
// A merge carries positions with it (internal/merge): SetUserPosition would
// stamp them "now", which is also the ABS lastUpdate, so a carried position
// would look like a fresh listen and win the next merge's newest-wins
// comparison against a real, later listen. A capability, not a Store method,
// so the mocks and fakes are not forced to grow it.
type UserPositionTimestampWriter interface {
	SetUserPositionAt(userID, bookID, segmentID string, positionSeconds float64, updatedAt time.Time) error
}

var _ UserPositionTimestampWriter = (*PebbleStore)(nil)

// SetUserPositionAt is SetUserPosition with the caller's UpdatedAt kept --
// including a ZERO UpdatedAt, which is written as zero. A zero stamp is a
// legacy row written before positions were dated; the merge and restore
// rules treat it as undated (farther-ahead wins, internal/merge
// combineOnRestore / positionWins). Until 2026-10-05 a zero stamp was
// replaced with time.Now(), so a legacy row rewritten by a merge or an undo
// became the "freshest" listen and won every later newest-wins comparison
// against a real, dated listen. A caller that means "now" passes time.Now()
// (or calls SetUserPosition); the Repairs writer refuses an undated row
// before it gets here.
func (p *PebbleStore) SetUserPositionAt(userID, bookID, segmentID string, positionSeconds float64, updatedAt time.Time) error {
	if userID == "" || bookID == "" || segmentID == "" {
		return fmt.Errorf("user/book/segment required")
	}
	data, err := json.Marshal(UserPosition{
		UserID: userID, BookID: bookID, SegmentID: segmentID,
		PositionSeconds: positionSeconds, UpdatedAt: updatedAt,
	})
	if err != nil {
		return err
	}
	return p.db.Set([]byte("upos:"+userID+":"+bookID+":"+segmentID), data, pebble.NoSync)
}

// ErrUserPositionUndecodable: a stored upos: row could not be decoded. It is
// NOT "no position": a caller that read it as empty merged against 0 and
// rewound the listener. Zero matching rows is still (nil, nil).
var ErrUserPositionUndecodable = errors.New("database: stored user position is undecodable")

// ErrUserBookStateUndecodable: the stored ubs: row exists but could not be
// decoded. Distinct from an I/O error, which says nothing about the row: only
// an undecodable row may be rebuilt (readstatus.RebuildUserBookState).
var ErrUserBookStateUndecodable = errors.New("database: stored user book state is undecodable")

// UndecodablePositionsError is the error for (user, book) position rows of
// which at least one did not decode. It wraps ErrUserPositionUndecodable, so
// fail-closed callers need only errors.Is. It also CARRIES the rows that did
// decode, for display-only callers that may fail open and show what is
// readable (ReadablePositionsDespite). A write path must never use them.
type UndecodablePositionsError struct {
	UserID, BookID string
	Readable       []UserPosition
	Skipped        int
	First          error // the first decode error
}

func (e *UndecodablePositionsError) Error() string {
	return fmt.Sprintf("%v: %s/%s: %d row(s) undecodable (first: %v)", ErrUserPositionUndecodable, e.UserID, e.BookID, e.Skipped, e.First)
}

func (e *UndecodablePositionsError) Unwrap() error { return ErrUserPositionUndecodable }

// ReadablePositionsDespite returns the rows that DID decode when err is an
// *UndecodablePositionsError, with how many were skipped. DISPLAY ONLY: a
// caller that writes must treat the error as fatal.
func ReadablePositionsDespite(err error) (rows []UserPosition, skipped int, ok bool) {
	var upe *UndecodablePositionsError
	if !errors.As(err, &upe) {
		return nil, 0, false
	}
	return upe.Readable, upe.Skipped, true
}

// LatestPosition is the most recently updated of rows (nil for none), the
// same pick GetUserPosition makes.
func LatestPosition(rows []UserPosition) *UserPosition {
	var latest *UserPosition
	for i := range rows {
		if latest == nil || rows[i].UpdatedAt.After(latest.UpdatedAt) {
			latest = &rows[i]
		}
	}
	return latest
}

// scanUserPositions decodes every upos: row for (user, book). Any row that
// fails to decode is an *UndecodablePositionsError (carrying the readable
// rows); any iterator error, including on Close, is returned as is.
func (p *PebbleStore) scanUserPositions(userID, bookID string) (out []UserPosition, err error) {
	prefix := []byte("upos:" + userID + ":" + bookID + ":")
	upper := []byte("upos:" + userID + ":" + bookID + ":~")
	iter, err := p.db.NewIter(&pebble.IterOptions{LowerBound: prefix, UpperBound: upper})
	if err != nil {
		return nil, err
	}
	defer func() {
		if cerr := iter.Close(); cerr != nil && err == nil {
			out, err = nil, fmt.Errorf("closing position iterator for %s/%s: %w", userID, bookID, cerr)
		}
	}()
	var bad *UndecodablePositionsError
	for iter.First(); iter.Valid(); iter.Next() {
		var pos UserPosition
		if uerr := json.Unmarshal(iter.Value(), &pos); uerr != nil {
			if bad == nil {
				bad = &UndecodablePositionsError{UserID: userID, BookID: bookID,
					First: fmt.Errorf("key %q: %w", iter.Key(), uerr)}
			}
			bad.Skipped++
			continue
		}
		out = append(out, pos)
	}
	if ierr := iter.Error(); ierr != nil {
		return nil, fmt.Errorf("iterating positions for %s/%s: %w", userID, bookID, ierr)
	}
	if bad != nil {
		bad.Readable = out
		return nil, bad
	}
	return out, nil
}

func (p *PebbleStore) GetUserPosition(userID, bookID string) (*UserPosition, error) {
	if userID == "" || bookID == "" {
		return nil, nil
	}
	all, err := p.scanUserPositions(userID, bookID)
	if err != nil {
		return nil, err
	}
	return LatestPosition(all), nil
}

func (p *PebbleStore) ListUserPositionsForBook(userID, bookID string) ([]UserPosition, error) {
	if userID == "" || bookID == "" {
		return nil, nil
	}
	return p.scanUserPositions(userID, bookID)
}

// ClearUserPositions deletes every upos: row for (user, book) by KEY, without
// decoding them, so an undecodable row cannot make a reset impossible.
func (p *PebbleStore) ClearUserPositions(userID, bookID string) error {
	if userID == "" || bookID == "" {
		return nil
	}
	prefix := []byte("upos:" + userID + ":" + bookID + ":")
	upper := []byte("upos:" + userID + ":" + bookID + ":~")
	return p.db.DeleteRange(prefix, upper, pebble.Sync)
}

// UserPositionReplacer replaces every position row of one (user, book) with
// a given set in ONE atomic batch. A merge undo or restore that cleared the
// rows (ClearUserPositions: a synced DeleteRange) and then wrote the wanted
// rows one by one left, on a crash or a failed write between the two, a book
// with no position at all, or only some of the wanted ones -- a listener
// rewound to zero. A capability, not a Store method, so the mocks and fakes
// are not forced to grow it; a store without it falls back to clear-then-set
// (internal/merge replacePositions).
type UserPositionReplacer interface {
	ReplaceUserPositions(userID, bookID string, positions []UserPosition) error
}

var _ UserPositionReplacer = (*PebbleStore)(nil)

// ReplaceUserPositions makes (userID, bookID)'s position rows exactly
// positions, all or nothing: the range delete of the old rows and every new
// row go in one pebble batch committed with Sync. Each row keeps its
// UpdatedAt, a zero one included (SetUserPositionAt). A row with an empty
// SegmentID is an error and nothing is written. An empty positions clears
// the rows.
func (p *PebbleStore) ReplaceUserPositions(userID, bookID string, positions []UserPosition) error {
	if userID == "" || bookID == "" {
		return fmt.Errorf("user/book required")
	}
	b := p.db.NewBatch()
	defer func() { _ = b.Close() }()
	prefix := []byte("upos:" + userID + ":" + bookID + ":")
	upper := []byte("upos:" + userID + ":" + bookID + ":~")
	if err := b.DeleteRange(prefix, upper, nil); err != nil {
		return fmt.Errorf("replace positions %s/%s: delete range: %w", userID, bookID, err)
	}
	for _, pos := range positions {
		if pos.SegmentID == "" {
			return fmt.Errorf("replace positions %s/%s: segment required", userID, bookID)
		}
		data, err := json.Marshal(UserPosition{
			UserID: userID, BookID: bookID, SegmentID: pos.SegmentID,
			PositionSeconds: pos.PositionSeconds, UpdatedAt: pos.UpdatedAt,
		})
		if err != nil {
			return err
		}
		if err := b.Set([]byte("upos:"+userID+":"+bookID+":"+pos.SegmentID), data, nil); err != nil {
			return fmt.Errorf("replace positions %s/%s: set %s: %w", userID, bookID, pos.SegmentID, err)
		}
	}
	return b.Commit(pebble.Sync)
}

// stampFinishedAt maintains state.FinishedAt (see UserBookState) against the
// stored prev, and mutates state in place so the caller sees the stamp. Every
// writer of a UserBookState -- readstatus, the ABS handlers, merge, the iTunes
// position backfill -- goes through SetUserBookState, so this is the one
// place a finish is dated. prevErr is the error from reading prev.
//   - not Finished: no finish, the stamp is cleared.
//   - prev unreadable: the caller's value is kept, and nil stays nil. The row
//     that could not be read may already be Finished, so stamping now would
//     date an old finish as a new one, and the iTunes push would count it.
//   - still Finished: the original finish is kept, whatever the caller sent.
//     (CorrectUserBookFinish, a person giving the date, does not come here.)
//   - newly Finished, and the caller sent a stamp: the caller's is kept.
//     This is safe because anyone who read a non-Finished row, or no row,
//     got nil: every non-Finished write clears the stamp. A non-nil value
//     arriving here was therefore carried from somewhere else, either by
//     the merge carry (a loser's finish written onto a winner whose row is
//     unfinished, merge/sync_follow.go) or by the undo restore (a snapshot
//     written back over the drained row, merge/combine_journal.go). In both
//     cases it is the same finish and must not be dated as new.
//   - newly Finished with no stamp: stamped now.
//
// Two consequences, both accepted:
//   - A stale copy of a Finished state, written back after the row left
//     Finished, restores the old stamp. That finish was already counted
//     (or is counted once), so it is never counted twice. It only means a
//     re-finish in between is dated at the older time.
//   - A Finished write over an unreadable row keeps the caller's value,
//     which is usually nil. A nil-stamped finish is never counted, so that
//     finish stays uncounted until the book leaves Finished and finishes
//     again. The overwrite is logged.
func stampFinishedAt(state, prev *UserBookState, prevErr error, now time.Time) {
	if state.Status != UserBookStatusFinished {
		state.FinishedAt = nil
		return
	}
	if prevErr != nil {
		return
	}
	if prev != nil && prev.Status == UserBookStatusFinished {
		state.FinishedAt = prev.FinishedAt
		return
	}
	if state.FinishedAt != nil {
		return
	}
	finished := now
	state.FinishedAt = &finished
}

func (p *PebbleStore) SetUserBookState(state *UserBookState) error {
	return p.setUserBookState(state, false)
}

// UserBookFinishCorrector stores a finish date a person gave, over the one an
// already finished book has. SetUserBookState keeps the old date there, which
// protects it from every ordinary writer. A capability, not a Store method, so
// no other writer gets it by accident.
type UserBookFinishCorrector interface {
	CorrectUserBookFinish(state *UserBookState) error
}

var _ UserBookFinishCorrector = (*PebbleStore)(nil)

// CorrectUserBookFinish writes a Finished state with exactly state.FinishedAt.
func (p *PebbleStore) CorrectUserBookFinish(state *UserBookState) error {
	if state == nil || state.Status != UserBookStatusFinished || state.FinishedAt == nil {
		return fmt.Errorf("correct finish: a finished state with a date is required")
	}
	return p.setUserBookState(state, true)
}

func (p *PebbleStore) setUserBookState(state *UserBookState, finishGiven bool) error {
	if state == nil || state.UserID == "" || state.BookID == "" {
		return fmt.Errorf("user and book required")
	}
	now := time.Now()
	state.UpdatedAt = now
	// A prev that cannot be read is still overwritten, because a row that
	// fails to decode must stay rewritable. stampFinishedAt then keeps the
	// caller's stamp instead of dating the finish now.
	prev, prevErr := p.GetUserBookState(state.UserID, state.BookID)
	if prevErr != nil {
		playbackLog.Warn("SetUserBookState %s/%s: stored state unreadable (%v); overwriting it and keeping the caller's finish stamp", state.UserID, state.BookID, prevErr)
		prev = nil
	}
	if !finishGiven {
		stampFinishedAt(state, prev, prevErr, now)
	}
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}

	b := p.db.NewBatch()
	if err := b.Set([]byte("ubs:"+state.UserID+":"+state.BookID), data, nil); err != nil {
		b.Close()
		return err
	}
	if prevErr != nil {
		// The old status is unknown, so its index entry is too: drop every
		// status entry for this book except the one being written, or the
		// book stays listed under the status the unreadable row had.
		for _, st := range []string{UserBookStatusUnstarted, UserBookStatusInProgress, UserBookStatusFinished, UserBookStatusAbandoned} {
			if st == state.Status {
				continue
			}
			if err := b.Delete([]byte("idx:ubs:status:"+state.UserID+":"+st+":"+state.BookID), nil); err != nil {
				b.Close()
				return err
			}
		}
	}
	if prev != nil && prev.Status != "" && prev.Status != state.Status {
		if err := b.Delete([]byte("idx:ubs:status:"+state.UserID+":"+prev.Status+":"+state.BookID), nil); err != nil {
			b.Close()
			return err
		}
	}
	if state.Status != "" {
		if err := b.Set([]byte("idx:ubs:status:"+state.UserID+":"+state.Status+":"+state.BookID), []byte("1"), nil); err != nil {
			b.Close()
			return err
		}
	}
	return b.Commit(pebble.Sync)
}

// UserBookStateDeleter removes a user's user_book_state row for one book
// outright. A capability, not a Store method, so the mocks and fakes are not
// forced to grow it: its one caller is the revert of a repair that created
// the row (undo.ChangeTypeUserBookStateSet), which must leave "no row", not
// a drained row that still reads as a state.
type UserBookStateDeleter interface {
	DeleteUserBookState(userID, bookID string) error
}

var _ UserBookStateDeleter = (*PebbleStore)(nil)

// DeleteUserBookState deletes the ubs: row of (user, book) and every status
// index entry for it, by key, in one batch, so an undecodable row can be
// deleted too. Deleting a row that is not there is not an error.
func (p *PebbleStore) DeleteUserBookState(userID, bookID string) error {
	if userID == "" || bookID == "" {
		return fmt.Errorf("user and book required")
	}
	b := p.db.NewBatch()
	if err := b.Delete([]byte("ubs:"+userID+":"+bookID), nil); err != nil {
		b.Close()
		return err
	}
	for _, st := range []string{UserBookStatusUnstarted, UserBookStatusInProgress, UserBookStatusFinished, UserBookStatusAbandoned} {
		if err := b.Delete([]byte("idx:ubs:status:"+userID+":"+st+":"+bookID), nil); err != nil {
			b.Close()
			return err
		}
	}
	return b.Commit(pebble.Sync)
}

// UserBookStateLister reads every user_book_state row of one user in a single
// prefix scan. A capability, not a Store method, so the wide Store interface and
// its mocks do not grow: its callers (the per-viewer collection evaluator) resolve
// it with AsCapability and fall back to point reads when a store lacks it.
type UserBookStateLister interface {
	// ListUserBookStates returns the user's rows keyed by book id. A user's rows
	// number in the hundreds or low thousands (the books they have touched), not
	// the library, so the whole set fits in memory and one scan replaces a point
	// read per candidate book. An empty userID is an error here (the point
	// reader's answer for "" is "no row", which a caller must not read as "this
	// user has no state"). A row that does not decode is an error wrapping
	// ErrUserBookStateUndecodable, never skipped: a caller that treated the book
	// as stateless would match it under any negated or `unstarted` filter.
	//
	// ctx is the caller's request: the scan stops with ctx.Err() when it is done,
	// so a client that went away does not keep the rest of the evaluation (and
	// its slot) waiting on a scan nobody will read.
	ListUserBookStates(ctx context.Context, userID string) (map[string]*UserBookState, error)
}

var _ UserBookStateLister = (*PebbleStore)(nil)

// ListUserBookStates implements UserBookStateLister: one iterator over
// [ubs:<userID>:, prefixUpperBound). The user id is validated like
// ScanUserData's (non-empty, no ':'), because an id containing the separator
// would make the prefix read another user's rows.
func (p *PebbleStore) ListUserBookStates(ctx context.Context, userID string) (map[string]*UserBookState, error) {
	if userID == "" || strings.Contains(userID, ":") {
		return nil, fmt.Errorf("list user book states: invalid user id %q", userID)
	}
	prefix := []byte("ubs:" + userID + ":")
	out := make(map[string]*UserBookState)
	err := forEachKeyInRange(p.db, prefix, prefixUpperBound(prefix), func(k, v []byte) error {
		// Checked every 256 rows: a user's rows are few, so this is not a hot
		// loop, but it must stop for a request that is gone.
		if len(out)%256 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		bookID := string(k[len(prefix):])
		var s UserBookState
		if err := json.Unmarshal(v, &s); err != nil {
			return fmt.Errorf("%w: %s/%s: %w", ErrUserBookStateUndecodable, userID, bookID, err)
		}
		out[bookID] = &s
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (p *PebbleStore) GetUserBookState(userID, bookID string) (*UserBookState, error) {
	if userID == "" || bookID == "" {
		return nil, nil
	}
	data, closer, err := p.db.Get([]byte("ubs:" + userID + ":" + bookID))
	if err == pebble.ErrNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer closer.Close()
	var s UserBookState
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("%w: %s/%s: %w", ErrUserBookStateUndecodable, userID, bookID, err)
	}
	return &s, nil
}

func (p *PebbleStore) ListUserBookStatesByStatus(userID, status string, limit, offset int) ([]UserBookState, error) {
	if userID == "" || status == "" {
		return nil, nil
	}
	prefix := []byte("idx:ubs:status:" + userID + ":" + status + ":")
	upper := []byte("idx:ubs:status:" + userID + ":" + status + ":~")
	// A missing record (the getter's (nil, nil)) is a stale index entry and is
	// skipped. An unreadable member is NOT skipped silently: the readable
	// states come back together with an *UnreadableMembersError naming it (see
	// that type); it still occupies its slot in the page, so the limit/offset
	// window does not shift. An index-scan error is a hard failure with nil
	// rows. Until 2026-09-12 every member error was skipped and the scan's own
	// read error was never checked, so an unreadable member came back as a
	// short list.
	var out []UserBookState
	unreadable := &UnreadableMembersError{Op: "ListUserBookStatesByStatus " + userID + "/" + status}
	skipped := 0
	prefixLen := len(prefix)
	if err := forEachKeyInRange(p.db, prefix, upper, func(key, _ []byte) error {
		if limit > 0 && len(out)+unreadable.Count() >= limit {
			return errStopScan
		}
		bookID := string(key[prefixLen:])
		if skipped < offset {
			skipped++
			return nil
		}
		state, err := p.GetUserBookState(userID, bookID)
		if err != nil {
			unreadable.add(bookID, fmt.Errorf("reading state for book %s: %w", bookID, err))
			return nil
		}
		if state != nil {
			out = append(out, *state)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return out, unreadable.orNil()
}

func (p *PebbleStore) ListUserPositionsSince(userID string, t time.Time) ([]UserPosition, error) {
	if userID == "" {
		return nil, nil
	}
	prefix := []byte("upos:" + userID + ":")
	upper := []byte("upos:" + userID + ":~")
	iter, err := p.db.NewIter(&pebble.IterOptions{LowerBound: prefix, UpperBound: upper})
	if err != nil {
		return nil, err
	}
	defer iter.Close()
	var out []UserPosition
	for iter.First(); iter.Valid(); iter.Next() {
		var pos UserPosition
		if err := json.Unmarshal(iter.Value(), &pos); err != nil {
			continue
		}
		if pos.UpdatedAt.After(t) {
			out = append(out, pos)
		}
	}
	return out, nil
}

// Playback events & progress
func (p *PebbleStore) AddPlaybackEvent(event *PlaybackEvent) error {
	if event.CreatedAt.IsZero() {
		event.CreatedAt = time.Now()
	}
	event.Version = 1
	data, _ := json.Marshal(event)
	key := fmt.Sprintf("playe:%s:%d:%d", event.UserID, event.BookID, event.CreatedAt.UnixNano())
	return p.db.Set([]byte(key), data, pebble.Sync)
}

func (p *PebbleStore) ListPlaybackEvents(userID string, bookNumericID int, limit int) ([]PlaybackEvent, error) {
	prefix := []byte(fmt.Sprintf("playe:%s:%d:", userID, bookNumericID))
	iter, err := p.db.NewIter(&pebble.IterOptions{LowerBound: prefix, UpperBound: append(prefix, 0xFF)})
	if err != nil {
		return nil, err
	}
	defer iter.Close()
	var events []PlaybackEvent
	for iter.First(); iter.Valid(); iter.Next() {
		var ev PlaybackEvent
		if err := json.Unmarshal(iter.Value(), &ev); err == nil {
			events = append(events, ev)
		}
	}
	// reverse chronological and cap to limit
	for i, j := 0, len(events)-1; i < j; i, j = i+1, j-1 {
		events[i], events[j] = events[j], events[i]
	}
	if limit > 0 && len(events) > limit {
		events = events[:limit]
	}
	return events, nil
}

func (p *PebbleStore) UpdatePlaybackProgress(progress *PlaybackProgress) error {
	if progress.UpdatedAt.IsZero() {
		progress.UpdatedAt = time.Now()
	}
	progress.Version = 1
	data, _ := json.Marshal(progress)
	key := fmt.Sprintf("playp:%s:%d", progress.UserID, progress.BookID)
	return p.db.Set([]byte(key), data, pebble.Sync)
}

func (p *PebbleStore) GetPlaybackProgress(userID string, bookNumericID int) (*PlaybackProgress, error) {
	v, closer, err := p.db.Get([]byte(fmt.Sprintf("playp:%s:%d", userID, bookNumericID)))
	if err == pebble.ErrNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer closer.Close()
	var pr PlaybackProgress
	if err := json.Unmarshal(v, &pr); err != nil {
		return nil, err
	}
	return &pr, nil
}

// Stats aggregation
func (p *PebbleStore) IncrementBookPlayStats(bookNumericID int, seconds int) error {
	// increment counters stored as decimal strings
	if err := p.incrementIntKey(fmt.Sprintf("stats:book:plays:%d", bookNumericID), 1); err != nil {
		return err
	}
	return p.incrementIntKey(fmt.Sprintf("stats:book:listen_seconds:%d", bookNumericID), seconds)
}

func (p *PebbleStore) GetBookStats(bookNumericID int) (*BookStats, error) {
	playsKey := fmt.Sprintf("stats:book:plays:%d", bookNumericID)
	secsKey := fmt.Sprintf("stats:book:listen_seconds:%d", bookNumericID)
	plays, playsErr := p.readIntKey(playsKey)
	secs, secsErr := p.readIntKey(secsKey)
	// Return nil,nil when no stats have been recorded for this book (both keys absent).
	if playsErr == nil && secsErr == nil && plays == 0 && secs == 0 {
		// Check if either key actually exists (zero is a valid recorded value).
		if !p.statsKeyPresent(playsKey) && !p.statsKeyPresent(secsKey) {
			return nil, nil
		}
	}
	return &BookStats{BookID: bookNumericID, PlayCount: plays, ListenSeconds: secs, Version: 1}, nil
}

func (p *PebbleStore) IncrementUserListenStats(userID string, seconds int) error {
	return p.incrementIntKey("stats:user:listen_seconds:"+userID, seconds)
}

func (p *PebbleStore) GetUserStats(userID string) (*UserStats, error) {
	secsKey := "stats:user:listen_seconds:" + userID
	secs, _ := p.readIntKey(secsKey)
	if secs == 0 {
		if !p.statsKeyPresent(secsKey) {
			return nil, nil
		}
	}
	return &UserStats{UserID: userID, ListenSeconds: secs, Version: 1}, nil
}

// statsKeyPresent reports whether key exists. Only a clean not-found reads as
// absent; a read error reads as present, as the inline checks it replaces
// did. It closes the read's closer: the inline checks discarded it, which
// leaked a pebble iterator per present key and, now, a gate lease that makes
// Close wait out its drain timeout (pebble_gate.go).
func (p *PebbleStore) statsKeyPresent(key string) bool {
	_, closer, err := p.db.Get([]byte(key))
	if err != nil {
		return err != pebble.ErrNotFound
	}
	_ = closer.Close()
	return true
}

func (p *PebbleStore) readIntKey(key string) (int, error) {
	v, closer, err := p.db.Get([]byte(key))
	if err == pebble.ErrNotFound {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer closer.Close()
	return strconv.Atoi(string(v))
}

func (p *PebbleStore) incrementIntKey(key string, delta int) error {
	cur, _ := p.readIntKey(key)
	cur += delta
	return p.db.Set([]byte(key), []byte(strconv.Itoa(cur)), pebble.Sync)
}
