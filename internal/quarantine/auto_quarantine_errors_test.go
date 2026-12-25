// file: internal/quarantine/auto_quarantine_errors_test.go
// guid: 3af135eb-9bc7-4793-982e-1920f18299b2

package quarantine

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/tasks/taskstest"

	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/stretchr/testify/require"
)

// autoQuarantineStore implements only what AutoQuarantineFailedScans reads.
// The embedded nil Store panics on anything else, so a pass that reached
// QuarantineBook (which needs many more methods) would fail the test loudly.
type autoQuarantineStore struct {
	Store
	books   []database.BookCore
	listErr error
	counts  map[string]int
	readErr map[string]error
}

func (s *autoQuarantineStore) GetAllBooksCore(_, _ int) ([]database.BookCore, error) {
	return s.books, s.listErr
}

func (s *autoQuarantineStore) GetScanFailCount(pathHash string) (int, error) {
	return s.counts[pathHash], s.readErr[pathHash]
}

type autoQuarantineCounters struct{ list, read, move int64 }

func snapshotAutoQuarantine() autoQuarantineCounters {
	return autoQuarantineCounters{
		autoQuarantineListErrCount.Load(), autoQuarantineReadErrCount.Load(), autoQuarantineMoveErrCount.Load(),
	}
}

func (b autoQuarantineCounters) delta() autoQuarantineCounters {
	n := snapshotAutoQuarantine()
	return autoQuarantineCounters{n.list - b.list, n.read - b.read, n.move - b.move}
}

// TestAutoQuarantine_ReadErrorIsCountedNotTreatedAsZero: a counter read that
// fails used to be "n, _ :=" -- a zero count, so a store that could not be
// read silently quarantined nothing. Each failed read must be counted, and the
// pass must carry on with the books it can read.
func TestAutoQuarantine_ReadErrorIsCountedNotTreatedAsZero(t *testing.T) {
	store := &autoQuarantineStore{
		books: []database.BookCore{
			{ID: "b-err", FilePath: "/lib/a.mp3"},
			{ID: "b-ok", FilePath: "/lib/b.mp3"},
		},
		counts:  map[string]int{database.ScanFailKey("/lib/b.mp3"): 1}, // under threshold
		readErr: map[string]error{database.ScanFailKey("/lib/a.mp3"): errors.New("pebble: closed")},
	}
	before := snapshotAutoQuarantine()

	NewQuarantineService(store, &config.Config{}, nil).AutoQuarantineFailedScans(t.Context(), "")

	require.Equal(t, autoQuarantineCounters{read: 1}, before.delta())
}

// TestAutoQuarantine_ListErrorIsCounted: a failed listing skips the whole
// pass, which used to be a bare return.
func TestAutoQuarantine_ListErrorIsCounted(t *testing.T) {
	store := &autoQuarantineStore{listErr: errors.New("boom")}
	before := snapshotAutoQuarantine()

	NewQuarantineService(store, &config.Config{}, nil).AutoQuarantineFailedScans(t.Context(), "")

	require.Equal(t, autoQuarantineCounters{list: 1}, before.delta())
}

// TestAutoQuarantine_ABookAnotherJobHoldsIsLeftForTheNextPass: the pass writes
// each book only under its lock (internal/booklock). A book another run's item
// holds past autoQuarantineLockWait is counted busy and not touched: the store
// here panics on QuarantineBook's first read, so reaching it fails the test.
func TestAutoQuarantine_ABookAnotherJobHoldsIsLeftForTheNextPass(t *testing.T) {
	old := autoQuarantineLockWait
	autoQuarantineLockWait = 50 * time.Millisecond
	t.Cleanup(func() { autoQuarantineLockWait = old })
	run := taskstest.NewFakeRun(t.Context(), "books.library.import").RC().Context()
	release, err := booklock.Hold(run, "b-held")
	require.NoError(t, err)
	defer release()

	store := &autoQuarantineStore{
		books:  []database.BookCore{{ID: "b-held", FilePath: "/lib/held.mp3"}},
		counts: map[string]int{database.ScanFailKey("/lib/held.mp3"): scanFailThreshold},
	}
	before := autoQuarantineBusyCount.Load()
	moves := snapshotAutoQuarantine()

	NewQuarantineService(store, &config.Config{}, nil).AutoQuarantineFailedScans(run, "")

	require.Equal(t, int64(1), autoQuarantineBusyCount.Load()-before)
	require.Equal(t, autoQuarantineCounters{}, moves.delta())
}

// resettingStore serves one book over the fail threshold and counts its reads;
// firstCount closes on the pass's first counter read, so the test can reset
// the counter after the pass has seen it over the threshold.
type resettingStore struct {
	Store
	book       database.Book
	mu         sync.Mutex
	count      int
	bookReads  int
	firstCount chan struct{}
	once       sync.Once
}

func (s *resettingStore) GetAllBooksCore(_, _ int) ([]database.BookCore, error) {
	return []database.BookCore{{ID: s.book.ID, FilePath: s.book.FilePath}}, nil
}

func (s *resettingStore) GetScanFailCount(string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.once.Do(func() { close(s.firstCount) })
	return s.count, nil
}

func (s *resettingStore) GetBookByID(string) (*database.Book, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bookReads++
	b := s.book
	return &b, nil
}

// TestAutoQuarantine_ACounterResetWhileWaitingIsNotQuarantined: the pass reads
// a book over the threshold, then waits for its lock while another job holds
// it; that job rescans the book and resets its counter. Under the lock the
// pass reads the counter again and leaves the book alone. QuarantineBook would
// read the book a second time, so one read means it was never called.
func TestAutoQuarantine_ACounterResetWhileWaitingIsNotQuarantined(t *testing.T) {
	run := taskstest.NewFakeRun(t.Context(), "books.library.import").RC().Context()
	release, err := booklock.Hold(run, "b-reset")
	require.NoError(t, err)

	store := &resettingStore{
		book:       database.Book{ID: "b-reset", FilePath: "/lib/reset.mp3"},
		count:      scanFailThreshold,
		firstCount: make(chan struct{}),
	}
	moves, busy := snapshotAutoQuarantine(), autoQuarantineBusyCount.Load()
	done := make(chan struct{})
	go func() {
		defer close(done)
		NewQuarantineService(store, &config.Config{}, nil).AutoQuarantineFailedScans(run, "")
	}()
	<-store.firstCount
	store.mu.Lock()
	store.count = 0
	store.mu.Unlock()
	release()
	<-done

	require.Equal(t, 1, store.bookReads, "the pass quarantined (or tried to) a book whose counter was reset under the lock")
	require.Equal(t, autoQuarantineCounters{}, moves.delta())
	require.Equal(t, busy, autoQuarantineBusyCount.Load())
}

// TestAutoQuarantine_BusyBooksShareOneDeadline: books another job holds are set
// aside on a first, try-only pass and waited for together, so five busy books
// cost the bound once, not five times.
func TestAutoQuarantine_BusyBooksShareOneDeadline(t *testing.T) {
	old := autoQuarantineLockWait
	autoQuarantineLockWait = 200 * time.Millisecond
	t.Cleanup(func() { autoQuarantineLockWait = old })
	run := taskstest.NewFakeRun(t.Context(), "books.library.import").RC().Context()
	store := &autoQuarantineStore{counts: map[string]int{}}
	for i := range 5 {
		id, path := fmt.Sprintf("b-busy-%d", i), fmt.Sprintf("/lib/busy-%d.mp3", i)
		release, err := booklock.Hold(run, id)
		require.NoError(t, err)
		defer release()
		store.books = append(store.books, database.BookCore{ID: id, FilePath: path})
		store.counts[database.ScanFailKey(path)] = scanFailThreshold
	}
	before := autoQuarantineBusyCount.Load()

	start := time.Now()
	NewQuarantineService(store, &config.Config{}, nil).AutoQuarantineFailedScans(run, "")

	require.Less(t, time.Since(start), 600*time.Millisecond, "each busy book waited its own deadline")
	require.Equal(t, int64(5), autoQuarantineBusyCount.Load()-before)
}

// TestAutoQuarantine_OneFolderLeavesTheRestAlone: after a scan of one folder the
// pass looks only at books under it. Every counter read here fails, so the
// failed reads count the books looked at.
func TestAutoQuarantine_OneFolderLeavesTheRestAlone(t *testing.T) {
	store := &autoQuarantineStore{
		books: []database.BookCore{
			{ID: "b-in", FilePath: "/lib/hush/a.mp3"},
			{ID: "b-sibling", FilePath: "/lib/hush 2/b.mp3"},
			{ID: "b-out", FilePath: "/lib/c.mp3"},
		},
		readErr: map[string]error{},
	}
	for _, b := range store.books {
		store.readErr[database.ScanFailKey(b.FilePath)] = errors.New("pebble: closed")
	}
	for folder, want := range map[string]int64{"/lib/hush": 1, "": 3} {
		before := snapshotAutoQuarantine()
		NewQuarantineService(store, &config.Config{}, nil).AutoQuarantineFailedScans(t.Context(), folder)
		require.Equal(t, autoQuarantineCounters{read: want}, before.delta(), "folder %q", folder)
	}
}
