// file: core/internal/executor/actor_parity_test.go
// version: 1.0.2
// guid: 6b2d9f40-1c83-4e75-a9d6-3f0e8a7c5b12
// last-edited: 2026-12-07

package executor

import (
	"context"
	"fmt"
	"testing"

	"github.com/falkcorp/mediacore/tasks"
)

// F5-18 reach, actor parity: what an imported run's actor lets a live caller do,
// held against what HEAD let the same caller do, per auth method and per
// operation. Core must never answer yes where HEAD answered no (a "wider"
// cell); the one place it does on this base is named below and is fixed by
// #5077, not by this branch.
//
// HEAD's rules (the model below) are the route's gate and then the handler's:
//
//   - cancel: POST /api/v3/ops/runs/:id/cancel is library.view
//     (internal/server/legacy_manifest.go:900), and then the run's own user,
//     by user id alone (opsv3/runs.go startedBy, :370-373; mayCancel :376-379),
//     or scan.trigger plus the definition's permissions. The method and the key
//     a request carried are not compared. The callers below hold neither
//     scan.trigger nor definition permissions, so cancel is library.view AND the
//     run's own user.
//   - view: GET /api/v3/ops/runs/:id is library.view (legacy_manifest.go:898),
//     and GetRun (opsv3/runs.go:80-97) has no own-user arm: the run's own user
//     without library.view is refused.
//   - discard: DELETE /api/v1/operations/v2/:id/record is settings.manage only
//     (legacy_manifest.go:797), with no own-run arm.
//
// library.view carries core:tasks.view and settings.manage carries
// core:tasks.manage in books' atom table (internal/books/atoms.go).
//
// Core compares the whole tasks.Actor ({UserID, AuthMethod, System};
// core/tasks/rc.go:87, no key id) in mayCancel (control.go) and moduleMayAct
// (module_client.go) for cancel and discard, and has no own-run read arm.
//
// The imports here carry the actor HEAD wrote, verbatim, which is what the M4
// import does on this branch. A live caller of the method session or
// session_delegated is stamped with the same spelling, so those two methods can
// match a run's actor; api_key, cf_access and abs are stamped token,
// ext:cfaccess and books.abs live, so an actor of HEAD's spelling never matches
// a live caller and the own-run arm cannot fire for them. (The import of the
// live spelling is parked on agent/platform-core-f5-18-m4-actor-norm until
// #5077 lands; it makes those three methods match too, and its cells belong with
// it.)

// headMethods is HEAD's auth method and the spelling a live principal of that
// method is stamped with (taskhttp actorOf).
var headMethods = []struct{ head, live string }{
	{"session", "session"},
	{"session_delegated", "session_delegated"},
	{"api_key", "token"},
	{"cf_access", "ext:cfaccess"},
	{"abs", "books.abs"},
}

type parityOp string

const (
	opCancel  parityOp = "cancel"
	opDiscard parityOp = "discard"
	opView    parityOp = "view"
)

// parityCaller is one caller: an actor holding at most library.view's and
// settings.manage's scopes (core:tasks.view and core:tasks.manage).
type parityCaller struct {
	name    string
	actor   tasks.Actor
	viewer  bool // holds library.view
	manager bool // holds settings.manage
	// ops is the operations the cell is asked of; nil is all three.
	ops []parityOp
}

// headAllows is HEAD's answer: the route's gate, then the handler's rule.
func headAllows(op parityOp, c parityCaller, runUser string) bool {
	switch op {
	case opCancel:
		return c.viewer && c.actor.UserID == runUser
	case opDiscard:
		return c.manager
	case opView:
		return c.viewer
	}
	panic(op)
}

type rights int

const (
	equal rights = iota
	narrower
	wider
)

func (r rights) String() string { return [...]string{"equal", "narrower", "wider"}[r] }

func compare(head, core bool) rights {
	switch {
	case head == core:
		return equal
	case head:
		return narrower
	}
	return wider
}

// parityCtx is a request of c's actor holding only the scopes c holds.
func parityCtx(c parityCaller) context.Context {
	g := grants{}
	if c.viewer {
		g[scopeTasksView] = true
	}
	if c.manager {
		g[scopeTasksManage] = true
	}
	return context.WithValue(context.Background(), callerKey{}, callerID{c.actor, g})
}

// TestImportedActor_RightsAgainstHEAD is the parity table: for each HEAD
// method, each caller, each kind and each operation, the live answer is
// compared with HEAD's. A wider cell fails. (The own-run cells that were wider
// until #5077 are equal now that run control needs Perms.Manage, F5-18 M1.)
func TestImportedActor_RightsAgainstHEAD(t *testing.T) {
	const (
		bruce  = "bruce.wayne"
		selina = "selina.kyle"
	)
	h := reachHarness(t, nil)
	const retired = tasks.Kind("gotham.retired")
	putSnapshot(t, h, retired, snapshotOfDef(t, taskDef("gotham.retired", okBody)))
	kinds := []struct {
		name string
		kind tasks.Kind
	}{{"kind this build does not register", retired}, {"registered kind", "gotham.patrol"}}

	next := 0
	for _, m := range headMethods {
		callers := []parityCaller{
			{name: "same user, same method", actor: tasks.Actor{UserID: bruce, AuthMethod: m.live}},
			{name: "same user, same method, holds library.view", actor: tasks.Actor{UserID: bruce, AuthMethod: m.live}, viewer: true},
			{name: "another user, same method", actor: tasks.Actor{UserID: selina, AuthMethod: m.live}},
			{name: "another user, same method, holds library.view", actor: tasks.Actor{UserID: selina, AuthMethod: m.live}, viewer: true},
			// settings.manage is what HEAD's discard asks. Cancel by a holder of the
			// manage scope is #5077's own rule (Manage AND the operation's
			// permission), so the cell is not asked of cancel here.
			{name: "another user, holds settings.manage", actor: tasks.Actor{UserID: selina, AuthMethod: m.live}, manager: true, ops: []parityOp{opDiscard, opView}},
		}
		for _, other := range headMethods {
			if other.live != m.live {
				callers = append(callers, parityCaller{name: "same user, method " + other.live, actor: tasks.Actor{UserID: bruce, AuthMethod: other.live}})
			}
		}
		for _, k := range kinds {
			for _, c := range callers {
				ops := c.ops
				if ops == nil {
					ops = []parityOp{opCancel, opDiscard, opView}
				}
				for _, op := range ops {
					// The run's actor is HEAD's, verbatim.
					runActor := tasks.Actor{UserID: bruce, AuthMethod: m.head}
					name := fmt.Sprintf("%s/%s/%s/%s", m.head, k.name, c.name, op)
					t.Run(name, func(t *testing.T) {
						next++
						id := fmt.Sprintf("parity-%04d", next)
						rec := doneRun(id, k.kind, tasks.StateSucceeded)
						rec.Actor = runActor
						importRuns(t, h, []tasks.RunRecord{rec})
						ctx := parityCtx(c)
						var core bool
						switch op {
						case opCancel:
							core = !isErr(h.x.Cancel(ctx, tasks.RunID(id)), tasks.ErrNotPermitted)
						case opDiscard:
							core = !isErr(h.x.Discard(ctx, tasks.RunID(id)), tasks.ErrNotPermitted)
						case opView:
							_, err := h.x.Get(ctx, tasks.RunID(id))
							core = err == nil
						}
						head := headAllows(op, c, bruce)
						got := compare(head, core)
						t.Logf("PARITY method=%s op=%s caller=%s head=%v core=%v: %v", m.head, op, c.name, head, core, got)
						if got == wider {
							t.Errorf("%s by %q: core allows, HEAD refuses (WIDER than HEAD)", op, c.name)
						}
					})
				}
			}
		}
	}
}
