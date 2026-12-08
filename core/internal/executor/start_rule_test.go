// file: core/internal/executor/start_rule_test.go
// version: 0.1.1
// guid: 3b8e5d27-91c4-4f60-a2d8-7e1c0f94b6a5
// last-edited: 2026-12-07

package executor

import (
	"context"
	"strings"
	"testing"

	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
)

// A start needs a caller the executor can vouch for (F5-18 R1 + R2). Three
// facts decide it, and each cell below fails when its rule is dropped:
//
//   - a start with no request principal, no module client, no origin and no parent
//     names no one and is refused ("no caller identity", R1);
//   - the system actor of a module is admitted only where the executor vouches for
//     it: the module's own checker, an origin a minted handle stamped, or an
//     rc.Enqueue by a run (R2, vouchesFor);
//   - a window starts with no caller only under the schedule origin.

func isNoIdentity(err error) bool {
	return isErr(err, tasks.ErrNotPermitted) && strings.Contains(err.Error(), "no caller identity")
}

func isNoOrigin(err error) bool {
	return isErr(err, tasks.ErrNotPermitted) && strings.Contains(err.Error(), "system actor with no origin")
}

// TestStartRule_NoCallerIdentityIsRefused (R1): Client.Start with nothing that
// names a caller is refused whatever req.Actor claims; a signed-in person is
// admitted, and an executor built without a Principal resolver admits no start
// from a request context at all.
func TestStartRule_NoCallerIdentityIsRefused(t *testing.T) {
	h := newHarness(t, []tasks.Definition{taskDef("gotham.watch", okBody)}, withPrincipal)
	bruce := tasks.Actor{UserID: "bruce", AuthMethod: "session"}
	live := tasks.ModeRequestLive

	for _, req := range []tasks.StartRequest{
		{Mode: live},
		{Mode: live, Actor: bruce},
		{Mode: live, Actor: tasks.Actor{UserID: "selina", AuthMethod: "apikey"}},
	} {
		if _, err := h.x.Start(context.Background(), "gotham.watch", req); !isNoIdentity(err) {
			t.Errorf("Start with no principal and Actor %+v: %v, want tasks.ErrNotPermitted (no caller identity)", req.Actor, err)
		}
	}
	if _, err := h.x.Start(asUser("bruce", "gotham:run"), "gotham.watch", tasks.StartRequest{Mode: live}); err != nil {
		t.Errorf("Start by a signed-in person who holds the scope: %v, want started", err)
	}

	bare := newHarness(t, []tasks.Definition{taskDef("gotham.watch", okBody)}, func(o *Options) { o.Principal = nil })
	if _, err := bare.x.Start(asAll(), "gotham.watch", tasks.StartRequest{Mode: live}); !isNoIdentity(err) {
		t.Errorf("Start on an executor with no Principal resolver: %v, want tasks.ErrNotPermitted (no caller identity)", err)
	}
}

// TestStartRule_SystemActorNeedsTheExecutorsVoucher (R2): the system actor of
// a module is a claim a request can write into req.Actor, so Start admits it only
// where the executor itself vouches. The cells name the three vouchers, the
// forged actors that have none, and the one checker mismatch no public path can
// build (a module's checker carrying another module's actor).
func TestStartRule_SystemActorNeedsTheExecutorsVoucher(t *testing.T) {
	r := newSystemStartRig(t, false)

	t.Run("a forged system actor with no principal is refused", func(t *testing.T) {
		for _, trig := range []tasks.Trigger{"", tasks.TriggerManual, tasks.TriggerSchedule, tasks.TriggerWindow, tasks.TriggerOutbox, tasks.TriggerParent} {
			_, err := r.x.Start(context.Background(), "gotham.child", tasks.StartRequest{Mode: tasks.ModeRequestLive, Trigger: trig, Actor: gothamSystem})
			if !isNoOrigin(err) {
				t.Errorf("Start naming gotham's system actor and Trigger %q: %v, want tasks.ErrNotPermitted (system actor with no origin)", trig, err)
			}
		}
	})
	t.Run("(a) the module's own client is vouched for", func(t *testing.T) {
		mc, err := ModuleClient(r.x, "gotham")
		if err != nil {
			t.Fatal(err)
		}
		ref, err := mc.Start(context.Background(), "gotham.child", tasks.StartRequest{Mode: tasks.ModeRequestLive})
		if err != nil {
			t.Fatalf("gotham's ModuleClient starting its own kind: %v, want started", err)
		}
		if got := r.get(ref.ID).Origin; got != "" {
			t.Errorf("a module client's start records origin %q, want none", got)
		}
	})
	t.Run("(a) the checker must be the actor's module's own", func(t *testing.T) {
		d := r.e.defs["gotham.child"]
		other := starter{who: moduleChecker{Checker: holdsAll{}, module: "arkham"}}
		if err := r.e.permitStart(d, gothamSystem, other); !isNoOrigin(err) {
			t.Errorf("arkham's checker vouching for gotham's system actor: %v, want tasks.ErrNotPermitted (system actor with no origin)", err)
		}
		own := starter{who: moduleChecker{Checker: holdsAll{}, module: "gotham"}}
		if err := r.e.permitStart(d, gothamSystem, own); err != nil {
			t.Errorf("gotham's checker vouching for gotham's system actor: %v, want admitted", err)
		}
	})
	t.Run("(b) a minted handle's origin is vouched for", func(t *testing.T) {
		// A rig of its own: the module-client run above has the same kind and
		// params, and a start that folds into it would hand back its record.
		r := newSystemStartRig(t, false)
		ref, err := r.stageVia(r.scheduleHandle(t), "gotham.child", tasks.TriggerSchedule)
		if err != nil {
			t.Fatalf("the schedule handle staging a holdable kind: %v, want started", err)
		}
		if got := r.get(ref.ID).Origin; got != recordedSchedule {
			t.Errorf("origin %q, want %q", got, recordedSchedule)
		}
		if _, err := r.stageVia(r.x.(tasks.Stager), "gotham.child", tasks.TriggerSchedule); !isNoOrigin(err) {
			t.Errorf("the plain executor staging as gotham's system actor: %v, want tasks.ErrNotPermitted (system actor with no origin)", err)
		}
	})
	t.Run("(c) an rc.Enqueue by a run is vouched for", func(t *testing.T) {
		// The parent is gotham's own system run (a ModuleClient start), so its
		// child is a start by a system actor with no checker, no origin and a parent.
		r.enqueueFrom(func(rc *tasks.RC) (tasks.RunRef, error) { return rc.Enqueue("gotham.child", noParams{}) })
		mc, err := ModuleClient(r.x, "gotham")
		if err != nil {
			t.Fatal(err)
		}
		ref, err := mc.Start(context.Background(), "gotham.parent", tasks.StartRequest{Mode: tasks.ModeRequestLive})
		if err != nil {
			t.Fatalf("gotham's ModuleClient starting gotham.parent: %v", err)
		}
		r.waitState(ref.ID, tasks.StateSucceeded)
		res := r.results()
		if len(res) != 1 || res[0].err != nil {
			t.Fatalf("the system run's Enqueue of gotham.child: %+v, want admitted", res)
		}
		if got := r.get(res[0].ref.ID).Actor; got != gothamSystem {
			t.Errorf("the child's actor %+v, want gotham's system actor", got)
		}
	})
}

// TestStartRule_BooksKindForgedActor: the module a deployment cares about most.
// A kind of books whose Start names books:scan was startable by anyone able to
// write {system, books} into req.Actor, because books' system actor holds the
// scope. Now the forged actor has no voucher; the books ModuleClient is the
// route that has one.
func TestStartRule_BooksKindForgedActor(t *testing.T) {
	scan := func(c *tasks.Common) { c.Perms.Start = rbac.Need("books:scan") }
	h := newHarness(t, []tasks.Definition{taskDef("books.scan", okBody, scan)}, func(o *Options) {
		withPrincipal(o)
		o.Catalog = catalogWith(t, "books:scan")
	})
	booksSystem := tasks.Actor{AuthMethod: systemMethod, System: "books"}
	for _, trig := range []tasks.Trigger{"", tasks.TriggerManual, tasks.TriggerSchedule, tasks.TriggerOutbox} {
		_, err := h.x.Start(context.Background(), "books.scan", tasks.StartRequest{Mode: tasks.ModeRequestLive, Trigger: trig, Actor: booksSystem})
		if !isNoOrigin(err) {
			t.Errorf("a forged books system actor starting books.scan with Trigger %q: %v, want tasks.ErrNotPermitted (system actor with no origin)", trig, err)
		}
	}
	mc, err := ModuleClient(h.x, "books")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mc.Start(context.Background(), "books.scan", tasks.StartRequest{Mode: tasks.ModeRequestLive}); err != nil {
		t.Errorf("books' own ModuleClient starting books.scan: %v, want started", err)
	}
	if _, err := h.x.Start(asUser("selina", "core:tasks.view"), "books.scan", tasks.StartRequest{Mode: tasks.ModeRequestLive}); !isErr(err, tasks.ErrNotPermitted) {
		t.Errorf("a person without books:scan starting books.scan: %v, want tasks.ErrNotPermitted", err)
	}
	if _, err := h.x.Start(asUser("bruce", "books:scan"), "books.scan", tasks.StartRequest{Mode: tasks.ModeRequestLive}); err != nil {
		t.Errorf("a person with books:scan starting books.scan: %v, want started", err)
	}
}

// TestStartRule_WindowWithNoCallerNeedsTheScheduleOrigin: a start that passes
// the system-actor rule through another origin (here the outbox's) is still not
// the scheduler's, and a window with no checker to hold its members'
// requirements starts only under the schedule origin, never because it has no
// checker.
func TestStartRule_WindowWithNoCallerNeedsTheScheduleOrigin(t *testing.T) {
	h := windowHarness(t, twoMembers)
	req := tasks.StartRequest{Mode: tasks.ModeRequestLive, Trigger: tasks.TriggerWindow}
	b := h.ks.NewIndexedBatch()
	defer func() { _ = b.Close() }()
	bindTargetsOnce(t, h.x)
	outbox, err := OutboxRuns(h.x, "gotham.relay")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := outbox.StartIn(context.Background(), b, nightly, req); !isErr(err, tasks.ErrNotPermitted) || !strings.Contains(err.Error(), "a window starts only from the schedule") {
		t.Errorf("the outbox handle staging a window: %v, want the window rule's tasks.ErrNotPermitted", err)
	}
	if _, err := kitStager(t, h.x).StartIn(context.Background(), b, nightly, req); err != nil {
		t.Errorf("the schedule handle staging a window: %v, want started", err)
	}
}

// TestStartRule_RelayNudgeHasItsOwnOrigin: the outbox relay's own start
// (outbox.Runs.Start, through OutboxRuns) is admitted for a kind its module's
// system actor holds, under an origin of its own. It is not the outbox origin:
// it takes no Perms.SystemStart, and the relay run is never a system parent. The
// same nudge through the raw executor has no origin and is refused, which is
// what the relay's Warn and health reason report (core/outbox).
func TestStartRule_RelayNudgeHasItsOwnOrigin(t *testing.T) {
	r := newSystemStartRig(t, false)
	bindTargetsOnce(t, r.x)
	runs, err := OutboxRuns(r.x, "gotham.child")
	if err != nil {
		t.Fatal(err)
	}
	flagged, err := OutboxRuns(r.x, "gotham.relocate")
	if err != nil {
		t.Fatal(err)
	}
	req := tasks.StartRequest{Mode: tasks.ModeRequestLive, Trigger: tasks.TriggerOutbox, Actor: gothamSystem}

	ref, err := runs.Start(context.Background(), "gotham.child", req)
	if err != nil {
		t.Fatalf("the nudge through OutboxRuns: %v, want admitted", err)
	}
	if got := r.get(ref.ID).Origin; got != recordedRelayNudge {
		t.Errorf("the nudge's run records origin %q, want %q", got, recordedRelayNudge)
	}
	if systemOrigin(recordedRelayNudge) {
		t.Error("the relay-nudge origin reads as a system origin: its run's children would take SystemStart")
	}
	if _, err := flagged.Start(context.Background(), "gotham.relocate", req); !isErr(err, tasks.ErrNotPermitted) {
		t.Errorf("the nudge of a SystemStart-flagged kind: %v, want tasks.ErrNotPermitted (the nudge is not the outbox origin)", err)
	}
	if _, err := r.x.Start(context.Background(), "gotham.child", req); !isNoOrigin(err) {
		t.Errorf("the same nudge through the raw executor: %v, want tasks.ErrNotPermitted (system actor with no origin)", err)
	}
}

// TestStartRule_RelayHandleStartsOnlyItsKind: the handle OutboxRuns mints is bound
// to the one kind the relay nudges. It stamps a system actor, so a start of any
// other kind it is handed is refused by the handle itself, even a kind the
// module's system actor could start anyway (gotham.parent holds only gotham:run).
// The refusal names the bound kind, so a start refused by the permission rule
// instead (a flagged kind) does not pass for it.
func TestStartRule_RelayHandleStartsOnlyItsKind(t *testing.T) {
	r := newSystemStartRig(t, false)
	bindTargetsOnce(t, r.x)
	runs, err := OutboxRuns(r.x, "gotham.child")
	if err != nil {
		t.Fatal(err)
	}
	req := tasks.StartRequest{Mode: tasks.ModeRequestLive, Trigger: tasks.TriggerOutbox}
	_, err = runs.Start(context.Background(), "gotham.parent", req)
	if !isErr(err, tasks.ErrNotPermitted) || !strings.Contains(err.Error(), "the outbox handle starts only gotham.child") {
		t.Errorf("a handle bound to gotham.child starting gotham.parent: %v, want the handle's own tasks.ErrNotPermitted naming gotham.child", err)
	}
	if _, err := OutboxRuns(r.x, ""); err == nil {
		t.Error("OutboxRuns with no relay kind: want an error")
	}
}
