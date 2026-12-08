// file: core/internal/executor/end_ladder_rungs_test.go
// version: 0.1.0
// guid: 8a3f6d12-4e07-4b95-9c58-1d2e7b0a6f93
// last-edited: 2026-11-28

package executor

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// Only the minimal rung stores: the cells below refuse every terminal move
// whose Error is not the minimal rung's constant text, so rungs 1 and 2 both
// fail and rung 3 is what commits. Each outcome keeps its meaning at that rung.
func TestRefusedEnd_MinimalRungKeepsEachOutcomesMeaning(t *testing.T) {
	why := fmt.Errorf("the Batmobile ran out of fuel")
	for _, c := range []struct {
		name       string
		cancel     bool
		ret        func() (string, error)
		wantState  tasks.RunState
		wantReason string
	}{
		// A success has no Result to stand on at this rung: failed, naming why.
		{"succeeded", false, func() (string, error) { return "case closed", nil }, tasks.StateFailed, reasonEndNotStored},
		// A cancel is never rewritten into a failure.
		{"canceled", true, nil, tasks.StateCanceled, reasonCancel},
		{"failed", false, func() (string, error) { return "", why }, tasks.StateFailed, reasonError},
	} {
		t.Run(c.name, func(t *testing.T) {
			started := make(chan struct{}, 1)
			def := taskDef("gotham.chase", func(rc *tasks.RC, _ noParams) (string, error) {
				started <- struct{}{}
				if c.cancel {
					<-rc.Context().Done()
					return "", context.Cause(rc.Context())
				}
				return c.ret()
			})
			r := newFaultRig(t, []tasks.Definition{def}, true, nil)
			r.faults.refusing(refuseTo(minimalText, tasks.StateSucceeded, tasks.StateFailed, tasks.StateCanceled))
			id := r.start("gotham.chase", tasks.StartRequest{})
			<-started
			if c.cancel {
				if err := r.x.Cancel(context.Background(), id); err != nil {
					t.Fatal(err)
				}
			}
			rec := r.waitState(id, tasks.StateSucceeded, tasks.StateFailed, tasks.StateCanceled)
			if rec.State != c.wantState || rec.Reason != c.wantReason {
				t.Fatalf("the minimal rung stored %s/%q (%q), want %s/%s", rec.State, rec.Reason, rec.Error, c.wantState, c.wantReason)
			}
			if !minimalText(rec.Error) {
				t.Fatalf("Error %q is not the minimal rung's text: another rung stored it", rec.Error)
			}
			if _, held := r.e.heldEnd(id); held {
				t.Fatal("a stored end is still held")
			}
		})
	}
}

// A progress label that alone is past the batch limit refuses the full rung,
// and a later rung still stores: the fallbacks keep the stored row's progress,
// they do not copy the attempt's in-memory label (a bounded rung that did would
// be refused for the same size and fall to a hold).
func TestRefusedEnd_AnOversizedNoteLabelDoesNotFollowTheEndDownTheRungs(t *testing.T) {
	label := strings.Repeat("n", 2*bigLimit)
	def := taskDef("gotham.ledger", func(rc *tasks.RC, _ noParams) (string, error) {
		rc.Progress().Note(label)
		return "tallied", nil
	})
	h := newLimitedHarness(t, []tasks.Definition{def}, nil)
	id := h.start("gotham.ledger", tasks.StartRequest{})
	h.idle(id)
	rec := h.get(id)
	if !rec.State.Terminal() {
		t.Fatalf("the run is %s: its end was refused at every rung (held %v)", rec.State, func() bool { _, ok := h.e.heldEnd(id); return ok }())
	}
	if rec.State != tasks.StateFailed || rec.Reason != reasonEndNotStored {
		t.Fatalf("ended %s/%q (%.120s), want failed/%s", rec.State, rec.Reason, rec.Error, reasonEndNotStored)
	}
	if len(rec.Current) >= bigLimit {
		t.Fatalf("the stored record kept a %d-byte progress label", len(rec.Current))
	}
}

// A storage-level conflict that outlasts WriteRuns' retries is a conflict, not a
// size or disk refusal (N1): the ladder stops at the full rung instead of
// storing a failed record for a success, the end is held, and once the
// contention clears the retry stores the run's real outcome.
func TestRefusedEnd_AStorageConflictThatOutlastsTheRetriesDoesNotDowngradeASuccess(t *testing.T) {
	def := taskDef("gotham.vigil", okBody)
	r := newFaultRig(t, []tasks.Definition{def}, true, nil)
	r.faults.refusing(func(_ tasks.Expect, next tasks.RunRecord) error {
		if next.State.Terminal() {
			return fmt.Errorf("commit: %w", storage.ErrConflict)
		}
		return nil
	})
	id := r.start("gotham.vigil", tasks.StartRequest{})
	eventually(t, "the end to be held", func() bool { _, held := r.e.heldEnd(id); return held })
	if got, _ := r.logs.attr(id, "fault"); got != "conflict" {
		t.Fatalf("hold logged fault %q, want conflict", got)
	}
	if rec := r.get(id); rec.State != tasks.StateRunning {
		t.Fatalf("the row is %s while its end is held, want running", rec.State)
	}
	r.faults.heal()
	rec := r.waitState(id, tasks.StateSucceeded, tasks.StateFailed)
	if rec.State != tasks.StateSucceeded {
		t.Fatalf("the held success ended %s/%q (%s): a conflict walked the ladder down to a failure", rec.State, rec.Reason, rec.Error)
	}
	if string(rec.Result) != `"case closed"` {
		t.Fatalf("Result %q, want the body's own", rec.Result)
	}
}

// A stopping row that HAS an attempt is still answered "already stopping" by a
// repeat Cancel, and the row is not ended (c6, the negative half): only a row
// nothing in this process executes is ended by a cancel.
func TestCancel_RepeatOnAStoppingRowWithAnAttemptDoesNotEndIt(t *testing.T) {
	started := make(chan struct{}, 1)
	stuck := make(chan struct{})
	def := taskDef("gotham.stakeout", func(*tasks.RC, noParams) (string, error) {
		started <- struct{}{}
		<-stuck // deaf to the stop, and the grace below never runs out
		return "", nil
	}, withCancel(tasks.Cooperative(time.Hour)))
	h := newHarness(t, []tasks.Definition{def}, withPrincipal)
	t.Cleanup(func() { close(stuck) })
	id := h.start("gotham.stakeout", tasks.StartRequest{})
	<-started
	if err := h.x.Cancel(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if rec := h.get(id); rec.State != tasks.StateStopping || rec.Reason != reasonCancel {
		t.Fatalf("after the first Cancel the row is %s/%q, want stopping/cancel", rec.State, rec.Reason)
	}
	if err := h.x.Cancel(context.Background(), id); err != nil {
		t.Fatalf("a repeat Cancel answered %v, want nil (already stopping)", err)
	}
	h.stays(id, tasks.StateStopping, 100*time.Millisecond)
}

// A Result of exactly ResultLimit bytes commits even after a large Note label
// (S2): the limit measures the record the end stores, which carries the
// attempt's progress, not the record the claim read.
func TestResultLimit_MeasuresTheRecordTheEndStoresNotTheOneClaimed(t *testing.T) {
	label := strings.Repeat("n", 32<<10)
	def := taskDef("gotham.ledger", func(rc *tasks.RC, _ noParams) (string, error) {
		rc.Progress().Note(label)
		n, _ := rc.ResultLimit()
		return strings.Repeat("g", n-2), nil
	})
	h := newLimitedHarness(t, []tasks.Definition{def}, nil)
	id := h.start("gotham.ledger", tasks.StartRequest{})
	got := h.waitState(id, tasks.StateSucceeded, tasks.StateFailed)
	if got.State != tasks.StateSucceeded {
		t.Fatalf("a Result of exactly ResultLimit bytes after a 32 KiB Note ended %s/%q: %.160s", got.State, got.Reason, got.Error)
	}
}

// The limit is tight (N3): a Result exactly 4 KiB past ResultLimit is refused.
// The allowance leaves room for the run event and index entries, which are far
// smaller than 4 KiB, so a limit that gave away more (a doubled allowance)
// would accept this one.
func TestResultLimit_ARunPastTheAllowanceIsRefused(t *testing.T) {
	def := taskDef("gotham.over", func(rc *tasks.RC, _ noParams) (string, error) {
		n, _ := rc.ResultLimit()
		return strings.Repeat("g", n+4096-2), nil
	})
	h := newLimitedHarness(t, []tasks.Definition{def}, nil)
	id := h.start("gotham.over", tasks.StartRequest{})
	got := h.waitState(id, tasks.StateSucceeded, tasks.StateFailed)
	if got.State != tasks.StateFailed || got.Reason != reasonEndNotStored {
		t.Fatalf("a Result 4096 bytes past ResultLimit ended %s/%q, want failed/%s", got.State, got.Reason, reasonEndNotStored)
	}
}
