// file: internal/scheduler/ident_dirty.go
// guid: 384c76df-b5f3-476c-b220-931110ac4043

// Package scheduler holds what outlived HEAD's task scheduler, which core's
// replaced: the metadata upgrade kind (extra_ops.go, kinds_t7.go,
// books_tasklists.go) and the identification schedule's idle gate. When each
// kind fires is declared in internal/books (scheduleDecls).
package scheduler

import (
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// identDirtyPager is the store capability the identification schedule's gate
// reads (database.PebbleStore.IdentDirtyPage).
type identDirtyPager interface {
	IdentDirtyPage(after string, limit int) ([]database.IdentDirtyEntry, error)
}

// IdentDirtySetNonEmpty reports whether the identification dirty set of store
// (any: the capability is found by database.AsCapability) holds at least one
// book: one key read. A store that does not expose the set (not Pebble-backed)
// answers true: the gate cannot tell, so the run starts and refuses with the
// reason, visibly in its log, rather than the schedule skipping in silence
// forever. No store answers false. It backs the books module's schedule
// (internal/server's identificationPending).
func IdentDirtySetNonEmpty(store any) (bool, error) {
	if store == nil {
		return false, nil
	}
	pager, ok := database.AsCapability[identDirtyPager](store)
	if !ok {
		return true, nil
	}
	page, err := pager.IdentDirtyPage("", 1)
	if err != nil {
		return false, err
	}
	return len(page) > 0, nil
}
