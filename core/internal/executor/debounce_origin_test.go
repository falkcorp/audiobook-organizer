// file: core/internal/executor/debounce_origin_test.go
// version: 0.1.1
// guid: 5d2b7e94-1c68-4a3f-9e07-b83a6f4c1d25
// last-edited: 2026-12-07

package executor

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// Who starts what a Debounce kind holds (F5-18 Requires/Batchable, commit 8; the
// owner approved the two internal starts that skip the permission check on
// 2026-11-29, item 35):
//
//   - the executor's own flush of the subjects a kind held (originDebounce): the run
//     is the kind's own module's system actor's, records origin "debounce", no
//     grants and no checked children, and is NOT a system origin, so what the run
//     enqueues is judged on Start (cell 11);
//   - the module's own system actor, through its ModuleClient, adding subjects to its
//     own Debounce kind (D1 (i)): no other actor, kind or module takes it (cell 12).
//
// Every caller's arrival is judged on Perms.Start as before: the permission check
// is skipped for these two starts only.

// debounceRig is gotham's two kinds that none of its system actors can start
// without a SystemStart, plus a foreign Debounce kind of arkham:
//
//	gotham.clues       Debounce + SystemStart; Start = core:tasks.manage + core:system.manage + gotham:run;
//	                   Low priority; its body enqueues gotham.relocate and reports the answer
//	gotham.relocate    SystemStart set, no Debounce, the same unholdable Start (a declared child of the flush run)
//	arkham.clues       the same Debounce shape as gotham.clues, another module's
type debounceRig struct {
	*harness
	enq chan error // the answer of the flush run's rc.Enqueue of gotham.relocate
}

var unholdableStart = rbac.AllOf("core:tasks.manage", "core:system.manage", "gotham:run")

func newDebounceRig(t *testing.T) *debounceRig {
	t.Helper()
	r := &debounceRig{enq: make(chan error, 4)}
	debounced := func(kind string, run func(*tasks.RC, tasks.DebounceParams) (string, error)) tasks.Definition {
		c := common(kind, func(c *tasks.Common) {
			c.Debounce = &tasks.Debounce{Window: time.Second, MaxWait: 5 * time.Second}
			c.Perms.Start = unholdableStart
			c.Perms.SystemStart = debounceSysStart
			c.Priority = tasks.PriorityLow
			c.Enqueues = []tasks.Kind{"gotham.relocate"}
		})
		if kind == "arkham.clues" {
			c.Enqueues = nil
			c.Perms.Start = rbac.AllOf("core:tasks.manage", "core:system.manage", "arkham:run")
		}
		return tasks.Task(tasks.Kind(kind), tasks.TaskSpec[tasks.DebounceParams, string]{Common: c, Run: run})
	}
	r.harness = newHarness(t, []tasks.Definition{
		debounced("gotham.clues", func(rc *tasks.RC, _ tasks.DebounceParams) (string, error) {
			_, err := rc.Enqueue("gotham.relocate", noParams{})
			r.enq <- err
			return "case closed", nil
		}),
		debounced("arkham.clues", func(*tasks.RC, tasks.DebounceParams) (string, error) { return "case closed", nil }),
		taskDef("gotham.relocate", okBody, func(c *tasks.Common) {
			c.Perms.Start = unholdableStart
			c.Perms.SystemStart = sysStartReason
		}),
	}, func(o *Options) {
		withPrincipal(o)
		o.Catalog = catalogWith(t, "gotham:run", "arkham:run")
		o.Manifests = []Manifest{{Module: "gotham", Enabled: true}, {Module: "arkham", Enabled: true}}
	})
	return r
}

func (r *debounceRig) params(ids ...string) tasks.StartRequest {
	refs := make([]entity.Ref, len(ids))
	for i, id := range ids {
		refs[i] = clue(id)
	}
	return tasks.StartRequest{Mode: tasks.ModeRequestLive, Params: mustJSON(r.t, tasks.DebounceParams{Subjects: refs})}
}

// TestDebounceFlush_AuthorityIsTheExecutorsAndReachesNoFurther (design cell 11).
// A caller's arrival is judged on Perms.Start: a person without it is refused and
// nothing is held. The flush that starts the held subjects' run is the executor's
// own: the kind's own module's system actor (which cannot hold this Start), origin
// "debounce", no grants, no checked children, the definition's priority; and that
// origin is not a system one, so the run's rc.Enqueue of a declared child that
// itself needs SystemStart is refused.
// Mutants: permitStart skipped for a Debounce kind (the person is admitted);
// the starter stamps the first arrival's grants (Grants not ""); the starter
// hard-codes Normal priority; "debounce" counted as a system origin (the child is
// admitted).
func TestDebounceFlush_AuthorityIsTheExecutorsAndReachesNoFurther(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newDebounceRig(t)
		asSelina := asUser("selina", "gotham:run")
		if _, err := r.x.Start(asSelina, "gotham.clues", r.params("glove")); !isErr(err, tasks.ErrNotPermitted) {
			t.Fatalf("a person without Start adding a subject: %v, want tasks.ErrNotPermitted", err)
		}
		if rows := r.heldRowsOf("gotham.clues"); len(rows) != 0 {
			t.Fatalf("%d rows held after a refused arrival", len(rows))
		}
		asBruce := asUser("bruce", "core:tasks.manage", "core:system.manage", "gotham:run")
		if ref, err := r.x.Start(asBruce, "gotham.clues", r.params("glove")); err != nil || !ref.Debounced {
			t.Fatalf("a person holding Start adding a subject: ref %+v err %v, want held", ref, err)
		}
		time.Sleep(30 * time.Second)
		synctest.Wait()
		recs, _ := r.flushedRuns("gotham.clues")
		if len(recs) != 1 {
			t.Fatalf("%d flushed runs, want 1", len(recs))
		}
		rec := recs[0]
		if rec.Actor != gothamSystem {
			t.Errorf("flush run actor %+v, want gotham's system actor %+v", rec.Actor, gothamSystem)
		}
		if rec.Origin != recordedDebounce || rec.Trigger != tasks.TriggerDebounce || rec.Mode != tasks.ModeLive {
			t.Errorf("flush run origin %q trigger %q mode %v, want %q, %q, Live", rec.Origin, rec.Trigger, rec.Mode, recordedDebounce, tasks.TriggerDebounce)
		}
		if rec.Grants != "" || len(rec.ChildrenChecked) != 0 || len(rec.WindowChecked) != 0 {
			t.Errorf("flush run grants %q children %v window %v, want none (a system actor's run)", rec.Grants, rec.ChildrenChecked, rec.WindowChecked)
		}
		if rec.Priority != tasks.PriorityLow {
			t.Errorf("flush run priority %d, want the definition's Low", rec.Priority)
		}
		select {
		case err := <-r.enq:
			if !isErr(err, tasks.ErrNotPermitted) {
				t.Fatalf("the flush run's rc.Enqueue of a child that needs SystemStart: %v, want tasks.ErrNotPermitted (debounce is not a system origin)", err)
			}
		default:
			t.Fatal("the flush run never reached its rc.Enqueue")
		}
		if n := r.count("gotham.relocate"); n != 0 {
			t.Fatalf("%d gotham.relocate runs, want none", n)
		}
	})
}

// TestDebounceArrival_OnlyTheModulesOwnSystemActorTakesSystemStart (design cell 12,
// D1 (i)): admitsSystemStart admits the arrival of the module's own system actor
// (its ModuleClient, no origin, no parent) of the module's own Debounce kind and
// the executor's flush origin of a Debounce kind, and nothing else: not another
// module's actor or kind, not a kind without Debounce, not a start with no
// checker or a person's, not an rc.Enqueue of a Debounce kind. Mutants: the
// D1 (i) clause removed; the clause without the Debounce test; without the
// module test; without the checker test; the flush origin admitted for any kind.
func TestDebounceArrival_OnlyTheModulesOwnSystemActorTakesSystemStart(t *testing.T) {
	r := newDebounceRig(t)
	clues, relocate, foreign := r.e.defs["gotham.clues"], r.e.defs["gotham.relocate"], r.e.defs["arkham.clues"]
	arkhamSystem := tasks.Actor{AuthMethod: systemMethod, System: "arkham"}
	own := starter{who: moduleChecker{Checker: holdsAll{}, module: "gotham"}}
	for _, tc := range []struct {
		name  string
		s     starter
		d     *def
		actor tasks.Actor
		want  bool
	}{
		{"gotham's ModuleClient, gotham's Debounce kind", own, clues, gothamSystem, true},
		{"gotham's ModuleClient, gotham's kind without Debounce", own, relocate, gothamSystem, false},
		{"arkham's ModuleClient, gotham's Debounce kind", starter{who: moduleChecker{Checker: holdsAll{}, module: "arkham"}}, clues, arkhamSystem, false},
		{"gotham's ModuleClient, arkham's Debounce kind", own, foreign, gothamSystem, false},
		{"arkham's checker stating gotham's system actor", starter{who: moduleChecker{Checker: holdsAll{}, module: "arkham"}}, clues, gothamSystem, false},
		{"no checker (a plain StartIn)", starter{}, clues, gothamSystem, false},
		{"a person's checker stating gotham's system actor", starter{who: holdsAll{}}, clues, gothamSystem, false},
		{"gotham's checker, an rc.Enqueue of the Debounce kind", starter{who: own.who, parent: relocate}, clues, gothamSystem, false},
		{"the flush origin, gotham's Debounce kind", starter{origin: startOrigin{kind: originDebounce}}, clues, gothamSystem, true},
		{"the flush origin, a kind without Debounce", starter{origin: startOrigin{kind: originDebounce}}, relocate, gothamSystem, false},
		{"the flush origin, another module's actor", starter{origin: startOrigin{kind: originDebounce}}, clues, arkhamSystem, false},
		{"the flush origin, a person", starter{origin: startOrigin{kind: originDebounce}}, clues, kitActor, false},
	} {
		if got := tc.s.admitsSystemStart(tc.d, tc.actor); got != tc.want {
			t.Errorf("%s: admitsSystemStart = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestDebounceArrival_NoPersonOrKeyReachesSystemStart (design cell 12): through the
// public surface, gotham's ModuleClient adds a subject to gotham's own kind (whose
// Start its system actor cannot hold) and is refused every other flagged kind;
// a request that merely states gotham's system actor, a plain StartIn, and a
// person without Start are refused, and nothing is held for any of them.
// Mutant: the clause admits any no-origin start of a Debounce kind.
func TestDebounceArrival_NoPersonOrKeyReachesSystemStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newDebounceRig(t)
		mc, err := ModuleClient(r.x, "gotham")
		if err != nil {
			t.Fatal(err)
		}
		bg := context.Background()
		if _, err := mc.Start(bg, "gotham.relocate", tasks.StartRequest{Mode: tasks.ModeRequestLive}); !isErr(err, tasks.ErrNotPermitted) {
			t.Fatalf("gotham's ModuleClient starting its flagged kind without Debounce: %v, want tasks.ErrNotPermitted", err)
		}
		if _, err := mc.Start(bg, "arkham.clues", r.params("glove")); !isErr(err, tasks.ErrNotPermitted) {
			t.Fatalf("gotham's ModuleClient adding to arkham's Debounce kind: %v, want tasks.ErrNotPermitted", err)
		}
		forged := r.params("glove")
		forged.Actor = gothamSystem
		if _, err := r.x.Start(bg, "gotham.clues", forged); !isErr(err, tasks.ErrNotPermitted) {
			t.Fatalf("a request stating gotham's system actor with no principal: %v, want tasks.ErrNotPermitted", err)
		}
		if _, err := r.x.Start(asUser("selina", "gotham:run"), "gotham.clues", forged); !isErr(err, tasks.ErrNotPermitted) {
			t.Fatalf("a person without Start stating gotham's system actor: %v, want tasks.ErrNotPermitted", err)
		}
		plain := r.x.(tasks.Stager)
		err = r.e.write(bg, func(ctx context.Context, b *storage.Batch) error {
			_, err := plain.StartIn(ctx, b, "gotham.clues", r.params("glove"))
			return err
		})
		if !isErr(err, tasks.ErrNotPermitted) {
			t.Fatalf("a plain StartIn of a Debounce kind: %v, want tasks.ErrNotPermitted", err)
		}
		if rows := r.heldRowsOf("gotham.clues"); len(rows) != 0 {
			t.Fatalf("%d rows held after the refused starts", len(rows))
		}
		ref, err := mc.Start(bg, "gotham.clues", r.params("glove"))
		if err != nil || !ref.Debounced {
			t.Fatalf("gotham's ModuleClient adding to its own Debounce kind: ref %+v err %v, want held", ref, err)
		}
		if rows := r.heldRowsOf("gotham.clues"); len(rows) != 1 {
			t.Fatalf("%d rows held after the module's own arrival, want 1", len(rows))
		}
		time.Sleep(30 * time.Second)
		synctest.Wait()
		if recs, _ := r.flushedRuns("gotham.clues"); len(recs) != 1 || recs[0].Actor != gothamSystem {
			t.Fatalf("the module's own arrival flushed %d runs, want one run of gotham's system actor", len(recs))
		}
	})
}
