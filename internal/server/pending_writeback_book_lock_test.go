// file: internal/server/pending_writeback_book_lock_test.go
// guid: c684641c-a280-4fd6-9cdc-cb88339cc1d7

package server

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/scanlock"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/tasks/taskstest"
)

// lockedPendingProbe is a pendingWriteBackWriter safe for concurrent items: it
// records each write and marks the book written.
type lockedPendingProbe struct {
	mu      sync.Mutex
	books   map[string]database.Book
	written []string
	quietTagWriter
}

func (p *lockedPendingProbe) StillPending(id string) (bool, error) {
	b, err := p.get(id)
	if err != nil || b == nil {
		return false, err
	}
	core := b.Core()
	return pendingDirty(&core), nil
}

func (p *lockedPendingProbe) PendingBooks() ([]database.BookCore, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []database.BookCore
	for _, b := range p.books {
		out = append(out, b.Core())
	}
	return out, nil
}

func (p *lockedPendingProbe) WritePending(_ context.Context, id string, check func() error) error {
	if err := check(); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	b := p.books[id]
	b.LastWrittenAt = b.MetadataUpdatedAt
	p.books[id] = b
	p.written = append(p.written, id)
	return nil
}

func (p *lockedPendingProbe) get(id string) (*database.Book, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	b, ok := p.books[id]
	if !ok {
		return nil, nil
	}
	return &b, nil
}

func (p *lockedPendingProbe) wrote(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Contains(p.written, id)
}

// A pending write-back writes each book only while it holds that book's core
// ref and scan lock: a book another run holds, or the scanner is reading,
// waits, and the rest of the run's books are written meanwhile.
func TestPendingWriteBack_EachBookWaitsForItsOwnLockOnly(t *testing.T) {
	now := time.Now().Add(-time.Hour)
	before := now.Add(-time.Hour)
	p := &lockedPendingProbe{books: map[string]database.Book{}}
	for _, id := range []string{"b1", "b2", "b3"} {
		p.books[id] = database.Book{ID: id, MetadataUpdatedAt: &now, LastWrittenAt: &before}
	}
	h := &t7Host{FakeRun: taskstest.NewFakeRun(context.Background(), "books.library.write-back-pending"), mode: tasks.ModeLive}
	releaseCore, err := h.FakeRun.LockRefs(context.Background(), tasks.ResID("books", string(bookres.Books), "b1"))
	require.NoError(t, err)
	scanHold, err := scanlock.Books.LockSet(context.Background(), []string{"b2"})
	require.NoError(t, err)
	coreHeld, scanHeld := true, true
	defer func() {
		if coreHeld {
			releaseCore()
		}
		if scanHeld {
			scanHold.Release()
		}
	}()

	env := t7Env{
		Live: true, Log: func(slog.Level, string, ...slog.Attr) {}, Progress: func(int, int, string) {},
		Canceled: func() bool { return false }, Touch: func() {}, Checkpoint: func(any) error { return nil },
		Items: t7NativeItems(tasks.NewRC(h), tasks.Fixed(4, "test")),
	}
	stand := func(context.Context, string) (t7Hold, error) {
		return t7Hold{Check: func(context.Context) error { return nil }, Finish: func(err error) error { return err }}, nil
	}
	lock := func(ctx context.Context, id string) (*database.Book, func(), error) {
		return holdBookFresh(ctx, p.get)(id)
	}
	done := make(chan error, 1)
	go func() {
		done <- pendingCore(context.Background(), pendingCheckpoint{}, env, stand, p, lock, testPendingRun())
	}()

	require.Eventually(t, func() bool { return p.wrote("b3") }, 5*time.Second, 10*time.Millisecond,
		"a book nobody holds is written")
	time.Sleep(150 * time.Millisecond)
	require.False(t, p.wrote("b1"), "b1 written while another run held its core ref")
	require.False(t, p.wrote("b2"), "b2 written while the scanner held its scan lock")

	releaseCore()
	coreHeld = false
	require.Eventually(t, func() bool { return p.wrote("b1") }, 5*time.Second, 10*time.Millisecond)
	require.False(t, p.wrote("b2"), "b2 still waits for its scan lock")
	scanHold.Release()
	scanHeld = false
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("the write-back did not finish after its books were released")
	}
	require.ElementsMatch(t, []string{"b1", "b2", "b3"}, p.written)
}

// A book written back by someone else while this run waited for its lock is
// read again under the lock and left alone.
func TestPendingWriteBack_ABookWrittenMeanwhileIsNotWrittenAgain(t *testing.T) {
	now := time.Now().Add(-time.Hour)
	before := now.Add(-time.Hour)
	p := &lockedPendingProbe{books: map[string]database.Book{
		"b1": {ID: "b1", MetadataUpdatedAt: &now, LastWrittenAt: &before},
	}}
	env := t7Env{
		Live: true, Log: func(slog.Level, string, ...slog.Attr) {}, Progress: func(int, int, string) {},
		Checkpoint: func(any) error { return nil },
		Items: func(ctx context.Context, n int, _ t7ItemsOptions, f func(context.Context, int) error) error {
			for i := range n {
				if err := f(ctx, i); err != nil {
					return err
				}
			}
			return nil
		},
	}
	stand := func(context.Context, string) (t7Hold, error) {
		return t7Hold{Check: func(context.Context) error { return nil }, Finish: func(err error) error { return err }}, nil
	}
	lock := func(ctx context.Context, id string) (*database.Book, func(), error) {
		// Written by another writer while this one waited.
		p.mu.Lock()
		b := p.books[id]
		b.LastWrittenAt = &now
		p.books[id] = b
		p.mu.Unlock()
		return holdBookFresh(ctx, p.get)(id)
	}
	require.NoError(t, pendingCore(context.Background(), pendingCheckpoint{}, env, stand, p, lock, testPendingRun()))
	require.Empty(t, p.written)
}
