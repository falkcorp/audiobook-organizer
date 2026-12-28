// file: internal/server/batch_save_book_lock_test.go
// guid: 1e89cf1a-4280-4722-80aa-37b1b89436c6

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

// batchSaveProbe is a batchSaveWriter safe for concurrent items: it records
// each book whose files it wrote and each it organized.
type batchSaveProbe struct {
	mu        sync.Mutex
	books     map[string]database.Book
	written   []string
	organized []string
}

func (p *batchSaveProbe) WriteBackBook(_ context.Context, id string) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.written = append(p.written, id)
	return 1, nil
}

func (p *batchSaveProbe) OrganizeAfterWriteBack(id, _ string) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.organized = append(p.organized, id)
	return true, nil
}

func (p *batchSaveProbe) get(id string) (*database.Book, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	b, ok := p.books[id]
	if !ok {
		return nil, nil
	}
	return &b, nil
}

func (p *batchSaveProbe) wrote(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Contains(p.written, id)
}

// A batch save (the library's file-moving family: it rewrites tags and
// organizes, which moves files) touches each book only while it holds that
// book's core ref and scan lock: a book another run holds, or the scanner is
// reading, waits, and the rest of the batch is written and organized
// meanwhile.
func TestBatchSave_EachBookWaitsForItsOwnLockOnly(t *testing.T) {
	p := &batchSaveProbe{books: map[string]database.Book{}}
	for _, id := range []string{"b1", "b2", "b3"} {
		p.books[id] = database.Book{ID: id, Title: id}
	}
	h := &t7Host{FakeRun: taskstest.NewFakeRun(context.Background(), "books.metadata.batch-save"), mode: tasks.ModeLive}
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

	env := batchSaveEnv{
		t7Env: t7Env{
			Live: true, Log: func(slog.Level, string, ...slog.Attr) {}, Progress: func(int, int, string) {},
			Canceled: func() bool { return false }, Touch: func() {}, Checkpoint: func(any) error { return nil },
			Items: t7NativeItems(tasks.NewRC(h), tasks.Fixed(4, "test")),
			OpID:  "op-save",
		},
		Writer: p,
		StandDown: func(context.Context, string) (t7Hold, error) {
			return t7Hold{Check: func(context.Context) error { return nil }, Finish: func(err error) error { return err }}, nil
		},
		LockBook: func(ctx context.Context, id string) (*database.Book, func(), error) {
			return holdBookFresh(ctx, p.get)(id)
		},
	}
	done := make(chan error, 1)
	go func() {
		done <- batchSaveCore(context.Background(), batchSaveOpParams{BookIDs: []string{"b1", "b2", "b3"}, Organize: true, Force: true}, env)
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
		t.Fatal("the batch save did not finish after its books were released")
	}
	require.ElementsMatch(t, []string{"b1", "b2", "b3"}, p.written)
	require.ElementsMatch(t, []string{"b1", "b2", "b3"}, p.organized)
}
