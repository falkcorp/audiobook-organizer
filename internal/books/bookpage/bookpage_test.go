// file: internal/books/bookpage/bookpage_test.go
// guid: a1ac2657-7ab4-4def-b42d-84e9553f5ea2

package bookpage

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

type fakeStore struct {
	n     int
	delay time.Duration
	reads int
}

func (f *fakeStore) GetAllBooksFullFrom(afterID string, limit int) ([]database.Book, error) {
	f.reads++
	time.Sleep(f.delay)
	var out []database.Book
	for i := range f.n {
		if id := fmt.Sprintf("b%03d", i); id > afterID && len(out) < limit {
			out = append(out, database.Book{ID: id})
		}
	}
	return out, nil
}

type countSink struct{ n atomic.Int32 }

func (c *countSink) UpdateProgress(int, int, string) error { c.n.Add(1); return nil }

func TestEach_VisitsEveryBookOnce(t *testing.T) {
	for _, n := range []int{0, 1, 4, 5} {
		st := &fakeStore{n: n}
		var got []string
		if err := Each(t.Context(), st, &countSink{}, 2, func(b database.Book) error { got = append(got, b.ID); return nil }); err != nil {
			t.Fatal(err)
		}
		if len(got) != n || !slices.IsSorted(got) || len(slices.Compact(slices.Clone(got))) != n {
			t.Fatalf("n=%d: visited %v", n, got)
		}
	}
}

func TestEach_StopsOnCancelAndOnError(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	seen := 0
	err := Each(ctx, &fakeStore{n: 6}, &countSink{}, 3, func(database.Book) error { seen++; cancel(); return nil })
	if !errors.Is(err, context.Canceled) || seen != 1 {
		t.Fatalf("err %v after %d books, want context.Canceled after 1", err, seen)
	}
	boom := errors.New("boom")
	st := &fakeStore{n: 6}
	if err := Each(t.Context(), st, &countSink{}, 3, func(database.Book) error { return boom }); !errors.Is(err, boom) || st.reads != 1 {
		t.Fatalf("err %v after %d reads, want boom after 1", err, st.reads)
	}
}

// A slow page read keeps the run alive, and only the read does: the visitor
// reports its own progress.
func TestEach_KeepaliveOnlyWhileReading(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sink := &countSink{}
		st := &fakeStore{n: 1, delay: 2*keepaliveEvery + time.Second}
		err := Each(t.Context(), st, sink, 5, func(database.Book) error {
			synctest.Wait()
			if got := sink.n.Load(); got != 2 {
				t.Errorf("keepalives during the read = %d, want 2", got)
			}
			time.Sleep(3 * keepaliveEvery)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if got := sink.n.Load(); got != 2 {
			t.Errorf("keepalives after the read = %d, want still 2", got)
		}
	})
}
