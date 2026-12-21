// file: internal/repairs/book_locks_test.go
// guid: 2b62f69f-59b3-4a28-b404-d8169faad69c

package repairs

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

type lockProbe struct {
	*trimFixer
	grow   [][]string
	calls  int
	target string
}

func (f *lockProbe) Replan(ctx context.Context, p json.RawMessage, r Row, rep Reporter) (Row, error) {
	fresh, err := f.trimFixer.Replan(ctx, p, r, rep)
	if f.calls < len(f.grow) {
		fresh.BookIDs = append(fresh.BookIDs, f.grow[f.calls]...)
	}
	f.calls++
	return fresh, err
}

func (f *lockProbe) Apply(ctx context.Context, w *Writer, r Row) error {
	if err := CheckBooks(w, f.target); err != nil {
		return errors.Join(ErrPartiallyApplied, err)
	}
	return f.trimFixer.Apply(ctx, w, r)
}

func TestRepairsBookGrowth(t *testing.T) {
	for _, tc := range []struct {
		name  string
		grow  [][]string
		want  string
		calls int
	}{
		{"stable union", [][]string{{"b2"}, {"b2"}}, OutcomeApplied, 2},
		{"second growth", [][]string{{"b2"}, {"b3"}}, OutcomeChangedSincePlan, 2},
		{"outside row", nil, OutcomeRetryLater, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newMemStore()
			seed(s)
			f := &lockProbe{trimFixer: &trimFixer{s: s}, grow: tc.grow, target: "b2"}
			plan := planFor(t, s, f)
			res, err := RunApply(t.Context(), f, plan, "plan", []string{"b1"}, false, deps(s, &fakeStandDown{renewsLeft: -1}), nopReporter{})
			require.NoError(t, err)
			require.Equal(t, tc.want, res.Rows[0].Outcome)
			require.Equal(t, tc.calls, f.calls)
			if tc.want != OutcomeApplied {
				require.Empty(t, s.history)
			}
		})
	}
}

type groupGuard struct{ *memStore }

func (g groupGuard) GetBooksByVersionGroup(string) ([]database.Book, error) {
	return []database.Book{{ID: "b1"}, {ID: "member"}}, nil
}

func TestRepairWaitsOnlyForItsVersionGroup(t *testing.T) {
	s := newMemStore()
	seed(s)
	gid := "g"
	s.books["b1"].VersionGroupID = &gid
	f := &trimFixer{s: s}
	plan := planFor(t, s, f)
	d := deps(s, &fakeStandDown{renewsLeft: -1})
	d.Guard = groupGuard{s}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	release, err := booklock.Hold(ctx, "member")
	require.NoError(t, err)
	defer func() {
		if release != nil {
			release()
		}
	}()
	done := make(chan error, 1)
	go func() {
		_, err := RunApply(ctx, f, plan, "plan", []string{"b1", "b2"}, false, d, nopReporter{})
		done <- err
	}()
	require.Eventually(t, func() bool { return s.title("b2") == "Two" }, 3*time.Second, time.Millisecond)
	require.Equal(t, " One ", s.title("b1"))
	release()
	release = nil
	require.NoError(t, <-done)
	require.Equal(t, "One", s.title("b1"))
}

func TestRepairWriterRejectsUnlockedBook(t *testing.T) {
	s := newMemStore()
	seed(s)
	w := deps(s, nil).Writer
	tracker := new(booklock.Tracker)
	release, err := tracker.Hold(t.Context(), "b1")
	require.NoError(t, err)
	defer release()
	w.trackBooks("probe", tracker)
	_, err = w.Modify("b2", func(*database.Book) error { t.Fatal("unlocked write"); return nil })
	for _, err := range []error{err, w.MoveBookFiles(nil, "b1", "b2"), w.MoveBookFiles(nil, "b2", "b1"), w.Journal("b2", "metadata_update", "title", "", ""), w.Recompute("b2"), BeatBooks(w, "follow", "b1", "b2")} {
		require.ErrorIs(t, err, ErrRetryLater)
		require.ErrorIs(t, err, booklock.ErrNotHeld)
	}
	require.Zero(t, w.Writes())
}
