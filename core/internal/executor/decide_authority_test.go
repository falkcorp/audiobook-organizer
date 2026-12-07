// file: core/internal/executor/decide_authority_test.go
// version: 1.0.2
// guid: c41e7a96-2d58-4b30-8e1f-a79d03b5c264
// last-edited: 2026-12-07

package executor

import (
	"context"
	"strings"
	"testing"

	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
)

// TestDecide_ContinuesTheOriginalStartersAuthority (F5-18 ruling D4): a run
// awaiting a decision that a person started goes back to queued under its original
// Actor, Origin, Grants and checked lists. A decision continues the original
// starter's authority; the decider grants nothing. What the decider must hold is
// the kind's Perms.Manage and its Perms.Approve else Perms.Start AT DECISION
// TIME (F5-18 M1): a principal who held
// it when the run paused and has since lost it is refused (tasks.ErrNotPermitted, naming
// the decide and the run), and one who holds it, whoever started the run, adds no
// authority to the run.
func TestDecide_ContinuesTheOriginalStartersAuthority(t *testing.T) {
	selina := tasks.Actor{UserID: "selina", AuthMethod: "session"}
	need := func(extra ...rbac.Permission) func(*tasks.Common) {
		return func(c *tasks.Common) {
			c.Perms.Start = rbac.AllOf(append([]rbac.Permission{"gotham:run"}, extra...)...)
		}
	}
	started := make(chan tasks.RunID, 1)
	defs := []tasks.Definition{
		taskDef(string(foParent), blockUntilCtx(started), readOnly(string(foParent)), withResume(tasks.ResumeAsk), func(c *tasks.Common) {
			c.Enqueues = []tasks.Kind{foSys, foAudit}
		}),
		taskDef(string(foSys), okBody, readOnly(string(foSys)), need("core:system.manage")),
		taskDef(string(foAudit), okBody, readOnly(string(foAudit)), need("core:audit.view")),
	}
	edit := func(o *Options) {
		withPrincipal(o)
		o.Catalog = catalogWith(t, "gotham:run", "gotham:manage")
		o.Manifests = []Manifest{{Module: "gotham", Enabled: true}}
	}
	h := newHarness(t, defs, edit)
	ref, err := h.x.Start(asUser("selina", holdsSys...), foParent, tasks.StartRequest{Mode: tasks.ModeRequestLive})
	if err != nil {
		t.Fatal(err)
	}
	<-started
	if err := h.x.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	h = h.reboot(defs, edit)
	before := h.waitState(ref.ID, tasks.StateAwaitingDecision)
	if before.Actor != selina || len(before.ChildrenChecked) == 0 || before.Grants == "" {
		t.Fatalf("the paused run: actor %+v ChildrenChecked %v Grants %q, want selina's with a set", before.Actor, before.ChildrenChecked, before.Grants)
	}

	// She held Start at the pause and holds nothing now: refused, run unchanged.
	err = h.x.Decide(asUser("selina", "arkham:run"), ref.ID, tasks.DecideResume)
	if !isErr(err, tasks.ErrNotPermitted) || err == nil || !strings.Contains(err.Error(), "decide "+string(ref.ID)) {
		t.Fatalf("the original starter without Start at decision time: %v, want tasks.ErrNotPermitted naming the decide and the run", err)
	}
	if r := h.get(ref.ID); r.State != tasks.StateAwaitingDecision {
		t.Fatalf("a refused decision left the run %s", r.State)
	}

	// Another principal who holds Start decides; the run keeps selina's authority.
	if err := h.x.Decide(asUser("catwoman", append(holds("gotham:manage"), holdsPlain...)...), ref.ID, tasks.DecideResume); err != nil {
		t.Fatalf("decide by a holder of Start: %v", err)
	}
	h.waitState(ref.ID, tasks.StateQueued, tasks.StateRunning)
	after := h.get(ref.ID)
	if after.Actor != before.Actor || after.Origin != before.Origin || after.Grants != before.Grants ||
		!sameKinds(after.ChildrenChecked, before.ChildrenChecked) || !sameKinds(after.WindowChecked, before.WindowChecked) {
		t.Errorf("the decided run's authority changed:\n before actor %+v origin %q grants %q checked %v\n after  actor %+v origin %q grants %q checked %v",
			before.Actor, before.Origin, before.Grants, before.ChildrenChecked, after.Actor, after.Origin, after.Grants, after.ChildrenChecked)
	}
	var decider *tasks.Actor
	for p, err := range h.stores.Runs.Pages(context.Background(), ref.ID, tasks.PageQuery{Page: tasks.PageEvents, Limit: 1000}) {
		if err != nil {
			t.Fatal(err)
		}
		if p.Event.Event == "decide" {
			decider = p.Event.Actor
		}
	}
	if decider == nil || decider.UserID != "catwoman" {
		t.Errorf("the decide event's actor = %+v, want catwoman (who decided, not who started)", decider)
	}
}
