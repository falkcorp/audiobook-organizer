// file: core/internal/executor/result_limit_test.go
// version: 0.1.0
// guid: 91c5e7a3-2d48-4b06-8f17-c3a09b5d6e41
// last-edited: 2026-11-28

package executor

import (
	"strings"
	"sync/atomic"
	"testing"

	"github.com/falkcorp/mediacore/tasks"
)

// ResultLimit is the batch limit the store enforces less the run's own record
// and a small allowance (F5-18 D-d, d1): a real, non-constant budget just under
// the limit, and the ok that tells a caller the host knows.
func TestResultLimit_IsTheStoresLimitLessTheRunsOwnRecord(t *testing.T) {
	var n atomic.Int64
	var known atomic.Bool
	def := taskDef("gotham.ledger", func(rc *tasks.RC, _ noParams) (string, error) {
		v, ok := rc.ResultLimit()
		n.Store(int64(v))
		known.Store(ok)
		return "tallied", nil
	})
	h := newLimitedHarness(t, []tasks.Definition{def}, nil)
	id := h.start("gotham.ledger", tasks.StartRequest{})
	h.waitState(id, tasks.StateSucceeded)
	if !known.Load() {
		t.Fatal("ResultLimit reported the host does not know the limit")
	}
	got := n.Load()
	if lo, hi := int64(bigLimit-16<<10), int64(bigLimit-eventAndIndexAllowance); got <= lo || got >= hi {
		t.Fatalf("ResultLimit = %d, want between %d and %d (the %d-byte store limit less the record and the %d-byte allowance)",
			got, lo, hi, bigLimit, eventAndIndexAllowance)
	}
}

// A host without a storage handle says so, so a caller keeps its own bound.
func TestResultLimit_UnknownWithoutAStorageHandle(t *testing.T) {
	var known atomic.Bool
	known.Store(true)
	def := taskDef("gotham.ledger", func(rc *tasks.RC, _ noParams) (string, error) {
		_, ok := rc.ResultLimit()
		known.Store(ok)
		return "tallied", nil
	})
	h := newLimitedHarness(t, []tasks.Definition{def}, func(o *Options) { o.Keyspace = nil })
	h.waitState(h.start("gotham.ledger", tasks.StartRequest{}), tasks.StateSucceeded)
	if known.Load() {
		t.Fatal("ResultLimit reported ok with no storage handle")
	}
}

// The limit is exact enough to build on (d2): a Result of exactly ResultLimit
// bytes commits as the run's end, succeeded, and one 64 KiB larger is refused
// and falls to the bounded record. This pins the formula against the codec's
// real framing, not the arithmetic.
func TestResultLimit_PinsWhatTheStoreAccepts(t *testing.T) {
	text := func(total int) string { return strings.Repeat("g", total-2) } // the JSON string is total bytes with its quotes
	body := func(extra int) func(*tasks.RC, noParams) (string, error) {
		return func(rc *tasks.RC, _ noParams) (string, error) {
			n, _ := rc.ResultLimit()
			return text(n + extra), nil
		}
	}
	h := newLimitedHarness(t, []tasks.Definition{
		taskDef("gotham.exact", body(0)),
		taskDef("gotham.over", body(64<<10)),
	}, nil)

	exact := h.start("gotham.exact", tasks.StartRequest{})
	if got := h.waitState(exact, tasks.StateSucceeded, tasks.StateFailed); got.State != tasks.StateSucceeded {
		t.Fatalf("a Result of exactly ResultLimit bytes ended %s/%q: %s", got.State, got.Reason, got.Error)
	}
	over := h.start("gotham.over", tasks.StartRequest{})
	got := h.waitState(over, tasks.StateSucceeded, tasks.StateFailed)
	if got.State != tasks.StateFailed || got.Reason != reasonEndNotStored {
		t.Fatalf("a Result 64 KiB past ResultLimit ended %s/%q, want failed/%s", got.State, got.Reason, reasonEndNotStored)
	}
}
