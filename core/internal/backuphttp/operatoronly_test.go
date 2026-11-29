// file: core/internal/backuphttp/operatoronly_test.go
// version: 1.0.0
// guid: 4d652b85-02d8-4aff-8c38-ff231121c6ee
// last-edited: 2026-11-29

package backuphttp

import (
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/falkcorp/mediacore/auth"
	"github.com/falkcorp/mediacore/backup"
	"github.com/falkcorp/mediacore/rbac"
)

// The routes that apply an archive (import, restore, revert) are operator-only
// while the install has no owner: the zero Deps refuses, and only an app that
// sets Deps.AllowApplyBeforeOwner is exempt. Every cell drives the real route table over the doubles and asserts the new
// code, so a cell cannot pass on an older refusal of the same status.

// applyCases are the gated routes of bhCases, by name.
var applyCases = []string{"import", "restore", "revert"}

func bhCaseNamed(t *testing.T, name string) bhCase {
	t.Helper()
	for _, c := range bhCases() {
		if c.name == name {
			return c
		}
	}
	t.Fatalf("no case %q", name)
	return bhCase{}
}

// operatorOnlyRig mounts the routes with ownerSet as the owner reader and
// allow as the app's opt-out. The owner guard follows ownerSet, as
// core.auth.owner.required does: while no owner is set it falls back to
// core:admin, the state the gate exists for.
func operatorOnlyRig(t *testing.T, allow bool, ownerSet func() bool) *bhRig {
	t.Helper()
	r := newBHRig(t)
	r.ownerRequired = func() bool { return ownerSet != nil && ownerSet() }
	r.mount(Deps{
		Catalogue: r.cat, Restorer: r.rst, Rewrapper: r.rw, Enqueuer: r.enq, Audit: r.rec,
		OwnerSet: ownerSet, AllowApplyBeforeOwner: allow,
	})
	return r
}

func never() bool  { return false }
func always() bool { return true }

// refusedOperatorOnly asserts rep is the class refusal.
func refusedOperatorOnly(t *testing.T, what string, rep bhReply) {
	t.Helper()
	pb := bhProblem(t, rep)
	if rep.status != http.StatusForbidden || pb.Code != backup.OperatorOnlyCode || pb.Detail != backup.OperatorOnlyMessage {
		t.Errorf("%s = %d %s, want 403 %s with the class message", what, rep.status, rep.body, backup.OperatorOnlyCode)
	}
}

// TestOperatorOnly_AppliesAreRefusedToEveryCallerWhileUnowned: with no owner, a
// session admin (the §4.8 fallback), an owner-assurance session and a delegated
// session are all refused, and nothing is applied: no service call, no
// collaborator call, no audit record.
func TestOperatorOnly_AppliesAreRefusedToEveryCallerWhileUnowned(t *testing.T) {
	for _, name := range applyCases {
		c := bhCaseNamed(t, name)
		for who, p := range map[string]*auth.Principal{
			"session admin":     bhAs(auth.MethodSession, rbac.CoreAdmin),
			"owner session":     bhOwner(rbac.CoreAdmin),
			"delegated session": bhAs(auth.MethodSessionDelegated, rbac.CoreAdmin),
		} {
			t.Run(name+"/"+who, func(t *testing.T) {
				r := operatorOnlyRig(t, false, never)
				refusedOperatorOnly(t, who, r.run(p, c))
				r.untouched("refused apply")
				if n := len(r.rec.records); n != 0 {
					t.Errorf("%d audit records, want none", n)
				}
			})
		}
	}
}

// TestOperatorOnly_AKeyIsStillRefused: an API key is refused by the interactive
// guard, which runs first, so this cell asserts the refusal and that nothing is
// applied. It passes without the gate and is not evidence of it.
func TestOperatorOnly_AKeyIsStillRefused(t *testing.T) {
	for _, name := range applyCases {
		c := bhCaseNamed(t, name)
		t.Run(name, func(t *testing.T) {
			r := operatorOnlyRig(t, false, never)
			p := bhAs(auth.MethodAPIKey, rbac.CoreAdmin)
			if rep := r.run(p, c); rep.status != http.StatusForbidden {
				t.Errorf("= %d %s, want 403", rep.status, rep.body)
			}
			r.untouched("key")
		})
	}
}

// TestOperatorOnly_TheGuardsAnswerFirst: a caller the route's own guards refuse
// is told that, not the operator-only class, so an unauthorised caller learns
// nothing about the install.
func TestOperatorOnly_TheGuardsAnswerFirst(t *testing.T) {
	for _, name := range applyCases {
		c := bhCaseNamed(t, name)
		t.Run(name, func(t *testing.T) {
			r := operatorOnlyRig(t, false, never)
			if rep := r.run(nil, c); rep.status != http.StatusUnauthorized {
				t.Errorf("anonymous = %d %s, want 401", rep.status, rep.body)
			}
			rep := r.run(bhOwner("core:users.view"), c)
			if pb := bhProblem(t, rep); rep.status != http.StatusForbidden || pb.Code != "permission_denied" {
				t.Errorf("without the permission = %d %s, want 403 permission_denied", rep.status, rep.body)
			}
			r.untouched("guards first")
		})
	}
}

// TestOperatorOnly_AnOwnerLiftsItAtCallTime: the owner is read on every request,
// so one set after the boot lifts the refusal on the next one, and the existing
// rules then apply unchanged (the owner restores; a non-owner is told
// owner_required).
func TestOperatorOnly_AnOwnerLiftsItAtCallTime(t *testing.T) {
	for _, name := range applyCases {
		c := bhCaseNamed(t, name)
		t.Run(name, func(t *testing.T) {
			var set atomic.Bool
			r := operatorOnlyRig(t, false, set.Load)
			admin := bhAs(auth.MethodSession, rbac.CoreAdmin)
			refusedOperatorOnly(t, "before the owner", r.run(admin, c))
			r.untouched("before the owner")

			set.Store(true)
			if rep := r.run(c.grant(), c); rep.status != c.ok {
				t.Errorf("owner after an owner is set = %d %s, want %d", rep.status, rep.body, c.ok)
			}
			// Import has no owner guard (interactive plus core:system.manage), so
			// its rules after an owner exists are unchanged too: a session admin
			// imports. Restore and revert demand the owner.
			rep := r.run(admin, c)
			if !c.owner {
				if rep.status != c.ok {
					t.Errorf("session admin after an owner is set = %d %s, want %d (import has no owner guard)", rep.status, rep.body, c.ok)
				}
				return
			}
			if pb := bhProblem(t, rep); rep.status != http.StatusForbidden || pb.Code != "owner_required" {
				t.Errorf("non-owner admin after an owner is set = %d %s, want 403 owner_required", rep.status, rep.body)
			}
		})
	}
}

// TestOperatorOnly_TheZeroValueRefuses: Deps with no OwnerSet and no opt-out
// (what a mount that forgot both builds) refuses every apply. The default is
// closed: this is the cell that fails if the zero value ever means ungated. The
// caller is an owner-assurance admin, which every existing rule admits.
func TestOperatorOnly_TheZeroValueRefuses(t *testing.T) {
	for _, name := range applyCases {
		c := bhCaseNamed(t, name)
		t.Run(name, func(t *testing.T) {
			r := newBHRig(t)
			r.ownerRequired = func() bool { return false }
			r.mount(Deps{Catalogue: r.cat, Restorer: r.rst, Rewrapper: r.rw, Enqueuer: r.enq, Audit: r.rec})
			refusedOperatorOnly(t, "zero value", r.run(bhOwner(rbac.CoreAdmin), c))
			r.untouched("zero value")
			if n := len(r.rec.records); n != 0 {
				t.Errorf("%d audit records, want none", n)
			}
		})
	}
}

// TestOperatorOnly_BareDepsRefuseBeforeUnavailable: a literal Deps{} (no
// collaborators, no OwnerSet, no opt-out) answers an authorised apply with the
// class refusal, not 503: the default is closed before the route looks for a
// service. The other routes still answer 503 unavailable.
func TestOperatorOnly_BareDepsRefuseBeforeUnavailable(t *testing.T) {
	for _, c := range bhCases() {
		t.Run(c.name, func(t *testing.T) {
			r := newBHRig(t)
			r.ownerRequired = func() bool { return false }
			r.mount(Deps{})
			if c.name == "import" || c.name == "restore" || c.name == "revert" {
				refusedOperatorOnly(t, "bare Deps{}", r.run(bhOwner(rbac.CoreAdmin), c))
				return
			}
			rep := r.run(bhAs(auth.MethodSession, rbac.CoreAdmin), c)
			if pb := bhProblem(t, rep); rep.status != http.StatusServiceUnavailable || pb.Code != "unavailable" {
				t.Errorf("bare Deps{} = %d %s, want 503 unavailable", rep.status, rep.body)
			}
		})
	}
}

// TestOperatorOnly_NoOwnerReaderRefuses: a nil OwnerSet reads as no owner for
// ever, so the refusal is the same with the opt-out off, whatever else is wired.
func TestOperatorOnly_NoOwnerReaderRefuses(t *testing.T) {
	for _, name := range applyCases {
		c := bhCaseNamed(t, name)
		t.Run(name, func(t *testing.T) {
			r := operatorOnlyRig(t, false, nil)
			refusedOperatorOnly(t, "nil OwnerSet", r.run(bhOwner(rbac.CoreAdmin), c))
			r.untouched("nil OwnerSet")
		})
	}
}

// TestOperatorOnly_AnOwnerClearedRearmsIt: the owner is read on every request in
// both directions. With an owner set an apply is allowed and the owner rules
// apply; once the owner is cleared the next apply is refused with the class
// code, so an install that goes back to unowned is operator-only again and
// nothing was cached at construction.
func TestOperatorOnly_AnOwnerClearedRearmsIt(t *testing.T) {
	for _, name := range applyCases {
		c := bhCaseNamed(t, name)
		t.Run(name, func(t *testing.T) {
			var set atomic.Bool
			set.Store(true)
			r := operatorOnlyRig(t, false, set.Load)
			if rep := r.run(c.grant(), c); rep.status != c.ok {
				t.Fatalf("owner while an owner is set = %d %s, want %d", rep.status, rep.body, c.ok)
			}
			if c.owner {
				// The owner rules apply unchanged while owned.
				rep := r.run(bhAs(auth.MethodSession, rbac.CoreAdmin), c)
				if pb := bhProblem(t, rep); rep.status != http.StatusForbidden || pb.Code != "owner_required" {
					t.Errorf("non-owner admin while owned = %d %s, want 403 owner_required", rep.status, rep.body)
				}
			}
			applied := len(r.rec.records)

			set.Store(false)
			// The owner guard falls back to core:admin once no owner is set, so the
			// caller that reaches the gate holds it.
			refusedOperatorOnly(t, "owner after the owner was cleared", r.run(bhOwner(rbac.CoreAdmin), c))
			refusedOperatorOnly(t, "admin after the owner was cleared", r.run(bhAs(auth.MethodSession, rbac.CoreAdmin), c))
			if n := len(r.rec.records); n != applied {
				t.Errorf("%d audit records after the refusals, want %d (the apply before them)", n, applied)
			}
			set.Store(true)
			if rep := r.run(c.grant(), c); rep.status != c.ok {
				t.Errorf("owner after the owner was set again = %d %s, want %d", rep.status, rep.body, c.ok)
			}
		})
	}
}

// TestOperatorOnly_OptOutChangesNothing: with AllowApplyBeforeOwner the routes
// are what they were before the gate existed, with no owner set: the fallback
// lets an interactive admin apply, whatever OwnerSet says.
func TestOperatorOnly_OptOutChangesNothing(t *testing.T) {
	for _, name := range applyCases {
		c := bhCaseNamed(t, name)
		for label, set := range map[string]func() bool{"no owner": never, "owner": always, "no reader": nil} {
			t.Run(name+"/"+label, func(t *testing.T) {
				r := operatorOnlyRig(t, true, set)
				r.ownerRequired = func() bool { return false }
				if rep := r.run(bhAs(auth.MethodSession, rbac.CoreAdmin), c); rep.status != c.ok {
					t.Errorf("= %d %s, want %d", rep.status, rep.body, c.ok)
				}
			})
		}
	}
}

// TestOperatorOnly_OnlyAppliesAreGated: every other route answers as it did
// while operator-only.
func TestOperatorOnly_OnlyAppliesAreGated(t *testing.T) {
	for _, c := range bhCases() {
		if c.name == "import" || c.name == "restore" || c.name == "revert" {
			continue
		}
		t.Run(c.name, func(t *testing.T) {
			r := operatorOnlyRig(t, false, never)
			// An interactive admin, which the owner guard's fallback admits while no
			// owner is set.
			if rep := r.run(bhAs(auth.MethodSession, rbac.CoreAdmin), c); rep.status != c.ok {
				t.Errorf("= %d %s, want %d", rep.status, rep.body, c.ok)
			}
		})
	}
}

// TestOperatorOnly_TheTableMarksExactlyTheApplies pins which routes the table
// gates, so a new route that applies an archive has to be a decision.
func TestOperatorOnly_TheTableMarksExactlyTheApplies(t *testing.T) {
	want := map[string]bool{"importBackup": true, "restoreBackup": true, "revertRestore": true}
	got := map[string]bool{}
	for _, def := range newAPI(Deps{}).routeTable() {
		if def.gate.applies {
			got[def.name] = true
		}
	}
	for n := range want {
		if !got[n] {
			t.Errorf("route %s applies an archive and is not gated", n)
		}
	}
	for n := range got {
		if !want[n] {
			t.Errorf("route %s is gated and is not in the list of applies", n)
		}
	}
}
