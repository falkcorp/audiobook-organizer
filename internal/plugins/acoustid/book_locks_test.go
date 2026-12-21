// file: internal/plugins/acoustid/book_locks_test.go
// guid: 2cb83601-73b4-42c9-bb07-03e24ae9ba28

package acoustid

import (
	"context"
	"io"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/mediacore/tasks"
)

// holdOther stands in for another job holding ids with booklock.Hold; the
// returned func releases them.
func holdOther(t *testing.T, ids ...string) (release func()) {
	t.Helper()
	rel, err := booklock.Hold(context.Background(), ids...)
	require.NoError(t, err)
	return rel
}

// callLog is a goroutine-safe list of calls.
type callLog struct {
	mu    sync.Mutex
	calls []string
}

func (l *callLog) add(c string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls = append(l.calls, c)
}

func (l *callLog) has(c string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Contains(l.calls, c)
}

func (l *callLog) count(c string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, x := range l.calls {
		if x == c {
			n++
		}
	}
	return n
}

// loggingWriter records the book_file rows written through it.
type loggingWriter struct {
	headKindWriter
	log *callLog
}

func (w loggingWriter) UpdateBookFile(id string, _ *database.BookFile) error {
	w.log.add("UpdateBookFile:" + id)
	return nil
}

// allAtOnce runs every item in its own goroutine, so a held item cannot keep
// the others from starting.
func allAtOnce(ctx context.Context, _ tasks.Parallelism, n int, _ kindItemsOptions, fn func(context.Context, int) error) error {
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { _ = fn(ctx, i) })
	}
	wg.Wait()
	return nil
}

// TestLSHBackfill_WaitsOnlyForTheHeldBook: lsh-backfill re-saves each file
// under its book's lock. A hold on one book stops that book's file only; the
// others are written meanwhile, and a row deleted before its re-save is
// counted gone rather than failed.
func TestLSHBackfill_WaitsOnlyForTheHeldBook(t *testing.T) {
	store := &database.MockStore{
		GetAllBookFilesCoreFunc: func() ([]database.BookFileCore, error) {
			return []database.BookFileCore{
				{ID: "f-held", BookID: "b-held", AcoustIDFingerprintDurationSec: 600},
				{ID: "f-free", BookID: "b-free", AcoustIDFingerprintDurationSec: 600},
				{ID: "f-gone", BookID: "b-gone", AcoustIDFingerprintDurationSec: 600},
			}, nil
		},
		GetBookFileByIDFunc: func(bookID, id string) (*database.BookFile, error) {
			if id == "f-gone" {
				return nil, nil
			}
			return &database.BookFile{ID: id, BookID: bookID, AcoustIDFingerprint: []byte{1, 2, 3, 4}}, nil
		},
	}
	var writes callLog
	env := lshBackfillEnv{kindEnv: headEnv(&coreReporter{}, true), Store: store, Writer: loggingWriter{log: &writes}}
	env.Items = allAtOnce
	env.Lock = booklock.Hold

	release := holdOther(t, "b-held")
	type out struct {
		res lshBackfillResult
		err error
	}
	done := make(chan out, 1)
	go func() {
		res, err := lshBackfillCore(context.Background(), env)
		done <- out{res, err}
	}()

	require.Eventually(t, func() bool { return writes.has("UpdateBookFile:f-free") },
		5*time.Second, 5*time.Millisecond, "a file of an unheld book is written while another book is held")
	select {
	case <-done:
		t.Fatal("the backfill finished while b-held was held")
	case <-time.After(100 * time.Millisecond):
	}
	require.False(t, writes.has("UpdateBookFile:f-held"), "the held book's file waits for its lock")

	release()
	var o out
	select {
	case o = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the backfill still waiting after b-held was released")
	}
	require.NoError(t, o.err)
	require.Equal(t, lshBackfillResult{Total: 3, Indexed: 2, Gone: 1}, o.res)
	require.True(t, writes.has("UpdateBookFile:f-held"))
	require.False(t, writes.has("UpdateBookFile:f-gone"), "a gone row is not written back")
}

// TestBackfillBook_FingerprintsUnlockedAndSavesUnderTheBook: a book's files
// are fingerprinted while the book is held elsewhere (the decode takes no
// lock), but nothing is saved, and the signature is not rebuilt, until the hold
// is released. A row that names another file by then is counted gone and not
// written.
func TestBackfillBook_FingerprintsUnlockedAndSavesUnderTheBook(t *testing.T) {
	file := eligibleFiles(t)
	f0, f1 := file("b1", 0), file("b1", 1)

	var computed atomic.Int64
	prev := fingerprintFileFn
	t.Cleanup(func() { fingerprintFileFn = prev })
	fingerprintFileFn = func(database.BookFile, bool) fingerprintResult {
		computed.Add(1)
		return fingerprintResult{outcome: fingerprintOutcomeFingerprinted, apply: func(u *database.BookFile) {
			u.AcoustIDFingerprint = []byte{1, 2, 3, 4}
		}}
	}

	var calls callLog
	store := &database.MockStore{
		GetBookFilesFunc: func(string) ([]database.BookFile, error) {
			calls.add("GetBookFiles")
			return []database.BookFile{f0, f1}, nil
		},
		GetBookFileByIDFunc: func(_, id string) (*database.BookFile, error) {
			switch id {
			case f0.ID:
				return &f0, nil
			case f1.ID:
				// Renamed by another job after the listing.
				moved := f1
				moved.FilePath += ".moved"
				return &moved, nil
			}
			return nil, nil
		},
		UpdateBookFileFunc: func(id string, _ *database.BookFile) error {
			calls.add("UpdateBookFile:" + id)
			return nil
		},
	}

	release := holdOther(t, "b1")
	var tally backfillTally
	done := make(chan error, 1)
	go func() {
		done <- backfillBookVia(context.Background(), booklock.Hold, store, database.Book{ID: "b1"}, &tally,
			make(chan struct{}, 2), slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()

	require.Eventually(t, func() bool { return computed.Load() == 2 },
		5*time.Second, 5*time.Millisecond, "fingerprinting does not wait for the book's lock")
	select {
	case <-done:
		t.Fatal("the book finished while it was held")
	case <-time.After(100 * time.Millisecond):
	}
	require.Equal(t, 1, calls.count("GetBookFiles"), "the signature is not rebuilt while the book is held")
	require.False(t, calls.has("UpdateBookFile:"+f0.ID), "no save while the book is held")

	release()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("the book still waiting after its hold was released")
	}
	require.True(t, calls.has("UpdateBookFile:"+f0.ID))
	require.False(t, calls.has("UpdateBookFile:"+f1.ID), "a row that now names another file is not written")
	require.Equal(t, 2, calls.count("GetBookFiles"), "the signature is rebuilt once the book is free")
	require.EqualValues(t, 1, tally.fingerprinted.Load())
	require.EqualValues(t, 1, tally.gone.Load())
}
