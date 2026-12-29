// file: internal/merge/timeline.go
// guid: 510e64bd-4537-4380-9f62-35e0d271b6e9

package merge

import (
	"cmp"
	"errors"
	"fmt"
	"slices"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/syncapi/progress"
)

// Timeline maps a place in a book's audio from before files were added to it
// to the same place after. A listening position, a bookmark and a chapter are
// seconds from the start of the whole book, so a disc added in front of the
// others moves all of them.
type Timeline struct {
	files []timelineFile
	moved bool
}

type timelineFile struct{ start, end, newStart float64 }

// NewTimeline compares a book's rows before and after files were added. Rows
// are matched by id, in play order. known is false when a length that decides
// a new place is unknown.
func NewTimeline(before, after []database.BookFile) (t Timeline, known bool) {
	before, after = slices.Clone(before), slices.Clone(after)
	database.SortBookFilesForPlay(before)
	database.SortBookFilesForPlay(after)
	known = true
	starts := make(map[string]float64, len(after))
	unknownFrom := make(map[string]bool, len(after))
	at, sure := 0.0, true
	for i := range after {
		starts[after[i].ID], unknownFrom[after[i].ID] = at, !sure
		sec, ok := after[i].DurationSec()
		at, sure = at+float64(sec), sure && ok
	}
	at, sure = 0, true
	for i := range before {
		sec, ok := before[i].DurationSec()
		// A file nothing was put in front of stays where it is, even when a
		// length before it is unknown.
		if i >= len(after) || before[i].ID != after[i].ID {
			t.moved = true
			known = known && sure && !unknownFrom[before[i].ID]
		}
		t.files = append(t.files, timelineFile{start: at, end: at + float64(sec), newStart: starts[before[i].ID]})
		at, sure = at+float64(sec), sure && ok
	}
	return t, known
}

// Moved reports whether any file has something new in front of it.
func (t Timeline) Moved() bool { return t.moved }

// At is where sec is now. A time past the end stays with the last file.
func (t Timeline) At(sec float64) float64 {
	for i, f := range t.files {
		if sec < f.end || i == len(t.files)-1 {
			return sec - f.start + f.newStart
		}
	}
	return sec
}

// End is At for the end of a stretch: the end of a file stays with that file
// and is not the start of the next.
func (t Timeline) End(sec float64) float64 {
	for i, f := range t.files {
		if sec <= f.end || i == len(t.files)-1 {
			return sec - f.start + f.newStart
		}
	}
	return sec
}

// MoveTimeline moves every user's listening position and bookmarks on bookID
// along t. Call it once, after the book's rows are written: it cannot tell a
// position that was moved already. The caller holds no user-state stripe.
//
// A user whose state cannot be moved does not stop the others.
func MoveTimeline(db UserProgressMerger, bookID string, t Timeline) error {
	if !t.moved {
		return nil
	}
	users, err := db.ListUsers()
	if err != nil {
		return fmt.Errorf("list users: %w", err)
	}
	syncID := ""
	if ids := database.AsSyncIdentityStore(db); ids != nil {
		if syncID, _, err = ids.GetSyncIDForBook(bookID); err != nil {
			return fmt.Errorf("read sync id of %s: %w", bookID, err)
		}
	}
	var errs []error
	for _, u := range users {
		if u.ID == "" {
			continue
		}
		if err := movePositions(db, u.ID, bookID, t); err != nil {
			errs = append(errs, fmt.Errorf("positions of user %s: %w", u.ID, err))
		}
		if err := moveBookmarks(db, u.ID, syncID, t); err != nil {
			errs = append(errs, fmt.Errorf("bookmarks of user %s: %w", u.ID, err))
		}
	}
	return errors.Join(errs...)
}

func movePositions(db userPositionStore, userID, bookID string, t Timeline) error {
	defer database.LockUserBookState(userID, bookID)()
	positions, err := db.ListUserPositionsForBook(userID, bookID)
	if err != nil {
		return err
	}
	for _, p := range sortPositionsOldestFirst(positions) {
		if p.PositionSeconds <= 0 {
			continue // not started
		}
		p.PositionSeconds = t.At(p.PositionSeconds)
		if err := carryPosition(db, userID, bookID, p); err != nil {
			return err
		}
	}
	return nil
}

// moveBookmarks goes from the latest bookmark to the first: files are only ever
// added, so a new place is never before the old one and is free by then.
func moveBookmarks(db any, userID, syncID string, t Timeline) error {
	bs, copier := database.AsBookmarkStore(db), database.AsBookmarkCopier(db)
	if bs == nil || copier == nil || syncID == "" {
		return nil
	}
	marks, err := bs.ListBookmarks(userID, syncID)
	if err != nil {
		return err
	}
	slices.SortFunc(marks, func(a, b progress.Bookmark) int { return cmp.Compare(b.TimeSec, a.TimeSec) })
	for _, m := range marks {
		old := m.TimeSec
		m.TimeSec = t.At(old)
		if progress.CanonicalTimeKey(m.TimeSec) == progress.CanonicalTimeKey(old) {
			continue
		}
		if _, err := copier.CopyBookmarkIfAbsent(m); err != nil {
			return err
		}
		if err := bs.DeleteBookmark(userID, syncID, old); err != nil {
			return err
		}
	}
	return nil
}
