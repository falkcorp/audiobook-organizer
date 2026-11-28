// file: core/kernel/sec9_viewer_test.go
// version: 0.1.0
// guid: affe9706-087a-4d44-a099-b91bf510b3ef
// last-edited: 2026-11-28

package kernel

import (
	"slices"
	"strings"
	"testing"

	"github.com/falkcorp/mediacore/internal/authz"
	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
)

// SEC-9 refuses a task kind that a viewer alone could start unless the definition
// states a reason (Permissions.StartableByViewers). viewerView.startScopes answers it by
// evaluating the Start requirement for a principal that holds every scope a
// viewer can hold and no other. rbac.Requirement is flat (one AllOf or AnyOf of
// scopes, or Public/AnyAuthenticated), so the nesting a requirement tree could
// have does not exist to test; the cases below are every shape the type admits.

// gothamScopes is a module's own permissions, as its Manifest declares them: a
// view scope, an action scope nothing implies, an action scope the view scope
// implies (a viewer that holds the one holds the other), and an action scope
// granted to the viewer role by default.
func gothamScopes() []rbac.PermissionSpec {
	return []rbac.PermissionSpec{
		{Name: "gotham:watch", Class: rbac.ClassView, Implies: []rbac.Permission{"gotham:signal"}},
		{Name: "gotham:patrol"},
		{Name: "gotham:signal"},
		{Name: "gotham:lookout", DefaultGrants: []rbac.RoleName{rbac.RoleViewer}},
	}
}

// sec9View is SEC-9's view over core's scopes and, when withGotham, a module's.
func sec9View(t *testing.T, withGotham bool) *viewerView {
	t.Helper()
	var mods []identityModule
	if withGotham {
		mods = append(mods, identityModule{ID: "gotham", Permissions: gothamScopes()})
	}
	v, err := newViewerView(mods)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestSEC9_ViewStartScopes(t *testing.T) {
	v := sec9View(t, true)
	const (
		view1  = "core:tasks.view"      // view-class, a seed viewer's
		view2  = "core:system.view"     // view-class, no seed role's
		action = "core:library.manage"  // action-class
		other  = "core:settings.manage" // action-class
		self   = "core:self"            // action-class, granted to the viewer seed
		mine   = "gotham:unlisted"      // a module scope no module declared
		mview  = "gotham:watch"         // a module's view-class scope
		mact   = "gotham:patrol"        // a module's action scope nothing a viewer holds implies
		msig   = "gotham:signal"        // action-class, implied by gotham:watch
		mseed  = "gotham:lookout"       // action-class, granted to the viewer role by the module
	)
	for _, tc := range []struct {
		name   string
		req    rbac.Requirement
		scopes []rbac.Permission
		open   bool
	}{
		{"all of one view scope", rbac.AllOf(view1), []rbac.Permission{view1}, false},
		{"all of two view scopes", rbac.AllOf(view1, view2), []rbac.Permission{view1, view2}, false},
		{"all of a view and an action scope", rbac.AllOf(view2, action), nil, false},
		{"all of a view and the scope the viewer seed holds", rbac.AllOf(view1, self), []rbac.Permission{view1}, false},
		{"all of a view and an unknown scope", rbac.AllOf(view1, mine), []rbac.Permission{view1}, false},
		{"all of a view, an unknown and an action scope", rbac.AllOf(view1, mine, action), nil, false},
		{"all of an unknown scope", rbac.AllOf(mine), nil, true},
		{"all of an action scope", rbac.AllOf(action), nil, false},
		{"all of the viewer seed's action scope", rbac.AllOf(self), nil, true},
		{"any of a view and an action scope", rbac.AnyOf(view2, action), []rbac.Permission{view2}, false},
		{"any of two action scopes", rbac.AnyOf(action, other), nil, false},
		{"any of an action and an unknown scope", rbac.AnyOf(action, mine), nil, true},
		{"any of a view and an unknown scope", rbac.AnyOf(view1, mine), []rbac.Permission{view1}, false},
		{"any of two view scopes", rbac.AnyOf(view1, view2), []rbac.Permission{view1, view2}, false},
		{"public", rbac.Public, nil, true},
		{"any authenticated", rbac.AnyAuthenticated, nil, true},
		{"delegated", rbac.Delegated("the mounted handler checks"), nil, false},
		{"legacy atom", rbac.LegacyAtom("scan.trigger"), nil, false},
		{"empty all of is the zero requirement", rbac.AllOf(), nil, false},
		{"empty any of is the zero requirement", rbac.AnyOf(), nil, false},
		// A module's own scopes, declared in its manifest, are in the catalog.
		{"all of a module's view scope", rbac.AllOf(mview), []rbac.Permission{mview}, false},
		{"all of a module's action scope", rbac.AllOf(mact), nil, false},
		{"all of a module's scope the viewer role is granted", rbac.AllOf(mseed), nil, true},
		{"all of a scope a viewer's view scope implies", rbac.AllOf(msig), nil, true},
		{"all of a module's view and action scope", rbac.AllOf(mview, mact), nil, false},
		{"any of two module action scopes", rbac.AnyOf(mact, other), nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scopes, open := v.startScopes(tc.req)
			if !slices.Equal(scopes, tc.scopes) || open != tc.open {
				t.Errorf("startScopes(%s) = %v, open %v; want %v, open %v", tc.req, scopes, open, tc.scopes, tc.open)
			}
		})
	}
	// Over core's catalog alone a module's scopes are not in it, so they read as
	// unknown and fail closed: the same kinds the live catalog judges by class.
	core := sec9View(t, false)
	if _, open := core.startScopes(rbac.AllOf(mact)); !open {
		t.Errorf("a module scope over a catalog without the module = open %v, want it to fail closed", open)
	}
}

// TestSEC9_ImplicationClosureIsTransitive: a viewer holds what its view scopes
// imply, through any chain, not one step.
func TestSEC9_ImplicationClosureIsTransitive(t *testing.T) {
	v, err := newViewerView([]identityModule{{ID: "gotham", Permissions: []rbac.PermissionSpec{
		{Name: "gotham:watch", Class: rbac.ClassView, Implies: []rbac.Permission{"gotham:signal"}},
		{Name: "gotham:signal", Implies: []rbac.Permission{"gotham:alarm"}},
		{Name: "gotham:alarm"},
		{Name: "gotham:vault"},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	for p, want := range map[rbac.Permission]bool{"gotham:signal": true, "gotham:alarm": true, "gotham:vault": false} {
		if got := v.satisfies(rbac.AllOf(p)); got != want {
			t.Errorf("a viewer satisfies AllOf(%s) = %v, want %v", p, got, want)
		}
	}
}

// TestSEC9_RefusesWhatAViewerCanStart: through registration, a Start requirement
// a viewer alone satisfies is refused until the definition states a reason, and
// one a viewer cannot satisfy is not.
func TestSEC9_RefusesWhatAViewerCanStart(t *testing.T) {
	with := func(r rbac.Requirement, reason string) func(*tasks.TaskSpec[struct{}, struct{}]) {
		return func(s *tasks.TaskSpec[struct{}, struct{}]) {
			s.Perms.Start = r
			s.Perms.StartableByViewers = reason
		}
	}
	for _, tc := range []struct {
		name    string
		req     rbac.Requirement
		refused string
	}{
		{"view beside an action scope", rbac.AllOf("core:tasks.view", "core:tasks.manage"), ""},
		{"any of two action scopes", rbac.AnyOf("core:tasks.manage", "core:library.manage"), ""},
		{"view alone", rbac.AllOf("core:tasks.view"), "view-class"},
		{"any of a view and an action scope", rbac.AnyOf("core:tasks.view", "core:tasks.manage"), "view-class"},
		{"view beside an unknown scope", rbac.AllOf("core:tasks.view", "gotham:unlisted"), "view-class"},
		{"public", rbac.Public, "every signed-in viewer satisfies"},
		{"any authenticated", rbac.AnyAuthenticated, "every signed-in viewer satisfies"},
		{"the scope the viewer seed holds", rbac.AllOf("core:self"), "every signed-in viewer satisfies"},
		{"a scope no module declared", rbac.AllOf("gotham:unlisted"), "every signed-in viewer satisfies"},
		{"any of an action and an unknown scope", rbac.AnyOf("core:tasks.manage", "gotham:unlisted"), "every signed-in viewer satisfies"},
		{"a module's view scope", rbac.AllOf("gotham:watch"), "view-class"},
		{"a scope a module's view scope implies", rbac.AllOf("gotham:signal"), "every signed-in viewer satisfies"},
		{"a module's own action scope", rbac.AllOf("gotham:patrol"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withScopes := func(m *module.Manifest) { m.Permissions = gothamScopes() }
			c, _ := taskConfig(t, gotham([]tasks.Kind{patrolKind}, patrol(with(tc.req, ""))).with(withScopes))
			_, err := newK(t, c)
			if tc.refused == "" {
				if err != nil {
					t.Fatalf("New = %v, want the registration accepted", err)
				}
			} else if !hasKind(err, module.ProblemInvalidRegistration) || !strings.Contains(err.Error(), tc.refused) {
				t.Fatalf("New = %v, want a refusal naming %q", err, tc.refused)
			}
			c, _ = taskConfig(t, gotham([]tasks.Kind{patrolKind}, patrol(with(tc.req, "a reviewed reason"))).with(withScopes))
			mustNew(t, c)
		})
	}
}

// TestSEC9_AViewerSeedStillTripsWhatItCanSatisfy: the built-in viewer role's real
// permission set, compiled by core's own checker, satisfies no one- or two-scope
// requirement that names a view-class scope without SEC-9 finding it. The
// viewer's set is read from the catalog's DefaultGrants (core:self, the one
// action-class scope it holds, and the view scopes), so this fails if a new seed
// grant or a new view scope opens a start the rule misses.
func TestSEC9_AViewerSeedStillTripsWhatItCanSatisfy(t *testing.T) {
	v := sec9View(t, true)
	var seed, all []rbac.Permission
	for spec := range v.cat.All() {
		all = append(all, spec.Name)
		if slices.Contains(spec.DefaultGrants, rbac.RoleViewer) {
			seed = append(seed, spec.Name)
		}
	}
	if len(seed) == 0 {
		t.Fatal("the catalog grants the viewer seed nothing")
	}
	var heldAction []rbac.Permission
	for _, p := range seed {
		if spec, _ := v.cat.Lookup(p); spec.Class != rbac.ClassView {
			heldAction = append(heldAction, p)
		}
	}
	if !slices.Equal(heldAction, []rbac.Permission{"core:self", "gotham:lookout"}) {
		t.Errorf("the viewer seed's action-class scopes = %v, want core:self and the test module's lookout: a new one widens what SEC-9 must account for", heldAction)
	}
	// The oracle is core's own checker over what a viewer holds: every view-class
	// scope and every seed grant, with the implications the checker computes. SEC-9
	// must trip on everything it satisfies. The converse is not asked: a system
	// checker holds no AuthRequired scope and fails Sensitive ones, which a
	// signed-in viewer's session can hold, so SEC-9's model is deliberately the wider of the two.
	var viewerHeld []rbac.Permission
	for spec := range v.cat.All() {
		if !spec.AuthRequired && (spec.Class == rbac.ClassView || slices.Contains(spec.DefaultGrants, rbac.RoleViewer)) {
			viewerHeld = append(viewerHeld, spec.Name)
		}
	}
	viewer := authz.ForSystem(v.cat, viewerHeld)
	checked, satisfied := 0, 0
	check := func(req rbac.Requirement) {
		checked++
		want := viewer.Satisfies(req)
		if want {
			satisfied++
		}
		if want {
			if scopes, open := v.startScopes(req); len(scopes) == 0 && !open {
				t.Errorf("the viewer satisfies %s but SEC-9 does not trip on it", req)
			}
		}
	}
	for i, a := range all {
		check(rbac.AllOf(a))
		for _, b := range all[i+1:] {
			check(rbac.AllOf(a, b))
			check(rbac.AnyOf(a, b))
		}
	}
	if checked == 0 || satisfied == 0 {
		t.Fatalf("the oracle checked %d requirements and the viewer satisfied %d: the cell proves nothing", checked, satisfied)
	}
}
