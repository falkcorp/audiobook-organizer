// file: core/internal/executor/view_race_test.go
// version: 1.0.0
// guid: 8567b444-cc8a-425e-a6f3-429d6d3b2f4e
// last-edited: 2026-11-28

package executor

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/falkcorp/mediacore/metrics"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// TestRuns_ARangedSeqIsSafeToRangeConcurrently (F5-18 reach N-b): the iterator
// Runs returns may be ranged more than once, and from more than one goroutine.
// The per-kind memo its viewer keeps is a plain map, so the viewer is built
// inside the iterator, once per range; built once per call it is one map written
// by every goroutine that ranges the Seq. Both ranges must also see the same
// runs. Run under -race. Killed by building the viewer outside the closure.
func TestRuns_ARangedSeqIsSafeToRangeConcurrently(t *testing.T) {
	h := reachHarness(t, nil)
	var recs []tasks.RunRecord
	for i := range 6 {
		kind := tasks.Kind("gotham.patrol")
		if i%2 == 1 {
			kind = "gotham.cowl" // a second kind, so the memo gets a second write
		}
		recs = append(recs, doneRun(fmt.Sprintf("race-%d", i), kind, tasks.StateSucceeded))
	}
	importRuns(t, h, recs)

	for round := range 20 {
		seq := h.e.Runs(adminCtx(), tasks.RunQuery{})
		var wg sync.WaitGroup
		got := make([]int, 2)
		start := make(chan struct{})
		for g := range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				for range seq {
					got[g]++
				}
			}()
		}
		close(start)
		wg.Wait()
		if got[0] != 6 || got[1] != 6 {
			t.Fatalf("round %d: two ranges of one Seq saw %v runs, want 6 each", round, got)
		}
	}
}

// opsMetrics is a harness whose executor records its instruments on a fresh
// provider, and the provider to read them from.
func opsMetrics(t *testing.T, edit func(*Options)) (*harness, *metrics.Provider) {
	t.Helper()
	p, err := metrics.New(context.Background(), metrics.Options{AppID: "gotham", MetricNamespace: "gotham", Prometheus: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Shutdown(context.Background()) })
	sc, err := p.Core("ops", Attributes()...)
	if err != nil {
		t.Fatal(err)
	}
	return reachHarness(t, func(o *Options) {
		o.Metrics, o.InstrumentsOff = sc, false
		if edit != nil {
			edit(o)
		}
	}), p
}

// TestMayView_UnreadableSnapshotCounters (F5-18 reach N-a): a snapshot the store
// cannot be read for is hidden under reason "snapshot unreadable" (the line
// carries the error), counts in hidden_kind_reads and IS damage
// (undecodable_records{family=definition_snapshot}). A read the request's own
// context cut short is hidden the same way but is NOT damage: a canceled request
// must not raise the alert a corrupt snapshot would. Killed by counting every
// read error, and by not counting the store's.
func TestMayView_UnreadableSnapshotCounters(t *testing.T) {
	const kind = tasks.Kind("gotham.retired")
	t.Run("a store read error is damage", func(t *testing.T) {
		// A zero Keyspace refuses every read with storage.ErrInvalidKeyspace.
		h, p := opsMetrics(t, func(o *Options) { o.Keyspace = &storage.Keyspace{} })
		_, who := h.e.caller(adminCtx())
		if h.e.viewer(adminCtx(), who).may(kind) {
			t.Fatal("a kind whose snapshot cannot be read was viewable")
		}
		if got := opsCounter(t, p, "hidden_kind_reads", "reason", reasonViewUnreadable); got != 1 {
			t.Errorf("hidden_kind_reads{reason=%q} = %v, want 1", reasonViewUnreadable, got)
		}
		if got := opsCounter(t, p, "undecodable_records", "family", "definition_snapshot"); got != 1 {
			t.Errorf("undecodable_records{family=definition_snapshot} = %v after a store read error, want 1", got)
		}
	})
	t.Run("a canceled request is not damage", func(t *testing.T) {
		h, p := opsMetrics(t, nil)
		ctx, cancel := context.WithCancel(adminCtx())
		cancel()
		_, who := h.e.caller(adminCtx())
		if h.e.viewer(ctx, who).may(kind) {
			t.Fatal("a kind whose snapshot was not read was viewable")
		}
		if got := opsCounter(t, p, "hidden_kind_reads", "reason", reasonViewUnreadable); got != 1 {
			t.Errorf("hidden_kind_reads{reason=%q} = %v after a canceled read, want 1 (still hidden)", reasonViewUnreadable, got)
		}
		if got := opsCounter(t, p, "undecodable_records", "family", "definition_snapshot"); got != 0 {
			t.Errorf("undecodable_records{family=definition_snapshot} = %v after a canceled read, want 0", got)
		}
		if _, _, _, err := h.e.storedView(ctx, kind); !errors.Is(err, context.Canceled) {
			t.Errorf("storedView on a canceled context returned %v, want context.Canceled", err)
		}
	})
}
