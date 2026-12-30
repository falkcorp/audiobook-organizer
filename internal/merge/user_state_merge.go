// file: internal/merge/user_state_merge.go
// guid: 9b1f6c2e-4d7a-4e83-a5c9-2f8e0d3b7a61

package merge

import (
	"slices"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// The per-user conflict rule for a merge (owner requirement, 2026-09-26).
//
// When a book is merged away, every piece of a user's state on it ends up on
// the surviving book and none is lost. When BOTH books carry state for one
// user, the two are combined field by field:
//
//   - finished is sticky: if either side is Finished, the result is Finished
//     (status, FinishedAt and ProgressPct come from the finished side; from
//     the more recent side when both are finished, the survivor on a tie);
//   - otherwise the side with the newest lastUpdate wins the position: its
//     upos rows, LastSegmentID, ProgressPct and status.
//     lastUpdate is what the ABS surface reports (item.go: the latest upos
//     UpdatedAt), falling back to the state's LastActivityAt for a side with
//     no position rows. A tie goes to the survivor, and a side with no
//     position rows never takes the position from one that has them;
//   - listened time (TotalListenedSeconds) is the LARGER of the two, never
//     the sum and never just the newer side's (owner decision 2026-10-05:
//     combining copies, the farther-ahead counter wins). Taking the newer
//     side's let a short fresh listen on one copy (200s) wipe out hours
//     listened on the other (5000s);
//   - last played (LastActivityAt) is the later of the two;
//   - HideFromContinueListening is kept if either side has it;
//   - the reset tombstone (ProgressResetAt) is the later of the two and the
//     discarded positions (ProgressResetPositions) are the union, newest kept,
//     so offline replay cannot resurrect a position the user reset on either
//     copy;
//   - the rating is combined on its own (database.CombineRatings): it is not
//     listening, so a side that holds only a rating never takes the position
//     or status, and never loses its rating to the side that does.
//
// The previous rule was "furthest ProgressPct wins", which let an old,
// abandoned listen on one copy overwrite where the user actually is on the
// other.
//
// Bookmarks are not part of this rule: they are keyed by time, so the two
// sides' sets are unioned (bookmark_copy.go). For the same reason
// hasCarryableState does not look at them: it is a per-row test of the
// state and positions a follow merges. Whether a BOOK still holds bookmarks
// no live book has (the test a hard delete needs) is answered at book level
// by UserStateProbe.Has (owedBookmarks).
//
// Chapter / split-part merges (followSlice) deliberately do NOT apply the
// sticky-finished half: finishing chapter 2 is not finishing the book.

// hasCarryableState reports whether a (state, positions) pair holds anything a
// merge must carry. A state drained by an earlier follow (status cleared, no
// progress, not hidden) is NOT carryable: it is the residue of a move that
// already happened, and treating it as live state would let a replayed follow
// overwrite the survivor with an empty row whose LastActivityAt is newer.
func hasCarryableState(st *database.UserBookState, positions []database.UserPosition) bool {
	return hasListening(st, positions) || ratingOf(st).Rated()
}

// hasListening is hasCarryableState without the rating.
func hasListening(st *database.UserBookState, positions []database.UserPosition) bool {
	if len(positions) > 0 {
		return true
	}
	if st == nil {
		return false
	}
	return st.Status != "" || st.ProgressPct != 0 || st.TotalListenedSeconds != 0 ||
		st.LastSegmentID != "" || st.HideFromContinueListening
}

func ratingOf(st *database.UserBookState) *database.UserRating {
	if st == nil {
		return nil
	}
	return st.Rating
}

// lastUpdate is a side's recency for the "newest wins" half of the rule.
func lastUpdate(st *database.UserBookState, positions []database.UserPosition) time.Time {
	var t time.Time
	if st != nil {
		t = st.LastActivityAt
	}
	for i := range positions {
		if positions[i].UpdatedAt.After(t) {
			t = positions[i].UpdatedAt
		}
	}
	return t
}

// userStateSide is one book's state for one user.
type userStateSide struct {
	state     *database.UserBookState
	positions []database.UserPosition
}

// userStateMergePlan is what applying the rule to one user produced.
type userStateMergePlan struct {
	// state is the survivor's new state row, or nil when there is no state row
	// on either side (positions only).
	state *database.UserBookState
	// loserPositionsWin: the loser's upos rows are written onto the survivor.
	loserPositionsWin bool
	// loserFinished: the loser side was finished, so its iTunes play-count
	// mark is carried (carryPlayCountMark only ever moves a later mark).
	loserFinished bool
}

func isFinished(st *database.UserBookState) bool {
	return st != nil && st.Status == database.UserBookStatusFinished
}

// planUserStateMerge applies the rule. loser must be carryable (the caller
// checked); winner may be empty.
func planUserStateMerge(userID, winnerBookID string, loser, winner userStateSide) userStateMergePlan {
	plan := planListeningMerge(userID, winnerBookID, loser, winner)
	if plan.state != nil {
		plan.state.Rating = database.CombineRatings(ratingOf(winner.state), ratingOf(loser.state))
	}
	return plan
}

func planListeningMerge(userID, winnerBookID string, loser, winner userStateSide) userStateMergePlan {
	plan := userStateMergePlan{loserFinished: isFinished(loser.state)}
	if !hasListening(loser.state, loser.positions) {
		// Only a rating to carry: the survivor's listening stays as it is.
		kept := loser.state
		if winner.state != nil {
			kept = winner.state
		}
		if kept != nil {
			st := *kept
			st.UserID, st.BookID = userID, winnerBookID
			plan.state = &st
		}
		return plan
	}
	if !hasListening(winner.state, winner.positions) {
		// Nothing on the survivor worth keeping: the loser's state moves over
		// whole, preserving its FinishedAt (SetUserBookState keeps a caller's
		// stamp).
		plan.loserPositionsWin = true
		if loser.state != nil {
			carried := *loser.state
			carried.UserID = userID
			carried.BookID = winnerBookID
			plan.state = &carried
		}
		return plan
	}

	// The position and every position-linked field (status, progress %,
	// segment) come from ONE side, so the result never pairs
	// one copy's progress with the other copy's currentTime. That side is the
	// newer one, except that a side with no upos rows cannot take the position
	// from a side that has them (a state-only row, e.g. after a reset on that
	// copy, carries no currentTime to win with; its reset tombstone is still
	// unioned below, which is what keeps offline replay from resurrecting the
	// discarded position).
	loserNewer := lastUpdate(loser.state, loser.positions).After(lastUpdate(winner.state, winner.positions))
	loserWins := loserNewer && (len(loser.positions) > 0 || len(winner.positions) == 0)
	plan.loserPositionsWin = loserWins && len(loser.positions) > 0

	newer, older := winner.state, loser.state
	if loserWins {
		newer, older = loser.state, winner.state
	}
	if newer == nil && older == nil {
		return plan
	}

	// Base: the survivor's own row when it has one (so any field this rule
	// does not name stays the survivor's), else the loser's.
	var merged database.UserBookState
	if winner.state != nil {
		merged = *winner.state
	} else {
		merged = *loser.state
	}
	merged.UserID = userID
	merged.BookID = winnerBookID

	// Position-linked fields and status from the newer side that has a row.
	posSrc := newer
	if posSrc == nil {
		posSrc = older
	}
	merged.Status = posSrc.Status
	merged.StatusManual = posSrc.StatusManual
	merged.ProgressPct = posSrc.ProgressPct
	merged.LastSegmentID = posSrc.LastSegmentID
	merged.FinishedAt = posSrc.FinishedAt
	// Listened time is the larger counter, whichever side won the position.
	merged.TotalListenedSeconds = 0
	for _, s := range []*database.UserBookState{loser.state, winner.state} {
		if s != nil && s.TotalListenedSeconds > merged.TotalListenedSeconds {
			merged.TotalListenedSeconds = s.TotalListenedSeconds
		}
	}

	// Finished is sticky.
	var fin *database.UserBookState
	switch {
	case isFinished(newer):
		fin = newer
	case isFinished(older):
		fin = older
	}
	if fin != nil {
		merged.Status = database.UserBookStatusFinished
		merged.StatusManual = fin.StatusManual
		merged.FinishedAt = fin.FinishedAt
		merged.ProgressPct = fin.ProgressPct
	}

	// Last played = max; hide = OR; reset tombstone = max, union of positions.
	for _, s := range []*database.UserBookState{loser.state, winner.state} {
		if s == nil {
			continue
		}
		if s.LastActivityAt.After(merged.LastActivityAt) {
			merged.LastActivityAt = s.LastActivityAt
		}
		if s.HideFromContinueListening {
			merged.HideFromContinueListening = true
		}
		if s.ProgressResetAt != nil && (merged.ProgressResetAt == nil || s.ProgressResetAt.After(*merged.ProgressResetAt)) {
			t := *s.ProgressResetAt
			merged.ProgressResetAt = &t
		}
	}
	merged.ProgressResetPositions = unionResetPositions(older, newer)
	plan.state = &merged
	return plan
}

// UserStateSide is one account's listening state on one book, for
// CombineUserStates: its ubs: row (nil when it has none) and its upos: rows.
type UserStateSide struct {
	State     *database.UserBookState
	Positions []database.UserPosition
}

// UserStateCombination is what CombineUserStates decided.
type UserStateCombination struct {
	// Carry is false when the absorbed side holds nothing a merge must carry
	// (no positions, and a state row that is absent or drained): the kept side
	// stays exactly as it is and State and PositionsFromAbsorbed are unset.
	Carry bool
	// State is the kept account's new ubs: row (its UserID is the kept
	// account's), or nil when neither side has a state row.
	State *database.UserBookState
	// PositionsFromAbsorbed: the absorbed side's upos: rows replace the kept
	// side's (each keeping its UpdatedAt). When false the kept side's rows stay.
	PositionsFromAbsorbed bool
}

// CombineUserStates applies the per-user conflict rule of this file (finished
// is sticky, newest position wins and a tie goes to the kept side, listened
// time is the larger, last played is the later, hide is OR'd, reset
// tombstones are unioned) to two ACCOUNTS' state on one book, for the admin
// user merge: keepUserID is the account that survives, absorbed is the one
// folded into it. It is the same rule a book merge applies to two BOOKS' state
// for one user; planUserStateMerge takes the books' roles (loser, winner), so
// the absorbed account plays the loser and the kept account the winner, and
// the result is written under keepUserID and bookID. A pure function: it reads
// and writes nothing.
func CombineUserStates(keepUserID, bookID string, absorbed, kept UserStateSide) UserStateCombination {
	if !hasCarryableState(absorbed.State, absorbed.Positions) {
		return UserStateCombination{}
	}
	plan := planUserStateMerge(keepUserID, bookID,
		userStateSide{state: absorbed.State, positions: absorbed.Positions},
		userStateSide{state: kept.State, positions: kept.Positions})
	return UserStateCombination{Carry: true, State: plan.state, PositionsFromAbsorbed: plan.loserPositionsWin}
}

// unionResetPositions unions the given sides' discarded positions in order
// (oldest side first, so the newest resets sort last), and keeps the newest
// database.MaxProgressResetPositions (the store's own bound). A nil side is
// skipped.
func unionResetPositions(sides ...*database.UserBookState) []float64 {
	var out []float64
	for _, s := range sides {
		if s == nil {
			continue
		}
		for _, p := range s.ProgressResetPositions {
			if !slices.Contains(out, p) {
				out = append(out, p)
			}
		}
	}
	if len(out) > database.MaxProgressResetPositions {
		out = out[len(out)-database.MaxProgressResetPositions:]
	}
	return out
}

// drainedUserState neutralizes a loser row in place after its state moved.
// database.UserBookStateDeleter (PebbleStore.DeleteUserBookState, in
// pebble_store_playback.go) removes a row outright, but this follow does not
// use it: it clears the row instead, and an empty Status also removes the row
// from the ubs status index (PebbleStore.SetUserBookState), which keeps a
// merged-away book out of "in progress" listings. The hide flag is cleared
// too: it has been OR'd onto the survivor, and leaving it would make the row
// look carryable to the next follow (hasCarryableState). So is the rating.
func drainedUserState(st database.UserBookState) *database.UserBookState {
	st.Status = ""
	st.StatusManual = false
	st.ProgressPct = 0
	st.TotalListenedSeconds = 0
	st.LastSegmentID = ""
	st.HideFromContinueListening = false
	st.Rating = nil
	return &st
}

// carryPosition writes one carried position onto bookID keeping its
// UpdatedAt when the store can (database.UserPositionTimestampWriter), so the
// survivor's lastUpdate stays the user's real last listen, not the merge time.
func carryPosition(db userPositionStore, userID, bookID string, p database.UserPosition) error {
	if w, ok := database.AsCapability[database.UserPositionTimestampWriter](db); ok {
		return w.SetUserPositionAt(userID, bookID, p.SegmentID, p.PositionSeconds, p.UpdatedAt)
	}
	return db.SetUserPosition(userID, bookID, p.SegmentID, p.PositionSeconds)
}

// sortPositionsOldestFirst orders positions so that writing them in order
// leaves the side's latest position as the survivor's latest:
// SetUserPosition stamps UpdatedAt=now, and LatestPosition picks the newest.
func sortPositionsOldestFirst(positions []database.UserPosition) []database.UserPosition {
	out := slices.Clone(positions)
	slices.SortStableFunc(out, func(a, b database.UserPosition) int { return a.UpdatedAt.Compare(b.UpdatedAt) })
	return out
}
