// file: internal/plugins/maintenance/deps_t6g1_spy_test.go
// version: 0.1.0
// guid: 4a9c6e13-7d28-4f50-b1e3-8c2d5a7f0b94
// last-edited: 2026-11-28

package maintenance

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// storeRec records the store calls a builder's writer makes, in order, as
// "Method(args)". Several spies share one so a writer method that reaches the
// wrong store (or the wrong method of the right one) shows in one list.
type storeRec struct {
	mu    sync.Mutex
	calls []string
}

func (r *storeRec) add(format string, a ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, fmt.Sprintf(format, a...))
}

// take returns the calls made since the last take.
func (r *storeRec) take() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.calls
	r.calls = nil
	return out
}

// g1ActivitySpy is the activity store behind the four filter-index writes. Every
// method records itself and does nothing else, so a writer method that reached a
// SIBLING method of the same signature (Mark for Clear) is visible.
type g1ActivitySpy struct{ rec *storeRec }

func (s *g1ActivitySpy) FilterIndexBackfillDone() bool {
	s.rec.add("activity.FilterIndexBackfillDone")
	return false
}
func (s *g1ActivitySpy) MarkFilterIndexBackfillDone() error {
	s.rec.add("activity.MarkFilterIndexBackfillDone")
	return nil
}
func (s *g1ActivitySpy) ClearFilterIndexBackfillDone() error {
	s.rec.add("activity.ClearFilterIndexBackfillDone")
	return nil
}
func (s *g1ActivitySpy) FilterIndexEarliestNanos(context.Context) (int64, bool, error) {
	s.rec.add("activity.FilterIndexEarliestNanos")
	return 0, false, nil
}
func (s *g1ActivitySpy) BackfillFilterIndexWindow(_ context.Context, from, to int64, open bool) (int, error) {
	s.rec.add("activity.BackfillFilterIndexWindow(%d,%d,%t)", from, to, open)
	return 0, nil
}
func (s *g1ActivitySpy) ReconcileFilterIndexCoverage(context.Context, database.FilterIndexProgress) (database.FilterIndexReconcileResult, error) {
	s.rec.add("activity.ReconcileFilterIndexCoverage")
	return database.FilterIndexReconcileResult{}, nil
}

// opsRecSpy is the ops store behind the writer's direct pass-throughs. It embeds
// the real store for everything else, so only the methods named here are
// recorded (and not run): a writer method that reached any OTHER store method
// records nothing and fails the expectation below.
type opsRecSpy struct {
	OpsStore
	rec *storeRec
}

// Unwrap lets database.AsCapability see the real store under the spy.
func (s *opsRecSpy) Unwrap() database.Store { return s.OpsStore.(database.Store) }

func (s *opsRecSpy) CreateAuthor(name string) (*database.Author, error) {
	s.rec.add("ops.CreateAuthor(%s)", name)
	return &database.Author{Name: name}, nil
}
func (s *opsRecSpy) DeleteAuthor(id int) error { s.rec.add("ops.DeleteAuthor(%d)", id); return nil }
func (s *opsRecSpy) DeleteRawBatch(keys []string) error {
	s.rec.add("ops.DeleteRawBatch(%v)", keys)
	return nil
}
func (s *opsRecSpy) SetRaw(key string, value []byte) error {
	s.rec.add("ops.SetRaw(%s,%s)", key, value)
	return nil
}
func (s *opsRecSpy) ModifyBookAuthors(bookID string, _ func([]database.BookAuthor) ([]database.BookAuthor, error)) ([]database.BookAuthor, error) {
	s.rec.add("ops.ModifyBookAuthors(%s)", bookID)
	return nil, nil
}
func (s *opsRecSpy) ModifyBook(id string, _ func(*database.Book) error) (*database.Book, error) {
	s.rec.add("ops.ModifyBook(%s)", id)
	return &database.Book{ID: id}, nil
}

// Every direct pass-through of the group-1 writer reaches the store method of the
// same name, with the arguments it was given, on the store it belongs to. The
// others (the journal, merge, move and credits writers) go through helpers that
// take their own types, which a sibling cannot be swapped for without a type
// error. M1 (Mark for Clear) is the swap this cell exists for.
func TestBooksT6G1Writer_EveryDirectCallReachesTheStoreMethodOfTheSameName(t *testing.T) {
	s, _ := g2Fixture(t)
	rec := &storeRec{}
	in := g1TestInputs(s, nil)
	in.Activity = &g1ActivitySpy{rec: rec}
	d, err := newT6G1Deps(&opsRecSpy{OpsStore: s, rec: rec}, g1NoRuns{}, in, g1TestKey)
	require.NoError(t, err)
	w := g1Writer(t, d, &booksGateRecorder{})
	calls := g1WriterCalls("bruce")

	want := map[string]string{
		"ClearFilterIndexBackfillDone": "activity.ClearFilterIndexBackfillDone",
		"MarkFilterIndexBackfillDone":  "activity.MarkFilterIndexBackfillDone",
		"BackfillFilterIndexWindow":    "activity.BackfillFilterIndexWindow(0,1,false)",
		"ReconcileFilterIndexCoverage": "activity.ReconcileFilterIndexCoverage",
		"CreateAuthor":                 "ops.CreateAuthor(Selina Kyle)",
		"DeleteAuthor":                 "ops.DeleteAuthor(424242)",
		"DeleteRawBatch":               "ops.DeleteRawBatch([ref_src:gotham])",
		"SetRaw":                       "ops.SetRaw(ref_src:gotham,{})",
		"ModifyBookAuthors":            "ops.ModifyBookAuthors(bruce)",
		"ModifyBook":                   "ops.ModifyBook(bruce)",
	}
	for method, expect := range want {
		t.Run(method, func(t *testing.T) {
			rec.take()
			require.NoError(t, calls[method](w))
			require.Equal(t, []string{expect}, rec.take())
		})
	}
}
