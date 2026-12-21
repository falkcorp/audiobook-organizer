// file: internal/repairs/book_locks.go
// guid: 38a0982b-8983-4674-b00b-37774c2b0594

package repairs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/mediacore/tasks"
)

func (w *Writer) trackBooks(fixer string, tracker *booklock.Tracker) {
	check := func(id string) error {
		if tracker.Holds(id) {
			return nil
		}
		w.log.Warn("fixer %s refused unlocked book %s", logger.SanitizeLogValue(fixer), logger.SanitizeLogValue(id))
		return fmt.Errorf("%w: fixer %s, book %s: %w", ErrRetryLater, fixer, id, booklock.ErrNotHeld)
	}
	w.bookCheck.Store(&check)
}

func (w *Writer) checkBook(id string) error {
	if check := w.bookCheck.Load(); check != nil && id != "" {
		return (*check)(id)
	}
	return nil
}

// CheckBooks preflights the entire write set of a direct store helper.
func CheckBooks(w *Writer, ids ...string) error {
	for _, id := range ids {
		if err := w.checkBook(id); err != nil {
			return err
		}
	}
	return nil
}

// BeatBooks checks the helper's books before renewing the write lease.
func BeatBooks(w *Writer, what string, ids ...string) error {
	if err := CheckBooks(w, ids...); err != nil {
		return err
	}
	return w.Beat(what)
}

type versionGroups interface {
	GetBooksByVersionGroup(string) ([]database.Book, error)
}

// lockSet expands each distinct group once. The production guard is the
// library store. Small guard-only stores have no version-group index.
func lockSet(guard GuardReader, ids []string) ([]string, error) {
	set := booklock.Set(ids...)
	groups, ok := guard.(versionGroups)
	if !ok {
		return set, nil
	}
	seen := map[string]bool{}
	for _, id := range set {
		b, err := guard.GetBookByID(id)
		if err != nil {
			return nil, fmt.Errorf("read book %s for locking: %w", id, err)
		}
		if b == nil || b.VersionGroupID == nil || *b.VersionGroupID == "" || seen[*b.VersionGroupID] {
			continue
		}
		gid := *b.VersionGroupID
		seen[gid] = true
		members, err := groups.GetBooksByVersionGroup(gid)
		if err != nil {
			return nil, fmt.Errorf("read version group %s for locking: %w", gid, err)
		}
		for _, m := range members {
			set = append(set, m.ID)
		}
	}
	return booklock.Set(set...), nil
}

// lockedReplan transfers the hold to the caller only on success. Never
// acquire a second set while holding the first. Recheck membership after
// waiting, including when the row's own IDs did not change.
func lockedReplan(ctx context.Context, tracker *booklock.Tracker, f Fixer, params json.RawMessage, planned Row, deps ApplyDeps, owner bool, reporter Reporter) (Row, func(), RowResult) {
	fail := func(outcome, skip string, err error) (Row, func(), RowResult) {
		return Row{}, nil, RowResult{RowID: planned.RowID, Outcome: outcome, Skipped: skip, Error: err.Error()}
	}
	ids := slices.Clone(planned.BookIDs)
	set, err := lockSet(deps.Guard, ids)
	if err != nil {
		return fail(OutcomeGuarded, SkipGuardUnreadable, err)
	}
	var release func()
	defer func() {
		if release != nil {
			release()
		}
	}()
	for attempt := 0; ; attempt++ {
		release, err = tracker.Hold(ctx, set...)
		if err != nil {
			if ctx.Err() != nil {
				return fail(OutcomeCanceledSkip, "", err)
			}
			// Older stored native plans have fixed ExclusiveRefs. Core refuses
			// expansion beyond those subjects. A new plan can take the full set.
			if errors.Is(err, tasks.ErrNestedLockNotHeld) {
				return fail(OutcomeChangedSincePlan, "", err)
			}
			return fail(OutcomeRetryLater, "", err)
		}
		if kind, why, err := GuardRowBooksFor(f, deps.Guard, deps.Tags, deps.Series, deps.paths, planned, nil, owner); err != nil {
			return fail(OutcomeGuarded, SkipGuardUnreadable, err)
		} else if kind != "" {
			return fail(OutcomeGuarded, kind, errors.New(why))
		}
		fresh, err := f.Replan(ctx, params, planned, reporter)
		if err != nil {
			return fail(OutcomeFailed, "", fmt.Errorf("replan: %w", err))
		}
		if fresh.RowID != planned.RowID {
			return fail(OutcomeFailed, "", fmt.Errorf("replan returned row %q for %q", fresh.RowID, planned.RowID))
		}
		extra := newIDs(ids, fresh.BookIDs)
		ids = append(ids, extra...)
		expanded, err := lockSet(deps.Guard, ids)
		if err != nil {
			return fail(OutcomeGuarded, SkipGuardUnreadable, err)
		}
		if len(extra) == 0 && len(newIDs(set, expanded)) == 0 {
			done := release
			release = nil
			return fresh, done, RowResult{}
		}
		if attempt != 0 {
			return fail(OutcomeChangedSincePlan, "", errors.New("book set grew twice during replan"))
		}
		release()
		release = nil
		set = booklock.Set(append(set, expanded...)...)
	}
}
