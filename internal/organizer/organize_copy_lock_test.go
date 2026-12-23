// file: internal/organizer/organize_copy_lock_test.go
// guid: 5d2a8c41-7e3b-4f90-b6a1-2c9e4d7f8a13

package organizer

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/falkcorp/mediacore/tasks/taskstest"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/scanlock"
)

// copyHeldStore records, for every CreateBook, whether the new row's id was
// held (its core ref in the run's table and its scan lock).
type copyHeldStore struct {
	*database.PebbleStore
	run context.Context

	mu      sync.Mutex
	created []struct {
		id         string
		core, scan bool
	}
}

func (s *copyHeldStore) CreateBook(b *database.Book) (*database.Book, error) {
	var core, scan bool
	if b.ID != "" {
		rel, free, err := booklock.TryCore(s.run, b.ID)
		if err == nil && free {
			rel()
		}
		core = err == nil && !free
		if h, free := scanlock.Books.TryLockSet([]string{b.ID}); free {
			h.Release()
		} else {
			scan = true
		}
	}
	s.mu.Lock()
	s.created = append(s.created, struct {
		id         string
		core, scan bool
	}{b.ID, core, scan})
	s.mu.Unlock()
	return s.PebbleStore.CreateBook(b)
}

// A batch organize that locks its books (library.organize, and the scan's
// auto-organize hook) creates the organized copy under an id it minted and
// held with the book before the copy existed: the copy's row and the ident:
// rows CreateBook stages with it are written under the copy's own lock.
func TestOrganizeCopyLock_TheCopyIsHeldBeforeItIsCreated(t *testing.T) {
	fx := newFolderScopeFixture(t, "a")
	run := taskstest.NewFakeRun(t.Context(), "books.library.organize").RC().Context()
	s := &copyHeldStore{PebbleStore: fx.store, run: run}
	scope := fx.dirs["a"]
	stats, err := NewService(s).PerformOrganizeStats(run, &Request{FolderPath: &scope, LockBooksAgainstScan: true}, logger.New("test"))
	require.NoError(t, err)
	require.Equal(t, 1, stats.Organized, "the fixture book was not organized into a copy")
	require.Len(t, s.created, 1, "the organize created no copy")
	c := s.created[0]
	require.NotEmpty(t, c.id, "the copy was created with no id of its own: it was not held before it existed")
	require.True(t, c.core, "the copy %s was created without its core ref held", c.id)
	require.True(t, c.scan, "the copy %s was created without its scan lock held", c.id)
	got, err := fx.store.GetBookByID(c.id)
	require.NoError(t, err)
	require.NotNil(t, got, "the held id is not the id the copy was created under")
	require.Zero(t, scanlock.Books.Held())
}

// The batch lock set holds the book's version group: the copy's primary
// hand-off rewrites the members' flags, and with them their ident: rows.
func TestOrganizeCopyLock_TheBatchLockSetHoldsTheVersionGroup(t *testing.T) {
	fx := newFolderScopeFixture(t, "a")
	gid := "vg-copy-lock"
	other, err := fx.store.CreateBook(&database.Book{Title: "Title a", FilePath: "/elsewhere/a.mp3", VersionGroupID: &gid})
	require.NoError(t, err)
	_, err = fx.store.ModifyBook(fx.books["a"], func(b *database.Book) error { b.VersionGroupID = &gid; return nil })
	require.NoError(t, err)
	book, err := fx.store.GetBookByID(fx.books["a"])
	require.NoError(t, err)

	got, err := fx.svc.batchLockSet(book, "copy-id")
	require.NoError(t, err)
	require.ElementsMatch(t, []string{book.ID, other.ID, "copy-id"}, got)
}

// groupErrStore fails every version group read.
type groupErrStore struct{ *database.PebbleStore }

func (s groupErrStore) GetBooksByVersionGroup(string) ([]database.Book, error) {
	return nil, errors.New("pebble: closed")
}

// A book whose version group cannot be read has no lock set: it is counted a
// failure, not skipped as busy for the next organize, and nothing is written.
func TestOrganizeCopyLock_AnUnreadableGroupIsAFailureNotABusySkip(t *testing.T) {
	fx := newFolderScopeFixture(t, "a")
	gid := "vg-unreadable"
	_, err := fx.store.ModifyBook(fx.books["a"], func(b *database.Book) error { b.VersionGroupID = &gid; return nil })
	require.NoError(t, err)
	before := fx.bookCount(t)
	scope := fx.dirs["a"]
	stats, err := NewService(groupErrStore{fx.store}).PerformOrganizeStats(t.Context(),
		&Request{FolderPath: &scope, LockBooksAgainstScan: true}, logger.New("test"))
	// Every book attempted failed, so the run reports failure (a busy skip
	// would not).
	require.ErrorContains(t, err, "organize failed for all 1 books")
	require.NotNil(t, stats)
	require.Equal(t, 1, stats.Failed)
	require.Zero(t, stats.Skipped)
	require.Zero(t, stats.Organized)
	require.Equal(t, before, fx.bookCount(t))
}
