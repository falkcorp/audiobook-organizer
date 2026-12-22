// file: internal/dedup/book_locks_test.go
// guid: 75517e91-aa5e-4810-a916-1b13ba1431f3

package dedup

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/tasks/taskstest"
)

// lockHost is a FakeRun that is a full RunHost, so booklock.Hold takes core
// refs in its table.
type lockHost struct{ *taskstest.FakeRun }

func (h *lockHost) Mode() tasks.Mode     { return tasks.ModeLive }
func (h *lockHost) Writer() tasks.Writer { return nil }
func (h *lockHost) Log() *slog.Logger    { return slog.New(slog.DiscardHandler) }

func lockedRunCtx(t *testing.T) (*lockHost, context.Context) {
	t.Helper()
	h := &lockHost{FakeRun: taskstest.NewFakeRun(context.Background(), "books.dedup.check-book")}
	return h, WithBookLocker(tasks.NewRC(h).Context(), booklock.Hold)
}

// fileHashPairEngine is TestEngine_ExactMatch_FileHash_AutoMerge's setup: a
// check of BOOK_A auto-merges BOOK_B. merged reports the merge's first write.
func fileHashPairEngine(t *testing.T) (*Engine, *atomic.Bool) {
	t.Helper()
	engine, mock, _ := setupTestEngine(t)
	engine.AutoMergeEnabled = true
	authorID := 1
	bookA := &database.Book{ID: "BOOK_A", Title: "Same Title", AuthorID: &authorID, FileHash: new("hash999"), Duration: new(36000)}
	bookB := &database.Book{ID: "BOOK_B", Title: "Same Title", AuthorID: &authorID, FileHash: new("hash999"), Duration: new(36000)}
	mock.GetBookByIDFunc = func(id string) (*database.Book, error) {
		switch id {
		case "BOOK_A":
			return bookA, nil
		case "BOOK_B":
			return bookB, nil
		}
		return nil, nil
	}
	mock.GetAuthorByIDFunc = func(int) (*database.Author, error) { return &database.Author{ID: 1, Name: "Author"}, nil }
	mock.GetBookByFileHashFunc = func(hash string) (*database.Book, error) {
		if hash == "hash999" {
			return bookB, nil
		}
		return nil, nil
	}
	mock.GetBookFilesFunc = func(string) ([]database.BookFile, error) { return nil, nil }
	mock.GetBooksByAuthorIDCoreFunc = func(int) ([]database.BookCore, error) {
		return []database.BookCore{bookA.Core(), bookB.Core()}, nil
	}
	mock.GetAllBooksFunc = func(int, int) ([]database.Book, error) { return nil, nil }
	merged := &atomic.Bool{}
	mock.UpdateBookFunc = func(_ string, b *database.Book) (*database.Book, error) {
		merged.Store(true)
		return b, nil
	}
	return engine, merged
}

// A check-book run's Layer-1 merge holds both books (core ref and scan lock)
// for the whole merge: it waits for a book another job holds, and a hold on
// some other book does not stop it.
func TestCheckBook_MergeWaitsOnlyForItsOwnBooks(t *testing.T) {
	holders := map[string]func(t *testing.T, h *lockHost) func(){
		"core ref": func(t *testing.T, h *lockHost) func() {
			rel, err := h.LockRefs(context.Background(), booklock.Ref("BOOK_B"))
			require.NoError(t, err)
			return rel
		},
		"booklock.Hold": func(t *testing.T, _ *lockHost) func() {
			rel, err := booklock.Hold(context.Background(), "BOOK_B")
			require.NoError(t, err)
			return rel
		},
	}
	for name, hold := range holders {
		t.Run(name, func(t *testing.T) {
			h, ctx := lockedRunCtx(t)

			// A held book the check does not write: the check goes on.
			other, err := h.LockRefs(context.Background(), booklock.Ref("BOOK_Z"))
			require.NoError(t, err)
			engine, merged := fileHashPairEngine(t)
			ok, err := engine.CheckBook(ctx, "BOOK_A")
			require.NoError(t, err)
			require.True(t, ok)
			require.True(t, merged.Load())
			other()

			// The pair's other book held: the merge waits for it.
			engine, merged = fileHashPairEngine(t)
			release := hold(t, h)
			done := make(chan error, 1)
			go func() {
				_, err := engine.CheckBook(ctx, "BOOK_A")
				done <- err
			}()
			time.Sleep(150 * time.Millisecond)
			require.False(t, merged.Load(), "the merge wrote while BOOK_B was held")
			release()
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(10 * time.Second):
				t.Fatal("the check did not finish once BOOK_B was released")
			}
			require.True(t, merged.Load())
		})
	}
}

// Inside a unit's hold, a write to a held book takes nothing new, and a write
// to a book outside it is refused rather than nesting a second hold.
func TestHoldBooks_NestsOnlyInsideTheHeldSet(t *testing.T) {
	var holds atomic.Int32
	ctx := WithBookLocker(context.Background(), func(context.Context, ...string) (func(), error) {
		holds.Add(1)
		return func() {}, nil
	})
	hctx, release, err := holdBooks(ctx, nil, "a", "b")
	require.NoError(t, err)
	defer release()
	require.EqualValues(t, 1, holds.Load())

	_, inner, err := holdBooks(hctx, nil, "b")
	require.NoError(t, err)
	inner()
	require.EqualValues(t, 1, holds.Load(), "a held book was locked again")

	_, _, err = holdBooks(hctx, nil, "c")
	require.ErrorIs(t, err, ErrBookOutsideHold)

	_, none, err := holdBooks(context.Background(), nil, "c")
	require.NoError(t, err)
	none()
	require.EqualValues(t, 1, holds.Load(), "a context with no locker locked something")
}

// series-dedup holds each book it repoints: a held book waits, the others
// move; a book gone when re-read is a counted skip and keeps no reference.
func TestDedupSeries_HoldsEachBookAndSkipsGoneBooks(t *testing.T) {
	_, ctx := lockedRunCtx(t)
	var deleted atomic.Int32
	var movedB atomic.Bool
	mock := &database.MockStore{}
	mock.GetAllSeriesFunc = func() ([]database.Series, error) {
		return []database.Series{{ID: 1, Name: "Foundation"}, {ID: 2, Name: "Foundation"}}, nil
	}
	mock.GetBooksBySeriesIDCoreFunc = func(id int) ([]database.BookCore, error) {
		if id == 2 {
			return []database.BookCore{{ID: "A"}, {ID: "B"}, {ID: "GONE"}}, nil
		}
		return nil, nil
	}
	mock.GetBookByIDFunc = func(id string) (*database.Book, error) {
		if id == "GONE" {
			return nil, nil
		}
		sid := 2
		return &database.Book{ID: id, SeriesID: &sid}, nil
	}
	mock.UpdateBookFunc = func(id string, b *database.Book) (*database.Book, error) {
		if id == "B" {
			movedB.Store(true)
		}
		return b, nil
	}
	mock.DeleteSeriesFunc = func(int) error { deleted.Add(1); return nil }
	store := seriesRefStore{MockStore: mock, refCounts: map[int]int{2: 3}}

	release, err := booklock.Hold(context.Background(), "B")
	require.NoError(t, err)
	type out struct {
		res SeriesDedupResult
		err error
	}
	done := make(chan out, 1)
	go func() {
		res, err := DedupSeries(ctx, store, testDedupOpID, newFakeScanController(), nil, false)
		done <- out{res, err}
	}()
	time.Sleep(150 * time.Millisecond)
	require.False(t, movedB.Load(), "book B was repointed while it was held")
	release()
	var got out
	select {
	case got = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("series-dedup did not finish once B was released")
	}
	require.NoError(t, got.err)
	require.True(t, movedB.Load())
	require.Empty(t, got.res.Errors)
	require.Equal(t, 1, got.res.BooksGone)
	require.Equal(t, 2, got.res.TotalBooksReassigned)
	require.Equal(t, 1, got.res.TotalMerged, "a gone book references nothing, so the series is deleted")
	require.EqualValues(t, 1, deleted.Load())
}
