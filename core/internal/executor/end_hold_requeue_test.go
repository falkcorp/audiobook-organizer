// file: core/internal/executor/end_hold_requeue_test.go
// version: 0.1.1
// guid: 0d7b4a38-6c19-4e52-8f03-b2a95e1c7d46
// last-edited: 2026-11-28

package executor

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/tasks"
)

// A release the store refuses is held and logged, not a crash (F5-18 D-c, B1
// of the review): the claim path reaches release before the attempt has a
// logger, and the hold took its logger from the attempt.
func TestReleaseRefused_BeforeTheAttemptHasALoggerHoldsAndDoesNotPanic(t *testing.T) {
	r := newFaultRig(t, []tasks.Definition{taskDef("gotham.vigil", okBody)}, false, nil)
	id, rec, a := r.claim("gotham.vigil", tasks.StartRequest{})
	r.faults.refusing(refuseTo(nil, tasks.StateQueued))
	defer func() {
		if p := recover(); p != nil {
			t.Fatalf("a release storage refused took the caller down: %v", p)
		}
	}()
	r.e.release(a, rec)
	if _, held := r.e.heldEnd(id); !held {
		t.Fatal("the refused release was not held")
	}
	if got, ok := r.logs.attr(id, "intended_state"); !ok || got != string(tasks.StateQueued) {
		t.Fatalf("hold logged intended_state %q (logged %v), want queued", got, ok)
	}
	if n := r.logs.naming(id); n != 1 {
		t.Fatalf("%d ERROR lines carry the run id, want 1", n)
	}
}

// The same refusal reached through startAttempt, the path the claim really
// takes when Shutdown or a stand-down overtakes it: the attempt has a logger by
// the time anything on it can release.
func TestStartAttempt_ReleaseRefusedOnShutdownHoldsAndLeavesALogger(t *testing.T) {
	r := newFaultRig(t, []tasks.Definition{taskDef("gotham.vigil", okBody)}, false, nil)
	id, rec, a := r.claim("gotham.vigil", tasks.StartRequest{})
	r.faults.refusing(refuseTo(nil, tasks.StateQueued))
	r.e.mu.Lock()
	r.e.shutting = true
	r.e.mu.Unlock()
	defer func() {
		if p := recover(); p != nil {
			t.Fatalf("startAttempt's release refusal took the dispatcher down: %v", p)
		}
	}()
	r.e.startAttempt(a, rec)
	if _, held := r.e.heldEnd(id); !held {
		t.Fatal("the refused release was not held")
	}
	if a.log == nil {
		t.Fatal("startAttempt returned through its release path with no attempt logger")
	}
}

// An abandon storage refuses is held and logged with the abandon's own intent:
// the attempt's grace ran out, nothing in this process can still end the row,
// and the zombie is fenced.
func TestAbandonRefused_IsHeldWithItsIntentAndRetried(t *testing.T) {
	started := make(chan tasks.RunID, 1)
	stuck := make(chan struct{})
	def := taskDef("gotham.stakeout", func(rc *tasks.RC, _ noParams) (string, error) {
		started <- rc.RunID()
		<-stuck // deaf to the stop: only the abandon ends the row
		return "", nil
	}, withCancel(tasks.Cooperative(30*time.Millisecond)))
	r := newFaultRig(t, []tasks.Definition{def}, true, nil)
	t.Cleanup(func() { close(stuck) })
	id := r.start("gotham.stakeout", tasks.StartRequest{})
	<-started
	r.faults.refusing(func(want tasks.Expect, next tasks.RunRecord) error {
		if next.FenceEpoch != want.FenceEpoch { // the abandon's fence bump (the claim's came before)
			return errDisk
		}
		return nil
	})
	if err := r.x.Cancel(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the abandon to be held", func() bool { _, held := r.e.heldEnd(id); return held })
	if got, _ := r.logs.attr(id, "intended_state"); got != string(tasks.StateCanceled) {
		t.Fatalf("abandon hold logged intended_state %q, want canceled", got)
	}
	if n := r.logs.naming(id); n != 1 {
		t.Fatalf("%d ERROR lines carry the run id, want 1", n)
	}
	r.faults.heal()
	if got := r.waitState(id, tasks.StateCanceled); got.Reason != reasonCancel {
		t.Fatalf("the held abandon ended the run %s/%q, want canceled/cancel", got.State, got.Reason)
	}
	eventually(t, "the hold to clear", func() bool { _, held := r.e.heldEnd(id); return !held })
}

// A Cancel that rewrites stopping{quiesce} to {cancel} on an abandon-held row
// whose zombie is still registered does not clear the hold (N2): the row is
// still stopping, the zombie is fenced and nothing else will end it. The held
// abandon then ends it canceled, not interrupted_quiesced over the cancel.
func TestAbandonHold_SurvivesACancelThatOnlyRewritesTheReason(t *testing.T) {
	started := make(chan tasks.RunID, 1)
	stuck := make(chan struct{})
	def := taskDef("gotham.stakeout", func(rc *tasks.RC, _ noParams) (string, error) {
		started <- rc.RunID()
		<-stuck
		return "", nil
	}, withCancel(tasks.Cooperative(time.Hour)))
	r := newFaultRig(t, []tasks.Definition{def}, true, nil)
	t.Cleanup(func() { close(stuck) })
	id := r.start("gotham.stakeout", tasks.StartRequest{})
	<-started
	if _, err := r.e.move(context.Background(), id, func(cur tasks.RunRecord) (tasks.RunRecord, tasks.RunEvent, error) {
		next := cur
		next.State, next.Reason = tasks.StateStopping, reasonQuiesce
		return next, tasks.RunEvent{Event: "stop", Reason: reasonQuiesce}, nil
	}, nil); err != nil {
		t.Fatal(err)
	}
	r.faults.refusing(func(want tasks.Expect, next tasks.RunRecord) error {
		if next.FenceEpoch != want.FenceEpoch {
			return errDisk
		}
		return nil
	})
	r.e.mu.Lock()
	a := r.e.running[id]
	r.e.mu.Unlock()
	r.e.abandon(a, tasks.StateInterruptedQuiesced, reasonQuiesce)
	if _, held := r.e.heldEnd(id); !held {
		t.Fatal("the refused abandon was not held")
	}
	if err := r.x.Cancel(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if rec := r.get(id); rec.State != tasks.StateStopping || rec.Reason != reasonCancel {
		t.Fatalf("after Cancel the row is %s/%q, want stopping/cancel", rec.State, rec.Reason)
	}
	if _, held := r.e.heldEnd(id); !held {
		t.Fatal("a Cancel that left the row stopping dropped the hold: nothing will end the row now")
	}
	r.faults.heal()
	if got := r.waitState(id, tasks.StateCanceled); got.Reason != reasonCancel {
		t.Fatalf("the held abandon ended the run %s/%q, want canceled/cancel (the cancel is final)", got.State, got.Reason)
	}
}

// An identical start folds into a run whose release is held (S1): the run goes
// back to the queue when storage heals, and a second run of the same work
// beside it is the duplicate the fold exists to prevent.
func TestReleaseHold_AnIdenticalStartFoldsIntoItAndLeavesOneQueuedRun(t *testing.T) {
	r := newFaultRig(t, []tasks.Definition{taskDef("gotham.vigil", okBody)}, false, nil)
	id, rec, a := r.claim("gotham.vigil", tasks.StartRequest{})
	r.faults.refusing(refuseTo(nil, tasks.StateQueued))
	r.e.release(a, rec)
	if _, held := r.e.heldEnd(id); !held {
		t.Fatal("the refused release was not held")
	}
	ref, err := r.x.Start(asAll(), "gotham.vigil", tasks.StartRequest{Mode: tasks.ModeRequestLive})
	if err != nil {
		t.Fatal(err)
	}
	if !ref.Existing || ref.ID != id {
		t.Fatalf("an identical start beside a held release answered %+v, want existing, the held run %s", ref, id)
	}
	r.faults.heal()
	r.e.retryHeldEnds(context.Background())
	if n := r.queuedRuns("gotham.vigil"); n != 1 {
		t.Fatalf("%d queued runs after the heal, want exactly 1", n)
	}
	if got := r.get(id); got.State != tasks.StateQueued {
		t.Fatalf("the held run is %s after the heal, want queued", got.State)
	}
	if _, held := r.e.heldEnd(id); held {
		t.Fatal("the release is still held after it was stored")
	}
}

// A held end that terminates the run is still not folded into (the original
// rule): here a release whose edit cancels a stopping{cancel} row. The log
// names what the edit will do, canceled, not the queued the release was after
// (N6), and the fold reads the same value.
func TestReleaseHold_OfACanceledClaimNamesCanceledAndIsNotFoldedInto(t *testing.T) {
	r := newFaultRig(t, []tasks.Definition{taskDef("gotham.vigil", okBody)}, false, nil)
	id, rec, a := r.claim("gotham.vigil", tasks.StartRequest{})
	if _, err := r.e.move(context.Background(), id, func(cur tasks.RunRecord) (tasks.RunRecord, tasks.RunEvent, error) {
		next := cur
		next.State, next.Reason = tasks.StateStopping, reasonCancel
		return next, tasks.RunEvent{Event: "cancel", Reason: reasonCancel}, nil
	}, nil); err != nil {
		t.Fatal(err)
	}
	r.faults.refusing(refuseTo(nil, tasks.StateCanceled))
	r.e.release(a, rec)
	if _, held := r.e.heldEnd(id); !held {
		t.Fatal("the refused release was not held")
	}
	if got, _ := r.logs.attr(id, "intended_state"); got != string(tasks.StateCanceled) {
		t.Fatalf("hold logged intended_state %q, want canceled: the edit cancels this row", got)
	}
	ref, err := r.x.Start(asAll(), "gotham.vigil", tasks.StartRequest{Mode: tasks.ModeRequestLive})
	if err != nil {
		t.Fatal(err)
	}
	if ref.Existing || ref.ID == id {
		t.Fatalf("a start folded into a hold that cancels the run: %+v", ref)
	}
}

// A yield whose re-queue storage refuses is held, logged as the queued it is
// (it said failed before), and folded into; a start by another actor is not,
// under SameActorOnly, exactly as for the queued run.
func TestYieldHold_NamesQueuedAndFoldsUnderTheQueuedRule(t *testing.T) {
	var calls atomic.Int32
	bruce := tasks.Actor{UserID: "bruce", AuthMethod: "session"}
	selina := tasks.Actor{UserID: "selina", AuthMethod: "session"}
	def := taskDef("gotham.casework", func(rc *tasks.RC, _ noParams) (string, error) {
		if calls.Add(1) > 1 {
			return "case closed", nil
		}
		rc.Progress().Set(3, tasks.Known(10))
		if err := rc.Checkpoint(map[string]int{"page": 3}); err != nil {
			return "", err
		}
		return "", tasks.ErrContinueInPlace
	}, func(c *tasks.Common) { c.Dedupe = tasks.DedupePolicy{SameActorOnly: true} })
	r := newFaultRig(t, []tasks.Definition{def}, true, nil)
	r.faults.refusing(func(want tasks.Expect, next tasks.RunRecord) error {
		if want.State == tasks.StateRunning && next.State == tasks.StateQueued { // the yield's re-queue
			return errDisk
		}
		return nil
	})
	bref, err := r.x.Start(asKit(bruce), "gotham.casework", tasks.StartRequest{Mode: tasks.ModeRequestLive, Actor: bruce})
	if err != nil {
		t.Fatal(err)
	}
	id := bref.ID
	eventually(t, "the yield to be held", func() bool { _, held := r.e.heldEnd(id); return held })
	// The hold is recorded before its log line is written, so wait for the line
	// rather than read it once (a loaded -race runner saw it empty).
	eventually(t, "the yield hold to be logged", func() bool { _, ok := r.logs.attr(id, "intended_state"); return ok })
	if got, _ := r.logs.attr(id, "intended_state"); got != string(tasks.StateQueued) {
		t.Fatalf("yield hold logged intended_state %q, want queued", got)
	}
	probe := func(by tasks.Actor) tasks.RunRef {
		ref, err := r.x.Start(asKit(by), "gotham.casework", tasks.StartRequest{Mode: tasks.ModeRequestLive, Actor: by})
		if err != nil {
			t.Fatal(err)
		}
		return ref
	}
	if ref := probe(selina); ref.Existing || ref.ID == id {
		t.Fatalf("another actor's start folded into bruce's held yield under SameActorOnly: %+v", ref)
	}
	if ref := probe(bruce); !ref.Existing || ref.ID != id {
		t.Fatalf("the same actor's start answered %+v, want existing, the held yield %s", ref, id)
	}
	r.faults.heal()
	if got := r.waitState(id, tasks.StateSucceeded); got.Yields != 1 {
		t.Fatalf("the yielded run ended %s with %d yields, want succeeded after 1", got.State, got.Yields)
	}
	if n := r.count("gotham.casework"); n != 2 { // bruce's, and selina's separate run
		t.Fatalf("%d runs of the kind, want 2 (the folded start made none)", n)
	}
}

// A held row folds if and only if the same row queued would fold (the
// coordinator's condition on S1): over the same policy, actor, mode and params
// the two answers are one, so a hold is never a way around a rule the queued
// path applies. The queued row is the oracle; nothing here spells the rule.
func TestReleaseHold_FoldsExactlyWhenTheSameRowQueuedWould(t *testing.T) {
	bruce := tasks.Actor{UserID: "bruce", AuthMethod: "session"}
	selina := tasks.Actor{UserID: "selina", AuthMethod: "session"}
	live, preview := tasks.ModeRequestLive, tasks.ModeRequestPreview
	key := func(raw json.RawMessage) (string, error) {
		var p noParams
		err := json.Unmarshal(raw, &p)
		return p.Case, err
	}
	merge := func(cur, incoming json.RawMessage) (json.RawMessage, bool, error) { return incoming, true, nil }
	type probe struct {
		name   string
		mode   tasks.ModeRequest
		params string
		by     tasks.Actor
		fold   bool // pins the oracle itself, so a vacuous pair of "no" cannot pass
	}
	for _, c := range []struct {
		name   string
		pol    tasks.DedupePolicy
		probes []probe
	}{
		{"zero policy", tasks.DedupePolicy{}, []probe{
			{"identical", live, "narrows", bruce, true},
			{"other params", live, "docks", bruce, false},
			{"other mode", preview, "narrows", bruce, false},
		}},
		{"AnyParams", tasks.DedupePolicy{AnyParams: true}, []probe{
			{"other params", live, "docks", bruce, true},
			{"other mode", preview, "docks", bruce, false},
		}},
		{"Key", tasks.DedupePolicy{Key: key}, []probe{
			{"equal key", live, "narrows", bruce, true},
			{"other key", live, "docks", bruce, false},
		}},
		{"Merge", tasks.DedupePolicy{Merge: merge}, []probe{
			{"other params", live, "docks", bruce, true},
			{"other mode", preview, "docks", bruce, false},
		}},
		{"SameActorOnly", tasks.DedupePolicy{SameActorOnly: true}, []probe{
			{"same actor", live, "narrows", bruce, true},
			{"another actor", live, "narrows", selina, false},
		}},
	} {
		for _, p := range c.probes {
			t.Run(c.name+"/"+p.name, func(t *testing.T) {
				outcome := func(held bool) bool {
					def := taskDef("gotham.stakeout", okBody, func(cc *tasks.Common) { cc.Dedupe = c.pol })
					r := newFaultRig(t, []tasks.Definition{def}, false, nil)
					req := tasks.StartRequest{Mode: live, Params: mustParams(t, "narrows"), Actor: bruce}
					var id tasks.RunID
					if held {
						var rec tasks.RunRecord
						var a *attempt
						id, rec, a = r.claim("gotham.stakeout", req)
						r.faults.refusing(refuseTo(nil, tasks.StateQueued))
						r.e.release(a, rec)
						if _, ok := r.e.heldEnd(id); !ok {
							t.Fatal("the refused release was not held")
						}
					} else {
						sref, err := r.x.Start(asKit(bruce), "gotham.stakeout", req)
						if err != nil {
							t.Fatal(err)
						}
						id = sref.ID
					}
					ref, err := r.x.Start(asKit(p.by), "gotham.stakeout",
						tasks.StartRequest{Mode: p.mode, Params: mustParams(t, p.params), Actor: p.by})
					if err != nil {
						t.Fatal(err)
					}
					if ref.Existing && ref.ID != id {
						t.Fatalf("held=%v: folded into %s, not the row %s", held, ref.ID, id)
					}
					return ref.Existing
				}
				queued, held := outcome(false), outcome(true)
				if queued != p.fold {
					t.Fatalf("the queued row folds=%v, the case says %v", queued, p.fold)
				}
				if held != queued {
					t.Fatalf("the held row folds=%v where the same row queued folds=%v", held, queued)
				}
			})
		}
	}
}
