// file: internal/booklock/groups.go
// guid: b656b49a-61d6-484d-913f-b2e711c961f2

package booklock

import (
	"context"
	"slices"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// GroupReader resolves members that a primary handoff can update.
type GroupReader interface {
	GetBookByID(string) (*database.Book, error)
	GetBooksByVersionGroup(string) ([]database.Book, error)
}

// HoldGroups includes the version groups of the requested books. Read the
// membership again under the hold. A newly discovered member requires a
// restart, since extending a held set in place could deadlock.
func HoldGroups(ctx context.Context, store GroupReader, ids ...string) (func(), error) {
	roots := Set(ids...)
	set := roots
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		release, err := Hold(ctx, set...)
		if err != nil {
			return nil, err
		}
		extra, err := groupMembers(store, roots)
		if err != nil {
			release()
			return nil, err
		}
		next := Set(append(slices.Clone(set), extra...)...)
		if len(next) == len(set) {
			return release, nil
		}
		release()
		set = next
	}
}

func groupMembers(store GroupReader, roots []string) ([]string, error) {
	seen := map[string]bool{}
	var ids []string
	for _, id := range roots {
		b, err := store.GetBookByID(id)
		if err != nil {
			return nil, err
		}
		if b == nil || b.VersionGroupID == nil {
			continue
		}
		gid := *b.VersionGroupID
		if gid == "" || seen[gid] {
			continue
		}
		seen[gid] = true
		members, err := store.GetBooksByVersionGroup(gid)
		if err != nil {
			return nil, err
		}
		for _, member := range members {
			ids = append(ids, member.ID)
		}
	}
	return ids, nil
}
