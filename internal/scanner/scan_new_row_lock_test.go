// file: internal/scanner/scan_new_row_lock_test.go
// guid: 0b7f3e52-6c1a-4d9e-8a24-5f1c9b3d7e60

package scanner

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/tasks/taskstest"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/scanlock"
)

// heldCreateStore is the scanner's store, recording for every CreateBook
// whether the new row's id was held, both halves of its lock: its core ref in
// the run's table (taken by someone, so a try from the run fails) and its scan
// lock.
type heldCreateStore struct {
	*database.PebbleStore
	run context.Context

	mu      sync.Mutex
	created []heldCreate
}

type heldCreate struct {
	id         string
	core, scan bool
}

func (s *heldCreateStore) CreateBook(b *database.Book) (*database.Book, error) {
	c := heldCreate{id: b.ID}
	if b.ID != "" {
		rel, free, err := booklock.TryCore(s.run, b.ID)
		if err == nil && free {
			rel()
		}
		c.core = err == nil && !free
		if h, free := scanlock.Books.TryLockSet([]string{b.ID}); free {
			h.Release()
		} else {
			c.scan = true
		}
	}
	s.mu.Lock()
	s.created = append(s.created, c)
	s.mu.Unlock()
	return s.PebbleStore.CreateBook(b)
}

func (s *heldCreateStore) creates() []heldCreate {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]heldCreate(nil), s.created...)
}

// newHeldCreateFixture is a split-folder fixture whose scanner store records
// the holds of every create, and a run context (a fake run of kind) to scan
// under.
func newHeldCreateFixture(t *testing.T, kind string) (*splitFolderFixture, *heldCreateStore, context.Context) {
	t.Helper()
	f := newSplitFolderFixture(t)
	run := taskstest.NewFakeRun(t.Context(), tasks.Kind("books.library."+kind)).RC().Context()
	s := &heldCreateStore{PebbleStore: f.store, run: run}
	useScannerStore(t, s)
	return f, s, run
}

func requireCreatedHeld(t *testing.T, s *heldCreateStore, f *splitFolderFixture) {
	t.Helper()
	creates := s.creates()
	require.NotEmpty(t, creates, "the scan created no book")
	for _, c := range creates {
		require.NotEmpty(t, c.id, "the scan created a book with no id of its own: it was not held before it existed")
		require.True(t, c.core, "book %s was created without its core ref held", c.id)
		require.True(t, c.scan, "book %s was created without its scan lock held", c.id)
		got, err := f.store.GetBookByID(c.id)
		require.NoError(t, err)
		require.NotNil(t, got, "the held id is not the id the book was created under")
	}
	require.Zero(t, scanlock.Books.Held(), "a scan lock outlived the scan")
}

// books.library.scan-process: a pending batch creates a new book under the id
// it minted and locked before the tag read, so the row and the ident: rows
// CreateBook stages with it are written while the batch holds that book.
func TestScanNewRowLock_ScanProcessHoldsTheNewBookBeforeCreatingIt(t *testing.T) {
	f, s, run := newHeldCreateFixture(t, "scan-process")
	added := f.write(t, "Fresh.mp3", "Fresh Book", "Press", time.Now().Add(-time.Hour))
	info, err := os.Stat(added)
	require.NoError(t, err)
	row := database.ScanPending{Folder: f.dir, Root: f.dir, Files: []database.ScanPendingFile{{Path: added, Size: info.Size(), Mtime: info.ModTime().Unix()}}}
	var done bool
	require.NoError(t, NewScanService(f.store).ProcessPending(run, &ScanRequest{}, nil, PendingBatch{Rows: []database.ScanPending{row},
		Finish: func(_ database.ScanPending, ok bool, err error) error { done = ok; return err }}))
	require.True(t, done)
	requireCreatedHeld(t, s, f)
}

// books.library.import: the folder scan creates its new book the same way.
func TestScanNewRowLock_ImportHoldsTheNewBookBeforeCreatingIt(t *testing.T) {
	f, s, run := newHeldCreateFixture(t, "import")
	f.write(t, "Fresh.mp3", "Fresh Book", "Press", time.Now().Add(-time.Hour))
	dir := f.dir
	require.NoError(t, NewScanService(f.store).PerformScan(run, &ScanRequest{FolderPath: &dir}, logger.New("test")))
	requireCreatedHeld(t, s, f)
}

// The core half alone excludes the scan: a book another run's item holds by
// its core ref only (an ExclusiveRefs item, which takes no scan lock) is set
// aside in round 0 and, held past every round, recorded busy and left alone.
func TestScanNewRowLock_ABookHeldByItsCoreRefAloneIsNotScanned(t *testing.T) {
	f := newScanLockFixture(t, "")
	old := scanLockWait
	scanLockWait = 50 * time.Millisecond
	t.Cleanup(func() { scanLockWait = old })
	run := taskstest.NewFakeRun(t.Context(), "books.library.scan-process").RC().Context()

	p := f.file(t, "a/book.m4b", "x-data")
	x, err := f.store.CreateBook(&database.Book{Title: "Before", FilePath: p, Format: "m4b"})
	require.NoError(t, err)
	release, err := booklock.Core(run, x.ID)
	require.NoError(t, err)
	defer release()

	failures := &FileFailures{}
	ctx := withFileFailures(run, failures)
	require.NoError(t, ProcessBooksParallel(ctx, []Book{{FilePath: p, Title: "Scanned", Author: "A", Format: ".m4b"}}, 1, nil, logger.New("test")))
	busy := 0
	for _, s := range failures.Samples() {
		if s.Stage == FileFailureStageBusy {
			busy++
		}
	}
	require.Equal(t, 1, busy, "a book held by its core ref was scanned anyway")
	got, err := f.store.GetBookByID(x.ID)
	require.NoError(t, err)
	require.Nil(t, got.FileHash, "the scanner merged a book another run held")
	require.Zero(t, scanlock.Books.Held())
}

// Released in time, the same book is scanned by a later round.
func TestScanNewRowLock_ABookReleasedByItsCoreRefHolderIsScannedLater(t *testing.T) {
	f := newScanLockFixture(t, "")
	run := taskstest.NewFakeRun(t.Context(), "books.library.scan-process").RC().Context()

	p := f.file(t, "a/book.m4b", "x-data")
	x, err := f.store.CreateBook(&database.Book{Title: "Before", FilePath: p, Format: "m4b"})
	require.NoError(t, err)
	release, err := booklock.Core(run, x.ID)
	require.NoError(t, err)
	go func() {
		time.Sleep(150 * time.Millisecond)
		release()
	}()
	require.NoError(t, ProcessBooksParallel(run, []Book{{FilePath: p, Title: "Scanned", Author: "A", Format: ".m4b"}}, 1, nil, logger.New("test")))
	got, err := f.store.GetBookByID(x.ID)
	require.NoError(t, err)
	require.NotNil(t, got.FileHash, "the scanner never merged the book once its core ref was released")
}
