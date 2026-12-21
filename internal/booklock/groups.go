// file: internal/booklock/groups.go
// guid: 229bdfdd-6c2b-4b9e-a5d1-3a9e43bb5eb2

package booklock

import (
	"context"
	"errors"
	"fmt"
	"slices"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// MaxVersionGroup caps the version group a unit locks with its book, as the
// scanner caps its own (scanner.scanLockMaxGroup): a group past it is bad
// data, and the book is locked alone.
const MaxVersionGroup = 32

// GroupReader is the two reads that expand a book to its version group.
type GroupReader interface {
	GetBookByID(id string) (*database.Book, error)
	GetBooksByVersionGroup(groupID string) ([]database.Book, error)
}

// WithVersionGroups returns ids plus every member of each one's version group,
// as a Set. A merge, a soft-delete or a primary hand-off writes the members of
// the group too, so they are part of the unit. A book that is gone adds
// nothing (the caller's re-read under the lock skips it); a group larger than
// MaxVersionGroup adds nothing. A read error is returned: a set built without
// the group would let the unit write members it never locked.
func WithVersionGroups(r GroupReader, ids ...string) ([]string, error) {
	set := Set(ids...)
	if r == nil {
		return set, nil
	}
	seen := map[string]bool{}
	out := set
	for _, id := range set {
		b, err := r.GetBookByID(id)
		if err != nil {
			return nil, fmt.Errorf("read book %s for locking: %w", id, err)
		}
		if b == nil || b.VersionGroupID == nil || *b.VersionGroupID == "" || seen[*b.VersionGroupID] {
			continue
		}
		gid := *b.VersionGroupID
		seen[gid] = true
		members, err := r.GetBooksByVersionGroup(gid)
		if err != nil {
			return nil, fmt.Errorf("read version group %s for locking: %w", gid, err)
		}
		if len(members) > MaxVersionGroup {
			continue
		}
		for _, m := range members {
			out = append(out, m.ID)
		}
	}
	return Set(out...), nil
}

// HoldFunc is Hold's shape: lock every book in ids at once, or fail.
type HoldFunc func(ctx context.Context, ids ...string) (release func(), err error)

// ErrSetUnstable is a unit whose book set kept growing while it waited for
// its locks: another writer kept regrouping its books. The unit is not done;
// a later run picks it up.
var ErrSetUnstable = errors.New("booklock: the unit's book set kept growing while it waited")

// maxStableAttempts bounds HoldStable's release-and-grow loop.
const maxStableAttempts = 4

// HoldStable holds the books want names and then asks want again with them
// held, because the set can change while the unit waits (a merge regroups a
// book, a version group gains a member). When the second answer names a book
// not held, it releases everything and holds the larger set, then asks again:
// a unit never takes a second set while it holds the first. It returns the
// release and the set held. want is called with nothing held the first time
// and with the set held after that; it must not take locks itself.
//
// It calls Hold directly rather than through HoldStableWith: the job write
// oracle (internal/maintenance/jobs) follows static calls, and a hold passed as
// a function value would leave every caller's lock call unresolved.
func HoldStable(ctx context.Context, want func() ([]string, error)) (release func(), held []string, err error) {
	set, err := want()
	if err != nil {
		return nil, nil, err
	}
	set = Set(set...)
	for attempt := 0; attempt < maxStableAttempts; attempt++ {
		rel, err := Hold(ctx, set...)
		if err != nil {
			return nil, nil, err
		}
		grown, done, err := settle(set, rel, want)
		if err != nil {
			return nil, nil, err
		}
		if done {
			return rel, set, nil
		}
		set = grown
	}
	return nil, nil, ErrSetUnstable
}

// settle asks want again with set held. done reports set already covers the
// answer (keep the hold); otherwise the hold is released and grown is the
// larger set to hold next. On error the hold is released.
func settle(set []string, rel func(), want func() ([]string, error)) (grown []string, done bool, err error) {
	again, err := want()
	if err != nil {
		rel()
		return nil, false, err
	}
	grown = Set(append(append([]string(nil), set...), again...)...)
	if len(grown) == len(set) {
		return nil, true, nil
	}
	rel()
	return grown, false, nil
}

// HoldStableWith is HoldStable over a given hold function (the engine passes
// the run's locker; tests pass a recorder).
func HoldStableWith(ctx context.Context, hold HoldFunc, want func() ([]string, error)) (release func(), held []string, err error) {
	set, err := want()
	if err != nil {
		return nil, nil, err
	}
	set = Set(set...)
	for attempt := 0; attempt < maxStableAttempts; attempt++ {
		rel, err := hold(ctx, set...)
		if err != nil {
			return nil, nil, err
		}
		grown, done, err := settle(set, rel, want)
		if err != nil {
			return nil, nil, err
		}
		if done {
			return rel, set, nil
		}
		set = grown
	}
	return nil, nil, ErrSetUnstable
}

// Covers reports whether every id (blanks ignored) is in held, a Set.
func Covers(held []string, ids ...string) bool {
	for _, id := range ids {
		if _, ok := slices.BinarySearch(held, id); id != "" && !ok {
			return false
		}
	}
	return true
}

// HoldGroups holds ids plus their version groups (WithVersionGroups), and
// re-expands under the hold: a member that joined while it waited releases and
// re-holds the larger set (HoldStable), since extending a held set in place
// could deadlock.
func HoldGroups(ctx context.Context, store GroupReader, ids ...string) (func(), error) {
	release, _, err := HoldStable(ctx, func() ([]string, error) {
		return WithVersionGroups(store, ids...)
	})
	return release, err
}
