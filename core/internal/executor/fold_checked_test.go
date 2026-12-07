// file: core/internal/executor/fold_checked_test.go
// version: 1.0.2
// guid: 8f2d6b41-0c7e-4a35-9d18-5e3b7a1c42f6
// last-edited: 2026-12-07

package executor

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// The fold rule's cells (stageFold, mayFoldInto): a run that carries a checked
// set (ChildrenChecked, WindowChecked) takes a fold only from a start that would
// have staged the same set for the same actor, and a kind that opts into
// SameActorOnly takes one only from the same actor holding the same permission
// set. Every kind is a kind of module gotham, whose system actor holds only
// gotham:run, so the two children whose Start asks for an AuthRequired scope are
// admitted only for a person who holds that scope.
//
//	gotham.fold-parent  declares fold-sys and fold-audit; its body enqueues both,
//	                    records each rc.Enqueue's error under the run, and blocks
//	gotham.fold-sys     Start gotham:run + core:system.manage
//	gotham.fold-audit   Start gotham:run + core:audit.view
const (
	foParent = tasks.Kind("gotham.fold-parent")
	foSys    = tasks.Kind("gotham.fold-sys")
	foAudit  = tasks.Kind("gotham.fold-audit")
)

// foldTree is the fixture: the parent under a chosen DedupePolicy. Its body
// enqueues both children, records each rc.Enqueue's error under its run, signals
// started and then holds until release is closed (or the run is stopped), so a
// test can leave one run running and others queued behind its ConcurrencyKey.
type foldTree struct {
	h       *harness
	mu      sync.Mutex
	enqErrs map[tasks.RunID]map[tasks.Kind]error
	started chan tasks.RunID
	release chan struct{}
	once    sync.Once
}

func newFoldTree(t *testing.T, pol tasks.DedupePolicy) *foldTree {
	t.Helper()
	f := &foldTree{enqErrs: map[tasks.RunID]map[tasks.Kind]error{}, started: make(chan tasks.RunID, 16), release: make(chan struct{})}
	need := func(extra ...rbac.Permission) func(*tasks.Common) {
		return func(c *tasks.Common) {
			c.Perms.Start = rbac.AllOf(append([]rbac.Permission{"gotham:run"}, extra...)...)
		}
	}
	body := func(rc *tasks.RC, _ noParams) (string, error) {
		errs := map[tasks.Kind]error{}
		for _, k := range []tasks.Kind{foSys, foAudit} {
			_, errs[k] = rc.Enqueue(k, noParams{})
		}
		f.mu.Lock()
		f.enqErrs[rc.RunID()] = errs
		f.mu.Unlock()
		f.started <- rc.RunID()
		select {
		case <-f.release:
			return "released", nil
		case <-rc.Context().Done():
			return "", context.Cause(rc.Context())
		}
	}
	f.h = newHarness(t, []tasks.Definition{
		taskDef(string(foParent), body, readOnly(string(foParent)), func(c *tasks.Common) {
			c.Enqueues = []tasks.Kind{foSys, foAudit}
			c.Dedupe = pol
		}),
		taskDef(string(foSys), okBody, readOnly(string(foSys)), need("core:system.manage"), func(c *tasks.Common) {
			// The flagged child: gotham's system actor may start it past Start from a
			// run the system began (a tick's), where a person is judged on Start alone.
			c.Perms.SystemStart = sysStartReason
		}),
		taskDef(string(foAudit), okBody, readOnly(string(foAudit)), need("core:audit.view")),
	}, func(o *Options) {
		withPrincipal(o)
		o.Catalog = catalogWith(t, "gotham:run", "gotham:manage")
		o.Manifests = []Manifest{{Module: "gotham", Enabled: true}}
	})
	return f
}

func (f *foldTree) start(t *testing.T, who context.Context) tasks.RunRef {
	t.Helper()
	ref, err := f.h.x.Start(who, foParent, tasks.StartRequest{Mode: tasks.ModeRequestLive})
	if err != nil {
		t.Fatalf("start %s: %v", foParent, err)
	}
	return ref
}

// running leaves a run of the parent running: the first start, by who, and waits
// for its body to hold.
func (f *foldTree) running(t *testing.T, who context.Context) tasks.RunRef {
	t.Helper()
	ref := f.start(t, who)
	if got := <-f.started; got != ref.ID {
		t.Fatalf("run %s started, want %s", got, ref.ID)
	}
	f.h.waitState(ref.ID, tasks.StateRunning)
	return ref
}

// finish releases every held body and waits for each given run to succeed.
func (f *foldTree) finish(t *testing.T, ids ...tasks.RunID) {
	t.Helper()
	f.once.Do(func() { close(f.release) })
	for _, id := range ids {
		f.h.waitState(id, tasks.StateSucceeded)
	}
}

// judged asserts which of the two children the run's own body got admitted: the
// rc.Enqueue error of the admitted ones is nil, the others carry tasks.ErrNotPermitted.
func (f *foldTree) judged(t *testing.T, id tasks.RunID, who string, admitted ...tasks.Kind) {
	t.Helper()
	f.mu.Lock()
	errs := f.enqErrs[id]
	f.mu.Unlock()
	if errs == nil {
		t.Fatalf("%s: run %s never made its rc.Enqueue calls", who, id)
	}
	for _, k := range []tasks.Kind{foSys, foAudit} {
		want := false
		for _, a := range admitted {
			want = want || a == k
		}
		switch err := errs[k]; {
		case want && err != nil:
			t.Errorf("%s: run %s: enqueue of %s = %v, want admitted", who, id, k, err)
		case !want && !isErr(err, tasks.ErrNotPermitted):
			t.Errorf("%s: run %s: enqueue of %s = %v, want tasks.ErrNotPermitted", who, id, k, err)
		}
	}
}

func holds(perms ...rbac.Permission) []rbac.Permission { return perms }

var (
	holdsSys   = holds("gotham:run", "core:system.manage")
	holdsAudit = holds("gotham:run", "core:audit.view")
	holdsPlain = holds("gotham:run")
)

func isNew(ref tasks.RunRef, not ...tasks.RunID) bool {
	if ref.Existing {
		return false
	}
	return !slices.Contains(not, ref.ID)
}

// TestFold_ACheckedSetIsNotSharedAcrossStarters is the rule, on the queued path
// and the running path: a run that carries a checked set takes a fold only from
// the same actor holding the same set. Anything else is not refused: it inserts a
// run of its own, whose children are judged on its own starter's grants.
func TestFold_ACheckedSetIsNotSharedAcrossStarters(t *testing.T) {
	for _, pol := range []struct {
		name string
		p    tasks.DedupePolicy
	}{{"zero policy", tasks.DedupePolicy{}}, {"AnyParams with SameActorOnly", tasks.DedupePolicy{AnyParams: true, SameActorOnly: true}}} {
		t.Run(pol.name+"/queued", func(t *testing.T) {
			f := newFoldTree(t, pol.p)
			a := f.running(t, asUser("selina", holdsSys...))
			qb := f.start(t, asUser("catwoman", holdsAudit...))
			if !isNew(qb, a.ID) {
				t.Fatalf("another person's identical start = %+v, want a run of its own beside %s", qb, a.ID)
			}
			if got := f.h.get(qb.ID); !sameKinds(got.ChildrenChecked, []tasks.Kind{foAudit}) || got.State != tasks.StateQueued {
				t.Fatalf("catwoman's run: state %s, ChildrenChecked %v, want queued with [%s]", got.State, got.ChildrenChecked, foAudit)
			}
			// (b) The same actor holding the same set folds into her queued run.
			if d := f.start(t, asUser("catwoman", holdsAudit...)); d.ID != qb.ID || !d.Existing {
				t.Errorf("the same actor with the same set = %+v, want folded into %s", d, qb.ID)
			}
			// (a) Another actor holding that very set is still another actor.
			qe := f.start(t, asUser("bruce", holdsAudit...))
			if !isNew(qe, a.ID, qb.ID) {
				t.Fatalf("another actor with the same set = %+v, want a run of its own", qe)
			}
			// (c) The same actor whose grants changed: no fold, and the run carries the
			// set held now, equal in size to the old one but not in members.
			qg := f.start(t, asUser("catwoman", holdsSys...))
			if !isNew(qg, a.ID, qb.ID, qe.ID) {
				t.Fatalf("the same actor with other grants of equal count = %+v, want a run of its own", qg)
			}
			if got := f.h.get(qg.ID); !sameKinds(got.ChildrenChecked, []tasks.Kind{foSys}) {
				t.Errorf("her run after the change: ChildrenChecked %v, want [%s]", got.ChildrenChecked, foSys)
			}
			// (c) ... and one who lost both grants does not inherit the older, wider set.
			qh := f.start(t, asUser("catwoman", holdsPlain...))
			if !isNew(qh, a.ID, qb.ID, qe.ID, qg.ID) {
				t.Fatalf("the same actor with narrower grants = %+v, want a run of its own", qh)
			}
			if got := f.h.get(qh.ID); len(got.ChildrenChecked) != 0 {
				t.Errorf("her narrower run: ChildrenChecked %v, want none", got.ChildrenChecked)
			}
			f.finish(t, a.ID, qb.ID, qe.ID, qg.ID, qh.ID)
			f.judged(t, a.ID, "selina", foSys)
			f.judged(t, qb.ID, "catwoman (audit)", foAudit)
			f.judged(t, qe.ID, "bruce", foAudit)
			f.judged(t, qg.ID, "catwoman (sys)", foSys)
			f.judged(t, qh.ID, "catwoman (plain)")
		})
		t.Run(pol.name+"/running", func(t *testing.T) {
			for _, c := range []struct {
				name     string
				who      context.Context
				fold     bool
				checked  []tasks.Kind
				admitted []tasks.Kind
			}{
				{"another person", asUser("catwoman", holdsPlain...), false, nil, nil},
				{"another person holding more", asUser("catwoman", holdsAudit...), false, []tasks.Kind{foAudit}, []tasks.Kind{foAudit}},
				{"the same actor, the same set", asUser("selina", holdsSys...), true, nil, nil},
				{"the same actor, narrower grants", asUser("selina", holdsPlain...), false, nil, nil},
				{"the same actor, other grants of equal count", asUser("selina", holdsAudit...), false, []tasks.Kind{foAudit}, []tasks.Kind{foAudit}},
			} {
				t.Run(c.name, func(t *testing.T) {
					f := newFoldTree(t, pol.p)
					a := f.running(t, asUser("selina", holdsSys...))
					b := f.start(t, c.who)
					if c.fold {
						if b.ID != a.ID || !b.Existing {
							t.Fatalf("start = %+v, want folded into the running %s", b, a.ID)
						}
						f.finish(t, a.ID)
						return
					}
					if !isNew(b, a.ID) {
						t.Fatalf("start = %+v, want a run of its own beside the running %s", b, a.ID)
					}
					if got := f.h.get(b.ID); !sameKinds(got.ChildrenChecked, c.checked) {
						t.Errorf("its ChildrenChecked = %v, want %v", got.ChildrenChecked, c.checked)
					}
					f.finish(t, a.ID, b.ID)
					f.judged(t, a.ID, "selina", foSys)
					f.judged(t, b.ID, c.name, c.admitted...)
				})
			}
		})
	}
}

// TestFold_MergeKindsFoldOnlyIntoTheirOwnActorsRuns: the one shape of a Merge kind
// that declares Enqueues is one that opts into SameActorOnly (registration refuses
// the rest), and its Merge is called only for a run of the same actor holding the
// same permission set.
func TestFold_MergeKindsFoldOnlyIntoTheirOwnActorsRuns(t *testing.T) {
	var mu sync.Mutex
	var merged []string
	merge := func(existing, incoming json.RawMessage) (json.RawMessage, bool, error) {
		mu.Lock()
		merged = append(merged, string(existing)+"+"+string(incoming))
		mu.Unlock()
		return existing, true, nil
	}
	f := newFoldTree(t, tasks.DedupePolicy{Merge: merge, SameActorOnly: true})
	a := f.running(t, asUser("selina", holdsSys...))
	qb := f.start(t, asUser("catwoman", holdsAudit...)) // queues: the running run is selina's
	if !isNew(qb, a.ID) {
		t.Fatalf("another actor's start = %+v, want a run of its own", qb)
	}
	mu.Lock()
	n := len(merged)
	mu.Unlock()
	if n != 0 {
		t.Fatalf("Merge was called %d times for another actor's start, want none: %q", n, merged)
	}
	if d := f.start(t, asUser("catwoman", holdsAudit...)); d.ID != qb.ID || !d.Existing {
		t.Errorf("the same actor with the same set = %+v, want merged into %s", d, qb.ID)
	}
	mu.Lock()
	n = len(merged)
	mu.Unlock()
	if n != 1 {
		t.Errorf("Merge was called %d times for the same actor's start, want 1: %q", n, merged)
	}
	if g := f.start(t, asUser("catwoman", holdsSys...)); !isNew(g, a.ID, qb.ID) {
		t.Errorf("the same actor with other grants = %+v, want a run of its own, not a merge", g)
	}
	mu.Lock()
	n = len(merged)
	mu.Unlock()
	if n != 1 {
		t.Errorf("Merge was called %d times in all, want still 1: %q", n, merged)
	}
}

// TestFold_SameActorOnlyComparesThePermissionSet: DedupePolicy.SameActorOnly is
// documented as "same actor and permission set" (HEAD's sameActorAndPermissions).
// A kind with no Enqueues has no checked set, so this is the permission set alone.
func TestFold_SameActorOnlyComparesThePermissionSet(t *testing.T) {
	selina := tasks.Actor{UserID: "selina", AuthMethod: "session"}
	run := func(t *testing.T, who context.Context) (*harness, tasks.RunID) {
		started := make(chan tasks.RunID, 4)
		def := taskDef("gotham.stakeout", blockUntilCtx(started), func(c *tasks.Common) { c.Dedupe = tasks.DedupePolicy{SameActorOnly: true} })
		h := newHarness(t, []tasks.Definition{def}, func(o *Options) { withPrincipal(o) })
		ref, err := h.x.Start(who, "gotham.stakeout", tasks.StartRequest{Mode: tasks.ModeRequestLive})
		if err != nil {
			t.Fatal(err)
		}
		<-started
		h.waitState(ref.ID, tasks.StateRunning)
		return h, ref.ID
	}
	start := func(h *harness, who context.Context) tasks.RunRef {
		ref, err := h.x.Start(who, "gotham.stakeout", tasks.StartRequest{Mode: tasks.ModeRequestLive})
		if err != nil {
			h.t.Fatal(err)
		}
		return ref
	}
	_ = selina
	t.Run("same actor, same grants", func(t *testing.T) {
		h, id := run(t, asUser("selina", holdsSys...))
		if r := start(h, asUser("selina", holdsSys...)); r.ID != id || !r.Existing {
			t.Fatalf("= %+v, want folded into %s", r, id)
		}
	})
	t.Run("same actor, grants listed in another order", func(t *testing.T) {
		h, id := run(t, asUser("selina", "gotham:run", "core:system.manage"))
		if r := start(h, asUser("selina", "core:system.manage", "gotham:run")); r.ID != id || !r.Existing {
			t.Fatalf("= %+v, want folded into %s", r, id)
		}
	})
	t.Run("same actor, a grant added", func(t *testing.T) {
		h, id := run(t, asUser("selina", holdsPlain...))
		if r := start(h, asUser("selina", holdsSys...)); !isNew(r, id) {
			t.Fatalf("= %+v, want a run of its own", r)
		}
	})
	t.Run("same actor, a grant removed", func(t *testing.T) {
		h, id := run(t, asUser("selina", holdsSys...))
		if r := start(h, asUser("selina", holdsPlain...)); !isNew(r, id) {
			t.Fatalf("= %+v, want a run of its own", r)
		}
	})
	t.Run("same actor, one grant swapped for another", func(t *testing.T) {
		h, id := run(t, asUser("selina", holdsSys...))
		if r := start(h, asUser("selina", holdsAudit...)); !isNew(r, id) {
			t.Fatalf("= %+v, want a run of its own", r)
		}
	})
	t.Run("another actor, the same grants", func(t *testing.T) {
		h, id := run(t, asUser("selina", holdsSys...))
		if r := start(h, asUser("catwoman", holdsSys...)); !isNew(r, id) {
			t.Fatalf("= %+v, want a run of its own", r)
		}
	})
	t.Run("a start with a checker and one without differ", func(t *testing.T) {
		h, id := run(t, asUser("selina", holdsSys...))
		// asKit's actor selina has a checker that holds everything and lists nothing:
		// its permission set is the empty one, not the one the first start held.
		if r := start(h, asKit(tasks.Actor{UserID: "selina", AuthMethod: "session"})); !isNew(r, id) {
			t.Fatalf("= %+v, want a run of its own", r)
		}
	})
}

// TestFold_MayFoldIntoReadsTheStampedSets is the rule as a table, over mayFoldInto
// itself. A kind that cannot carry a checked set folds as the zero policy did; for
// one that can, a fold needs the same actor, the same origin kind and the same
// members (either side carrying a set is enough to ask), except the two coverage
// exceptions; SameActorOnly adds the permission set.
func TestFold_MayFoldIntoReadsTheStampedSets(t *testing.T) {
	selina := tasks.Actor{UserID: "selina", AuthMethod: "session"}
	catwoman := tasks.Actor{UserID: "catwoman", AuthMethod: "session"}
	system := tasks.Actor{AuthMethod: systemMethod, System: "gotham"}
	members := []tasks.Kind{foSys, foAudit}
	parent := &def{kind: foParent, c: tasks.Common{Enqueues: []tasks.Kind{foSys, foAudit}}}
	plain := &def{kind: "gotham.plain"}
	win := &def{kind: tasks.WindowKind("nightly")} // a window kind; its members are the two children
	e := &executor{
		defs: map[tasks.Kind]*def{
			foParent: parent, foSys: {kind: foSys}, foAudit: {kind: foAudit},
			// foSys enqueues a grandchild, which the coverage check must also hold.
		},
		opts: Options{WindowMembers: func(string) []tasks.Kind { return members }},
	}
	e.defs[foSys].c.Enqueues = []tasks.Kind{"gotham.grandchild"}
	e.defs["gotham.grandchild"] = &def{kind: "gotham.grandchild"}
	kinds := func(k ...tasks.Kind) []tasks.Kind { return k }
	type side struct {
		actor    tasks.Actor
		origin   string
		children []tasks.Kind
		window   []tasks.Kind
		grants   string
	}
	person := func(a tasks.Actor, children ...tasks.Kind) side {
		return side{actor: a, children: children, grants: "g1:" + string(a.UserID)}
	}
	sched := side{actor: system, origin: recordedSchedule}
	everyone := kinds(foSys, foAudit, "gotham.grandchild")
	for _, c := range []struct {
		name  string
		d     *def
		p     side
		cur   side
		want  foldVerdict
		isWin bool
	}{
		{"no set on either side: another actor folds", parent, side{actor: catwoman}, side{actor: selina}, foldSame, false},
		{"a kind that declares nothing folds whatever the sets", plain, person(catwoman, foSys), person(selina), foldSame, false},
		{"a set, the same actor, the same members in another order", parent, person(selina, foAudit, foSys), person(selina, foSys, foAudit), foldSame, false},
		{"a set, another actor", parent, person(catwoman, foSys), person(selina, foSys), foldNo, false},
		{"a set, the same actor, no set now", parent, side{actor: selina}, person(selina, foSys), foldNo, false},
		{"a set, the same actor, a wider set now", parent, person(selina, foSys, foAudit), person(selina, foSys), foldNo, false},
		{"a set, the same actor, equal count and other members", parent, person(selina, foAudit), person(selina, foSys), foldNo, false},
		{"a set, the same actor, another origin kind", parent, side{actor: selina, origin: "child:r1", children: kinds(foSys), grants: "g1:selina"}, person(selina, foSys), foldNo, false},
		{"a checker that held none is still a set", parent, person(selina), person(selina, foSys), foldNo, false},
		{"a checker that held none against no checker", parent, person(selina), side{actor: selina}, foldNo, false},
		{"a window set, another actor", win, side{actor: catwoman, window: kinds(foSys), grants: "g1:catwoman"}, side{actor: selina, window: kinds(foSys), grants: "g1:selina"}, foldNo, true},
		{"a window set, the same actor, other members", win, side{actor: selina, window: kinds(foAudit), grants: "g1:selina"}, side{actor: selina, window: kinds(foSys), grants: "g1:selina"}, foldNo, true},
		{"a window set, the same actor, the same members", win, side{actor: selina, window: kinds(foSys), grants: "g1:selina"}, side{actor: selina, window: kinds(foSys), grants: "g1:selina"}, foldSame, true},
		// 4a: a scheduled tick meets a person's run.
		{"a tick meets a person's run that covers every child, grandchildren included", parent, sched, person(selina, everyone...), foldSame, false},
		{"a tick meets a person's run that holds every direct child but not the grandchild", parent, sched, person(selina, foSys, foAudit), foldNo, false},
		{"a tick meets a person's run that holds one child", parent, sched, person(selina, foAudit), foldNo, false},
		{"a window member start meets a person's run that covers every child", parent, side{actor: system, origin: recordedWindowMember + "w1"}, person(selina, everyone...), foldSame, false},
		{"a start with no checker that is not the scheduler's (an outbox start) does not take the exception", parent, side{actor: system, origin: recordedOutbox}, person(selina, everyone...), foldNo, false},
		{"a module client with no checker does not take the exception", parent, side{actor: system}, person(selina, everyone...), foldNo, false},
		// A start with a system origin folds only into a run of the same origin, when
		// neither side carries a set: the absorbing run's children take their authority
		// from its recorded origin.
		{"a tick meets a module-client run: a run of its own", parent, sched, side{actor: system}, foldNo, false},
		{"a tick meets a window-member run: a run of its own", parent, sched, side{actor: system, origin: recordedWindowMember + "w1"}, foldNo, false},
		{"a tick meets an outbox run: a run of its own", parent, sched, side{actor: system, origin: recordedOutbox}, foldNo, false},
		{"a tick meets a schedule run: it folds", parent, sched, side{actor: system, origin: recordedSchedule}, foldSame, false},
		{"a module-client start meets a scheduled run: it folds", parent, side{actor: system}, side{actor: system, origin: recordedSchedule}, foldSame, false},
		{"a module-client start meets a module-client run: it folds", parent, side{actor: system}, side{actor: system}, foldSame, false},
		{"a window-member start meets a window-member run: it folds", parent, side{actor: system, origin: recordedWindowMember + "w2"}, side{actor: system, origin: recordedWindowMember + "w1"}, foldSame, false},
		{"an outbox start meets a module-client run: a run of its own", parent, side{actor: system, origin: recordedOutbox}, side{actor: system}, foldNo, false},
		{"a child of a system run meets a module-client run: a run of its own", parent, side{actor: system, origin: recordedChild + "r1"}, side{actor: system}, foldNo, false},
		{"a window tick meets a module-client window run: a run of its own", win, sched, side{actor: system}, foldNo, true},
		{"a window tick meets a person's window run covering every member", win, sched, side{actor: selina, window: members, grants: "g1:selina"}, foldSame, true},
		{"a window tick meets a person's window run covering one member", win, sched, side{actor: selina, window: kinds(foSys), grants: "g1:selina"}, foldNo, true},
		// 4c: a person meets the scheduled run.
		{"a person holding every child meets the scheduled run: attach", parent, person(selina, everyone...), side{actor: system, origin: recordedSchedule}, foldAttach, false},
		{"a person holding every direct child but not the grandchild gets a run of her own", parent, person(selina, foSys, foAudit), side{actor: system, origin: recordedSchedule}, foldNo, false},
		{"a person holding one child gets a run of her own", parent, person(selina, foAudit), side{actor: system, origin: recordedSchedule}, foldNo, false},
		{"a person meets a system run that is not the scheduler's (an outbox run)", parent, person(selina, everyone...), side{actor: system, origin: recordedOutbox}, foldNo, false},
		{"a person meets a run of a module client (no set, not the scheduler's)", parent, person(selina, everyone...), side{actor: system}, foldNo, false},
		{"a person meets another person's run that holds more", parent, person(selina, everyone...), person(catwoman, everyone...), foldNo, false},
		{"a person who holds every child meets a person's run with no checker", parent, person(selina, everyone...), side{actor: catwoman}, foldNo, false},
		{"a person meets the scheduled run, a window covering every member: attach", win, side{actor: selina, window: members, grants: "g1:selina"}, side{actor: system, origin: recordedSchedule}, foldAttach, true},
		{"a person meets the scheduled run, a window covering one member", win, side{actor: selina, window: kinds(foSys), grants: "g1:selina"}, side{actor: system, origin: recordedSchedule}, foldNo, true},
		// SameActorOnly: the actor and grants, then the rest of the rule.
		{"SameActorOnly, the same actor and grants", plain, side{actor: selina, grants: "g1:a"}, side{actor: selina, grants: "g1:a"}, foldSame, false},
		{"SameActorOnly, the same actor, other grants", plain, side{actor: selina, grants: "g1:b"}, side{actor: selina, grants: "g1:a"}, foldNo, false},
		{"SameActorOnly, the same actor, none against some", plain, side{actor: selina}, side{actor: selina, grants: "g1:a"}, foldNo, false},
		{"SameActorOnly, another actor", plain, side{actor: catwoman, grants: "g1:a"}, side{actor: selina, grants: "g1:a"}, foldNo, false},
		{"no SameActorOnly: grants alone do not matter", plain, side{actor: selina, grants: "g1:b"}, side{actor: selina, grants: "g1:a"}, foldSame, false},
		{"SameActorOnly never takes the schedule exception", parent, sched, person(selina, everyone...), foldNo, false},
	} {
		d := *c.d
		if strings.HasPrefix(c.name, "SameActorOnly") {
			d.c.Dedupe.SameActorOnly = true
		}
		pr := prepared{d: &d, req: tasks.StartRequest{Actor: c.p.actor}, origin: c.p.origin, childrenChecked: c.p.children, windowChecked: c.p.window, grants: c.p.grants}
		var cur tasks.RunRecord
		cur.Actor, cur.Origin, cur.ChildrenChecked, cur.WindowChecked, cur.Grants = c.cur.actor, c.cur.origin, c.cur.children, c.cur.window, c.cur.grants
		if got := e.mayFoldInto(pr, cur); got != c.want {
			t.Errorf("%s: mayFoldInto = %d, want %d", c.name, got, c.want)
		}
	}
	if got := strings.TrimSpace(grantsOf(selina, starter{})); got != "" {
		t.Errorf("grantsOf with no checker = %q, want empty", got)
	}
}

// tick starts the parent the way the scheduler's tick does: through the schedule
// handle, as the module's system actor, with the schedule origin and no checker.
func (f *foldTree) tick(t *testing.T) tasks.RunRef {
	t.Helper()
	st := kitStager(t, f.h.x)
	var ref tasks.RunRef
	err := f.h.e.write(context.Background(), func(ctx context.Context, b *storage.Batch) error {
		var err error
		ref, err = st.StartIn(ctx, b, foParent, tasks.StartRequest{Mode: tasks.ModeRequestLive, Trigger: tasks.TriggerSchedule})
		return err
	})
	if err != nil {
		t.Fatalf("scheduled start of %s: %v", foParent, err)
	}
	return ref
}

// runningTick leaves a scheduled run of the parent running.
func (f *foldTree) runningTick(t *testing.T) tasks.RunRef {
	t.Helper()
	ref := f.tick(t)
	if got := <-f.started; got != ref.ID {
		t.Fatalf("run %s started, want %s", got, ref.ID)
	}
	f.h.waitState(ref.ID, tasks.StateRunning)
	return ref
}

// attaches lists the actors of a run's "attach" events.
func (f *foldTree) attaches(t *testing.T, id tasks.RunID) []tasks.Actor {
	t.Helper()
	var out []tasks.Actor
	for p, err := range f.h.stores.Runs.Pages(context.Background(), id, tasks.PageQuery{Page: tasks.PageEvents, Limit: 1000}) {
		if err != nil {
			t.Fatalf("events of %s: %v", id, err)
		}
		if p.Event.Event == "attach" {
			if p.Event.Actor == nil {
				t.Fatalf("an attach event on %s carries no actor", id)
			}
			out = append(out, *p.Event.Actor)
		}
	}
	return out
}

// TestFold_ScheduledTickMeetsAPersonsRun (4a/4b): a tick that meets a person's
// active run folds into it, and so skips (the scheduler logs "already active;
// skipped" with the run id), only when that run's checked set covers every kind
// the parent could enqueue. A run that held less is not the complete work, so the
// tick starts its own run, which the kind's ConcurrencyKey serialises behind it.
func TestFold_ScheduledTickMeetsAPersonsRun(t *testing.T) {
	t.Run("a run holding every child: the tick skips", func(t *testing.T) {
		f := newFoldTree(t, tasks.DedupePolicy{})
		a := f.running(t, asUser("selina", holdsEvery()...))
		tk := f.tick(t)
		if tk.ID != a.ID || !tk.Existing {
			t.Fatalf("tick = %+v, want folded into %s (skipped)", tk, a.ID)
		}
		if n := f.h.count(foParent); n != 1 {
			t.Errorf("%d runs of the parent, want 1", n)
		}
		f.finish(t, a.ID)
	})
	t.Run("a run holding one child: the tick starts its own run", func(t *testing.T) {
		f := newFoldTree(t, tasks.DedupePolicy{})
		a := f.running(t, asUser("selina", holdsAudit...))
		tk := f.tick(t)
		if !isNew(tk, a.ID) {
			t.Fatalf("tick = %+v, want a run of its own beside %s", tk, a.ID)
		}
		if got := f.h.get(tk.ID); got.State != tasks.StateQueued || got.Origin != recordedSchedule || len(got.ChildrenChecked) != 0 {
			t.Errorf("the tick's run: state %s origin %q ChildrenChecked %v, want queued, schedule, none", got.State, got.Origin, got.ChildrenChecked)
		}
		f.finish(t, a.ID, tk.ID)
	})
	t.Run("a queued run holding every child: the tick skips", func(t *testing.T) {
		f := newFoldTree(t, tasks.DedupePolicy{})
		a := f.running(t, asUser("bruce", holdsEvery()...))
		qb := f.start(t, asUser("selina", holdsEvery()...))
		if !isNew(qb, a.ID) {
			t.Fatalf("selina's start = %+v, want queued beside %s", qb, a.ID)
		}
		tk := f.tick(t)
		if !tk.Existing || (tk.ID != a.ID && tk.ID != qb.ID) {
			t.Fatalf("tick = %+v, want folded into one of the person runs", tk)
		}
		f.finish(t, a.ID, qb.ID)
	})
}

// holdsEvery is every scope the fixture's children ask for.
func holdsEvery() []rbac.Permission {
	return holds("gotham:run", "core:system.manage", "core:audit.view")
}

// TestFold_APersonMeetsTheScheduledRun (4c): a person's start that meets a run the
// scheduler began attaches to it only when the person's own set covers every
// declared child. The attach is recorded in the run's event log with who. A person
// who held less, or who may not start the parent at all, gets a run of their own or
// a refusal, never the system's run. What the attach lets the person do afterwards
// is what the person could already do (the control cells).
func TestFold_APersonMeetsTheScheduledRun(t *testing.T) {
	selina := tasks.Actor{UserID: "selina", AuthMethod: "session"}
	t.Run("a person holding every child attaches, recorded", func(t *testing.T) {
		f := newFoldTree(t, tasks.DedupePolicy{})
		s := f.runningTick(t)
		r := f.start(t, asUser("selina", holdsEvery()...))
		if r.ID != s.ID || !r.Existing {
			t.Fatalf("start = %+v, want attached to the scheduled run %s", r, s.ID)
		}
		got := f.attaches(t, s.ID)
		if len(got) != 1 || got[0] != selina {
			t.Errorf("attach events = %+v, want exactly one by %+v", got, selina)
		}
		if rec := f.h.get(s.ID); rec.Origin != recordedSchedule || len(rec.ChildrenChecked) != 0 || rec.Grants != "" {
			t.Errorf("the scheduled run after the attach: origin %q ChildrenChecked %v Grants %q, want unchanged (schedule, none, none)", rec.Origin, rec.ChildrenChecked, rec.Grants)
		}
		if n := f.h.count(foParent); n != 1 {
			t.Errorf("%d runs of the parent, want 1", n)
		}
		f.finish(t, s.ID)
	})
	t.Run("a person holding one child gets a run of her own", func(t *testing.T) {
		f := newFoldTree(t, tasks.DedupePolicy{})
		s := f.runningTick(t)
		r := f.start(t, asUser("selina", holdsAudit...))
		if !isNew(r, s.ID) {
			t.Fatalf("start = %+v, want a run of her own beside %s", r, s.ID)
		}
		if got := f.attaches(t, s.ID); len(got) != 0 {
			t.Errorf("attach events = %+v, want none", got)
		}
		f.finish(t, s.ID, r.ID)
	})
	t.Run("a person who may not start the parent is refused before any fold", func(t *testing.T) {
		f := newFoldTree(t, tasks.DedupePolicy{})
		s := f.runningTick(t)
		_, err := f.h.x.Start(asUser("selina", "core:system.manage", "core:audit.view"), foParent, tasks.StartRequest{Mode: tasks.ModeRequestLive})
		if !isErr(err, tasks.ErrNotPermitted) {
			t.Fatalf("start without the parent's Start scope = %v, want tasks.ErrNotPermitted", err)
		}
		if got := f.attaches(t, s.ID); len(got) != 0 {
			t.Errorf("attach events = %+v, want none", got)
		}
		f.finish(t, s.ID)
	})
	t.Run("a queued scheduled run takes the attach too", func(t *testing.T) {
		f := newFoldTree(t, tasks.DedupePolicy{})
		a := f.running(t, asUser("bruce", holdsAudit...))
		q := f.tick(t)
		if !isNew(q, a.ID) {
			t.Fatalf("tick = %+v, want queued beside %s", q, a.ID)
		}
		r := f.start(t, asUser("selina", holdsEvery()...))
		if r.ID != q.ID || !r.Existing {
			t.Fatalf("start = %+v, want attached to the queued scheduled run %s", r, q.ID)
		}
		if got := f.attaches(t, q.ID); len(got) != 1 || got[0] != selina {
			t.Errorf("attach events = %+v, want exactly one by selina", got)
		}
		f.finish(t, a.ID, q.ID)
	})
	t.Run("control: attaching changes nothing the person could do", func(t *testing.T) {
		// Cancel reads the kind's requirements, never who attached, so a person
		// who holds the kind's Manage and the parent's Start (F5-18 M1) may cancel
		// the scheduled run attached or not, and one who does not hold them may not.
		// HEAD's cancel route is gated by settings.manage alone
		// (wire_operations_routes.go:30 over Registry.Cancel, which checks no
		// run), so a holder of it could cancel any run; the executor's rule is
		// narrower and the attach does not widen it.
		for _, attach := range []bool{true, false} {
			f := newFoldTree(t, tasks.DedupePolicy{})
			s := f.runningTick(t)
			who := asUser("selina", holdsEvery()...)
			if attach {
				if r := f.start(t, who); r.ID != s.ID {
					t.Fatalf("attach = %+v, want %s", r, s.ID)
				}
			}
			if err := f.h.x.Cancel(asUser("bruce", "core:audit.view"), s.ID); !isErr(err, tasks.ErrNotPermitted) {
				t.Errorf("attached=%t: a person without the parent's Start canceling it = %v, want tasks.ErrNotPermitted", attach, err)
			}
			if err := f.h.x.Cancel(asUser("selina", append(holds("gotham:manage"), holdsEvery()...)...), s.ID); err != nil {
				t.Errorf("attached=%t: the person holding Manage and Start canceling = %v, want nil", attach, err)
			}
			f.h.waitState(s.ID, tasks.StateCanceled)
		}
	})
}

// TestFold_ARunThatDoesNotFoldIsSerialisedBehindTheFirst: where the fold rule does
// not take a start (a scheduled tick meeting a narrower person's run, a person
// meeting another person's), the new run waits behind the first by the kind's
// ConcurrencyKey, which the first holds for as long as it runs, while its body
// awaits its children included (a parent that awaits stays in the executor's
// running set). So the two runs' children never overlap, the second run's start
// reads the state the first left, and the parent/child pair is serialised by the
// same gate every real parent (all seven that declare Enqueues carry a
// ConcurrencyKey, and a kind with none takes Key(Kind)) already relies on.
func TestFold_ARunThatDoesNotFoldIsSerialisedBehindTheFirst(t *testing.T) {
	f := newFoldTree(t, tasks.DedupePolicy{})
	a := f.running(t, asUser("selina", holdsAudit...))
	tk := f.tick(t)
	if !isNew(tk, a.ID) {
		t.Fatalf("tick = %+v, want a run of its own beside %s", tk, a.ID)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		if v := f.h.viewOf(tk.ID); v.Deferred == deferKey && v.BlockedBy == a.ID {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the tick's run view = %+v, want deferred %q behind %s", f.h.viewOf(tk.ID), deferKey, a.ID)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := f.h.get(tk.ID).State; got != tasks.StateQueued {
		t.Errorf("the tick's run is %s while %s runs, want queued", got, a.ID)
	}
	select {
	case id := <-f.started:
		t.Fatalf("run %s started while %s held the key", id, a.ID)
	default:
	}
	f.finish(t, a.ID, tk.ID)
	for _, id := range []tasks.RunID{a.ID, tk.ID} {
		for _, c := range f.h.children(id) {
			if got := f.h.get(c).Parent; got != id {
				t.Errorf("child %s of %s names parent %s", c, id, got)
			}
		}
	}
}

// moduleStart starts the parent as module gotham's client does with no request in
// its context: the module's system actor and its own checker, no person's set.
func (f *foldTree) moduleStart(t *testing.T) tasks.RunRef {
	t.Helper()
	mc, err := ModuleClient(f.h.x, "gotham")
	if err != nil {
		t.Fatal(err)
	}
	ref, err := mc.Start(context.Background(), foParent, tasks.StartRequest{Mode: tasks.ModeRequestLive})
	if err != nil {
		t.Fatalf("module client start of %s: %v", foParent, err)
	}
	return ref
}

// TestFold_AModuleClientRunCarriesNoSet: a run the module client started is a
// system run with no person's set. Its Grants is empty (the module checker is the
// module's reach, not a permission set), so a scheduled tick that meets it folds
// and skips, as HEAD's "already active; skipped" does, instead of inserting a
// second run; and a person meets it with a run of her own, because only a run the
// scheduler began takes an attach.
func TestFold_AModuleClientRunCarriesNoSet(t *testing.T) {
	t.Run("a tick meets an active module-client run", func(t *testing.T) {
		// The module-client run's children take no system origin, so a tick folded
		// into it would be skipped and the first flagged child refused: the tick gets
		// a run of its own, which waits on the parent's key behind the first.
		f := newFoldTree(t, tasks.DedupePolicy{})
		m := f.moduleStart(t)
		<-f.started
		f.h.waitState(m.ID, tasks.StateRunning)
		if rec := f.h.get(m.ID); rec.Grants != "" || len(rec.ChildrenChecked) != 0 || rec.Origin != "" {
			t.Errorf("the module-client run carries Grants %q ChildrenChecked %v Origin %q, want none", rec.Grants, rec.ChildrenChecked, rec.Origin)
		}
		tk := f.tick(t)
		if !isNew(tk, m.ID) {
			t.Fatalf("tick = %+v, want a run of its own beside the module-client run %s", tk, m.ID)
		}
		if got := f.h.get(tk.ID); got.Origin != recordedSchedule || got.Actor.AuthMethod != systemMethod {
			t.Errorf("the tick's run = origin %q actor %+v, want the schedule's system run", got.Origin, got.Actor)
		}
		if n := f.h.count(foParent); n != 2 {
			t.Errorf("%d runs of the parent, want 2", n)
		}
		f.finish(t, m.ID, tk.ID)
		// The tick's run enqueued its children under the schedule origin: the flagged
		// child was admitted (the audit child asks for a person's scope and is not).
		f.judged(t, tk.ID, "tick", foSys)
		// The run it did not fold into is the loss it avoided: a module-client run's
		// children have no system origin, so the flagged child is refused there.
		f.judged(t, m.ID, "module-client run")
	})
	t.Run("a module-client start meets an active tick run", func(t *testing.T) {
		f := newFoldTree(t, tasks.DedupePolicy{})
		s := f.runningTick(t)
		m := f.moduleStart(t)
		if m.ID != s.ID || !m.Existing {
			t.Fatalf("module-client start = %+v, want folded into the scheduled run %s", m, s.ID)
		}
		f.finish(t, s.ID)
	})
	t.Run("a person meets an active module-client run", func(t *testing.T) {
		f := newFoldTree(t, tasks.DedupePolicy{})
		m := f.moduleStart(t)
		<-f.started
		f.h.waitState(m.ID, tasks.StateRunning)
		r := f.start(t, asUser("selina", holdsEvery()...))
		if !isNew(r, m.ID) {
			t.Fatalf("start = %+v, want a run of her own beside %s", r, m.ID)
		}
		if got := f.attaches(t, m.ID); len(got) != 0 {
			t.Errorf("attach events = %+v, want none: it is not a run the scheduler began", got)
		}
		f.finish(t, m.ID, r.ID)
	})
}

// TestFold_ChildrenInheritTheirParentsGrants: a child run takes its parent's Grants
// as it takes its ChildrenChecked, so the run tree reads as one principal's: a child
// of a person's run that is itself a kind with children is compared against
// starts by that person's set, not by the (absent) checker the enqueue carries.
func TestFold_ChildrenInheritTheirParentsGrants(t *testing.T) {
	f := newFoldTree(t, tasks.DedupePolicy{})
	a := f.running(t, asUser("selina", holdsSys...))
	parent := f.h.get(a.ID)
	if parent.Grants == "" {
		t.Fatal("the person's run carries no Grants")
	}
	f.finish(t, a.ID)
	kids := f.h.children(a.ID)
	if len(kids) == 0 {
		t.Fatal("the run enqueued no child")
	}
	for _, k := range kids {
		if got := f.h.get(k).Grants; got != parent.Grants {
			t.Errorf("child %s Grants = %q, want its parent's %q", k, got, parent.Grants)
		}
	}
}
