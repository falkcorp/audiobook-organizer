// file: internal/organizer/organize_copy_lock_test.go
// guid: 5d2a8c41-7e3b-4f90-b6a1-2c9e4d7f8a13

package organizer

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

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

// libraryState reads a book's library_state ("" when unset).
func libraryState(t *testing.T, s *database.PebbleStore, id string) string {
	t.Helper()
	b, err := s.GetBookByID(id)
	require.NoError(t, err)
	require.NotNil(t, b)
	if b.LibraryState == nil {
		return ""
	}
	return *b.LibraryState
}

func alreadyCorrectBooks(t *testing.T, fx *folderScopeFixture, labels ...string) []database.Book {
	t.Helper()
	var out []database.Book
	for _, l := range labels {
		b, err := fx.store.GetBookByID(fx.books[l])
		require.NoError(t, err)
		out = append(out, *b)
	}
	return out
}

// The already-correct stamp under LockBooksAgainstScan (library.organize and
// the post-scan hook) waits for a book another run holds at most
// organizeBookLockWait, then leaves it unstamped for the next organize; the
// free books are stamped meanwhile.
func TestOrganizeCopyLock_TheStampSkipsABookHeldPastTheBound(t *testing.T) {
	old := organizeBookLockWait
	organizeBookLockWait = 100 * time.Millisecond
	t.Cleanup(func() { organizeBookLockWait = old })
	fx := newFolderScopeFixture(t, "a", "b")
	run := taskstest.NewFakeRun(t.Context(), "books.library.scan-process").RC().Context()
	release, err := booklock.Hold(run, fx.books["a"])
	require.NoError(t, err)
	defer release()

	done := make(chan int, 1)
	go func() {
		done <- fx.svc.stampAlreadyCorrect(run, alreadyCorrectBooks(t, fx, "a", "b"), "", logger.New("test"), true)
	}()
	select {
	case got := <-done:
		require.Equal(t, 1, got)
	case <-time.After(10 * time.Second):
		t.Fatal("the stamp is still waiting for a held book past its bound")
	}
	require.Equal(t, "organized", libraryState(t, fx.store, fx.books["b"]))
	require.NotEqual(t, "organized", libraryState(t, fx.store, fx.books["a"]), "a held book was stamped without its lock")
}

// A book released within the bound is stamped on the second pass.
func TestOrganizeCopyLock_TheStampTakesABookReleasedWithinTheBound(t *testing.T) {
	fx := newFolderScopeFixture(t, "a")
	run := taskstest.NewFakeRun(t.Context(), "books.library.scan-process").RC().Context()
	release, err := booklock.Hold(run, fx.books["a"])
	require.NoError(t, err)
	go func() {
		time.Sleep(50 * time.Millisecond)
		release()
	}()
	got := fx.svc.stampAlreadyCorrect(run, alreadyCorrectBooks(t, fx, "a"), "", logger.New("test"), true)
	require.Equal(t, 1, got)
	require.Equal(t, "organized", libraryState(t, fx.store, fx.books["a"]))
}

// Pass 2's lock tries first: a free book is taken even when the shared
// deadline has already passed, instead of racing the expired deadline.
func TestOrganizeCopyLock_AFreeBookIsTakenAfterTheDeadline(t *testing.T) {
	run := taskstest.NewFakeRun(t.Context(), "books.library.organize").RC().Context()
	expired, cancel := context.WithTimeout(run, -time.Second)
	defer cancel()
	for range 200 {
		rel, err := holdNowOrWait(run, expired, []string{"free-book"})
		require.NoError(t, err, "a free book was skipped because the shared deadline had passed")
		rel()
	}
}

// placedMeanwhile organizes a book, once, right before the run under test reads
// it again under its lock.
type placedMeanwhile struct {
	*database.PebbleStore
	id    string
	reads int
	place func()
}

func (s *placedMeanwhile) GetBookByID(id string) (*database.Book, error) {
	if id == s.id {
		if s.reads++; s.reads == 2 {
			s.place()
		}
	}
	return s.PebbleStore.GetBookByID(id)
}

// A scan names a book once for every group of files it read in its folder, and
// two folders can name one book at the same time. The book gets one library copy.
func TestOrganizeCopyLock_OneCopyPerBook(t *testing.T) {
	t.Run("named several times", func(t *testing.T) {
		fx := newFolderScopeFixture(t, "a")
		before := fx.bookCount(t)
		id := fx.books["a"]
		stats, err := NewService(fx.store).PerformOrganizeStats(t.Context(),
			&Request{BookIDs: []string{id, id, id}, LockBooksAgainstScan: true}, logger.New("test"))
		require.NoError(t, err)
		require.Equal(t, 1, stats.Organized)
		require.Equal(t, before+1, fx.bookCount(t))
	})
	t.Run("placed by another run meanwhile", func(t *testing.T) {
		fx := newFolderScopeFixture(t, "a")
		before := fx.bookCount(t)
		id := fx.books["a"]
		s := &placedMeanwhile{PebbleStore: fx.store, id: id, place: func() {
			_, err := NewService(fx.store).PerformOrganizeStats(t.Context(), &Request{BookIDs: []string{id}}, logger.New("test"))
			require.NoError(t, err)
			require.Equal(t, before+1, fx.bookCount(t))
		}}
		stats, err := NewService(s).PerformOrganizeStats(t.Context(),
			&Request{BookIDs: []string{id}, LockBooksAgainstScan: true}, logger.New("test"))
		require.NoError(t, err)
		require.Zero(t, stats.Organized)
		require.Equal(t, 1, stats.Collisions[OutcomeAlreadyPlaced])
		require.Equal(t, before+1, fx.bookCount(t), "a second library copy was made")
	})
}
