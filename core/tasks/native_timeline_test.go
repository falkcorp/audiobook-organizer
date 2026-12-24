// file: core/tasks/native_timeline_test.go
// guid: 46c6b622-f0d7-48cb-ae65-da9dfca2a0ed

package tasks

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/internal/taskstore"
	"github.com/falkcorp/mediacore/storage"
)

func timelineIDs(t testing.TB, e nativeEnv, q TimelineQuery, accept func(Kind) bool) []RunID {
	t.Helper()
	var ids []RunID
	for rec, err := range e.runs.TimelineRuns(context.Background(), q, accept) {
		if err != nil {
			t.Fatalf("TimelineRuns(%+v): %v", q, err)
		}
		ids = append(ids, rec.ID)
	}
	return ids
}

func everyKind(Kind) bool { return true }

// TestTimelineRuns_IsTheFilteredHistory: whatever the window, the filters and
// the limit, the answer is the whole history filtered, sorted and cut. Long runs
// (created far before they finish) are what the early stop must not lose.
func TestTimelineRuns_IsTheFilteredHistory(t *testing.T) {
	e := newNativeEnv(t)
	rng := rand.New(rand.NewPCG(1, 2))
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	kinds := []Kind{"gotham.patrol", "gotham.case", "core.loop"}
	states := append(unfinishedStates(), StateSucceeded, StateSucceeded, StateSucceeded, StateFailed, StateFailed, StateCanceled)
	var all []RunRecord
	b := e.ks.NewIndexedBatch()
	for i := range 400 {
		rec := RunRecord{}
		rec.ID, rec.Kind, rec.State = RunID(fmt.Sprintf("run-%04d", i)), kinds[rng.IntN(len(kinds))], states[rng.IntN(len(states))]
		rec.Created = base.Add(time.Duration(rng.IntN(600)) * time.Minute)
		if rec.State.Terminal() {
			rec.Finished = rec.Created.Add(time.Duration(rng.IntN(5)*rng.IntN(200)) * time.Minute)
		}
		if err := e.runs.Insert(context.Background(), b, rec); err != nil {
			t.Fatal(err)
		}
		all = append(all, rec)
	}
	if err := b.Commit(context.Background(), storage.NoSync); err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(all, func(a, b RunRecord) int { return compareListed(headOf(a), headOf(b)) })

	notLoop := func(k Kind) bool { return k != "core.loop" }
	at := func() time.Time {
		if rng.IntN(3) == 0 {
			return time.Time{}
		}
		return base.Add(time.Duration(rng.IntN(900)) * time.Minute)
	}
	for range 500 {
		q := TimelineQuery{From: at(), To: at(), Limit: 1 + rng.IntN(300)}
		if rng.IntN(3) == 0 {
			q.Kinds = kinds[:1+rng.IntN(2)]
		}
		if rng.IntN(3) == 0 {
			q.States = []RunState{states[rng.IntN(len(states))], states[rng.IntN(len(states))]}
		}
		accept := everyKind
		if rng.IntN(2) == 0 {
			accept = notLoop
		}
		var want []RunID
		for _, r := range all {
			if len(want) < q.Limit && accept(r.Kind) && timelineMatches(q, headOf(r)) {
				want = append(want, r.ID)
			}
		}
		if got := timelineIDs(t, e, q, accept); !slices.Equal(got, want) {
			t.Fatalf("TimelineRuns(%+v) = %d runs %v\nwant %d runs %v", q, len(got), got, len(want), want)
		}
	}
}

// TestTimelineRuns_ReadsOnlyItsWindow: the rows outside the window, and the ones
// a full page makes unnecessary, are not read at all (#5877: every call decoded
// the whole history). They are made undecodable here, so reading one is an error.
func TestTimelineRuns_ReadsOnlyItsWindow(t *testing.T) {
	e := newNativeEnv(t)
	ids := listSeed(t, e, 1000, 8) // newest first, one a minute
	st := taskstore.New(e.ks)
	b := e.ks.NewIndexedBatch()
	for _, id := range ids[60:] {
		if _, _, err := st.ReadForUpdate(context.Background(), b, taskstore.RunKey(string(id))); err != nil {
			t.Fatal(err)
		}
		if err := st.Set(b, taskstore.RunKey(string(id)), []byte("{")); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.Commit(context.Background(), storage.NoSync); err != nil {
		t.Fatal(err)
	}
	newest, err := e.runs.Get(context.Background(), ids[0])
	if err != nil {
		t.Fatal(err)
	}
	if got := timelineIDs(t, e, TimelineQuery{From: newest.Finished.Add(-59 * time.Minute), Limit: 1000}, everyKind); !slices.Equal(got, ids[:60]) {
		t.Errorf("an hour's window = %d runs, want the newest 60", len(got))
	}
	if got := timelineIDs(t, e, TimelineQuery{Limit: 50}, everyKind); !slices.Equal(got, ids[:50]) {
		t.Errorf("no window, limit 50 = %d runs, want the newest 50", len(got))
	}
	// Reading past them reports each and goes on.
	bad := 0
	for _, err := range e.runs.TimelineRuns(context.Background(), TimelineQuery{Limit: 100}, everyKind) {
		if errors.Is(err, ErrRunMalformed) {
			bad++
		}
	}
	if bad != 940 {
		t.Errorf("a walk of everything reported %d undecodable rows, want 940", bad)
	}
}

// BenchmarkTimelineRuns is a day's window over 20,000 runs of 8 KiB, one a minute.
func BenchmarkTimelineRuns(b *testing.B) {
	e := newNativeEnv(b)
	ids := listSeed(b, e, 20000, 8<<10)
	newest, err := e.runs.Get(context.Background(), ids[0])
	if err != nil {
		b.Fatal(err)
	}
	day := newest.Finished.Add(-24 * time.Hour)
	b.Run("indexed", func(b *testing.B) {
		for b.Loop() {
			timelineIDs(b, e, TimelineQuery{From: day, Limit: 1000}, everyKind)
		}
	})
	b.Run("list", func(b *testing.B) {
		for b.Loop() {
			listIDs(e, RunQuery{Limit: 1000})
		}
	})
}
