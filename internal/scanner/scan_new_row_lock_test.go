// file: internal/scanner/scan_new_row_lock_test.go
// guid: 0b7f3e52-6c1a-4d9e-8a24-5f1c9b3d7e60

package scanner

import (
	"context"
	"os"
	"path/filepath"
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
	"github.com/falkcorp/audiobook-organizer/internal/versionprimary/vptest"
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

// scanHoldCtx is a context carrying a scan hold of ids, as a scan worker's
// does (released at cleanup).
func scanHoldCtx(t *testing.T, ids ...string) context.Context {
	t.Helper()
	h, ok := scanlock.Books.TryLockSet(ids)
	require.True(t, ok, "%v are not free", ids)
	t.Cleanup(h.Release)
	return scanlock.WithHold(t.Context(), h)
}

// The scan's primary hand-off writes only members the worker holds: a group
// whose members it would write are not in the hold is left untouched (for
// version-group-primary-repair), and with them held it is settled.
func TestScanNewRowLock_TheHandOffWritesOnlyHeldMembers(t *testing.T) {
	f := vptest.New(t)
	useScannerStore(t, f.S)
	f.Book(t, vptest.Spec{ID: "a", Group: "g", Primary: "true"})
	f.Book(t, vptest.Spec{ID: "b", Group: "g", Primary: "true"})

	before := scanHandOffUnheld.Load()
	handOffLinkedGroup(scanHoldCtx(t, "unrelated"), "g", f.Root)
	require.Equal(t, int64(1), scanHandOffUnheld.Load()-before, "the hand-off was not refused")
	require.Equal(t, "true", f.Flag(t, "a"), "an unheld member was written")
	require.Equal(t, "true", f.Flag(t, "b"), "an unheld member was written")

	handOffLinkedGroup(scanHoldCtx(t, "a", "b"), "g", f.Root)
	require.Len(t, f.LivePrimaries(t, "g"), 1, "held members were not settled")
}

// The same-title version link writes the sibling it joins to a new row (its
// group, its primary flag, its ident: rows). A sibling the worker does not
// hold restarts the book with it locked (errScanLockWiden) before anything is
// written; with it held, the new row is created and linked to it.
func TestScanNewRowLock_AVersionSiblingIsHeldBeforeItIsLinked(t *testing.T) {
	store, cleanup := setupPebbleStore(t)
	t.Cleanup(cleanup)
	store.WaitForWarmup()
	useScannerStore(t, store)
	dir := t.TempDir()
	m4b, mp3 := filepath.Join(dir, "Foundation.m4b"), filepath.Join(dir, "Foundation.mp3")
	for _, p := range []string{m4b, mp3} {
		require.NoError(t, os.WriteFile(p, []byte("audio "+p), 0o644))
	}
	sib, err := store.CreateBook(&database.Book{FilePath: m4b, Title: "Foundation", Format: "m4b"})
	require.NoError(t, err)

	book := &Book{FilePath: mp3, Title: "Foundation", Format: "mp3"}
	newID := book.mintNewRowID()

	first, ok := scanlock.Books.TryLockSet([]string{newID})
	require.True(t, ok)
	_, err = saveBookToDatabase(scanlock.WithHold(t.Context(), first), book)
	first.Release()
	w, ok := asWiden(err)
	require.True(t, ok, "an unheld sibling was not refused: %v", err)
	require.Equal(t, []string{sib.ID}, w.ids)
	got, err := store.GetBookByID(sib.ID)
	require.NoError(t, err)
	require.Nil(t, got.VersionGroupID, "the unheld sibling was linked before the restart")
	created, err := store.GetBookByID(newID)
	require.NoError(t, err)
	require.Nil(t, created, "the new row was created before the restart")

	_, err = saveBookToDatabase(scanHoldCtx(t, newID, sib.ID), book)
	require.NoError(t, err)
	got, err = store.GetBookByID(sib.ID)
	require.NoError(t, err)
	require.NotNil(t, got.VersionGroupID, "the held sibling was not linked; the fixture no longer exercises the link")
	created, err = store.GetBookByID(newID)
	require.NoError(t, err)
	require.NotNil(t, created)
	require.Equal(t, *got.VersionGroupID, *created.VersionGroupID)
}
