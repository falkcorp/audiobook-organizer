// file: internal/repairs/kinds_fixers_test.go
// guid: 9e5b2d71-4a8c-4e03-b6f9-1d3c7a0e5b84

package repairs_test

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/tasks/taskstest"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/books"
	"github.com/falkcorp/audiobook-organizer/internal/plugins/maintenance"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

// These tests build the real maintenance plugin's registry, as that package's
// own tests do, and ask what the 27 fixers it registers at this base become.

// atomScopes is books' atom table, the resolver the kernel hands KindDeps.
func atomScopes(atom auth.Permission) ([]rbac.Permission, bool) {
	for _, a := range books.AtomTable() {
		if a.Name == string(atom) && len(a.Scopes) > 0 {
			return a.Scopes, true
		}
	}
	return nil, false
}

// noDeps is a plugin with no deps at all: building the registry reads none, and
// the tests here only ask what the fixers become. (What the fixers read when
// they run is TestFixers_PlanReplanAndApplyReadOnlyTheShellStores in the
// maintenance package, with working stores.)
type noDeps struct{ maintenance.ServerDeps }

// retiredAtBase are the fixers `52e732a28` retired after `ac4368bdb`: the
// brief's 25 are 22 at this base, and 23 with maintenance.merge-cleanup.
var retiredAtBase = []string{"maintenance.normalize-letter-l-ordinals", "maintenance.relink-stale-series", "dedup.split-books"}

func registryAt(t *testing.T) *repairs.Registry {
	t.Helper()
	return maintenance.New(noDeps{}).Repairs()
}

func TestRepairsKinds_Count(t *testing.T) {
	fixers := registryAt(t).List()
	require.Len(t, fixers, 29, "the maintenance plugin registers 29 fixers at this base (25 at ac4368bdb less the 3 retired since, plus maintenance.merge-cleanup, maintenance.auto-filled-status, maintenance.import-library-state, maintenance.added-at-from-source, maintenance.partial-download-copies, maintenance.resolve-author-conflicts, maintenance.stale-merge-marks and maintenance.hidden-copies, less the iTunes stale-path fixer removed with iTunes in 19a)")
	defs := repairs.Kinds(fixers, repairs.KindDeps{Scopes: atomScopes})
	require.Len(t, defs, len(fixers))

	seen := map[tasks.Kind]bool{}
	for i, d := range defs {
		want := tasks.Kind(repairs.KindPrefix + fixers[i].ID())
		require.Equal(t, want, d.Kind(), "kinds follow the lane's order")
		_, err := tasks.ParseKind(string(d.Kind()))
		require.NoError(t, err, "%s is a valid kind", d.Kind())
		require.False(t, seen[d.Kind()], "kinds are distinct: %s", d.Kind())
		seen[d.Kind()] = true
		require.Equal(t, tasks.ShapeFixer, d.Shape())
		require.Empty(t, tasks.Problems(d), "%s has no constructor problem", d.Kind())
	}
	for _, id := range retiredAtBase {
		require.False(t, seen[tasks.Kind(repairs.KindPrefix+id)], "%s is retired", id)
	}
	// The fixer id to kind table, in the lane's order, for the PR description.
	for i, f := range fixers {
		t.Logf("fixer %s ==> %s", f.ID(), defs[i].Kind())
	}
}

func TestRepairsKinds_Conformance(t *testing.T) {
	fixers := registryAt(t).List()
	taskstest.Conformance(t, repairs.Kinds(fixers, repairs.KindDeps{Scopes: atomScopes})...)
}

// Every fixer keeps HEAD's gate on its kind: starting and approving need the
// scopes of the permissions it names, reading the plan needs those and the
// route's library.view, and an admin-only fixer is not left at the default.
func TestRepairsKinds_EveryFixersGateResolves(t *testing.T) {
	fixers := registryAt(t).List()
	defs := repairs.Kinds(fixers, repairs.KindDeps{Scopes: atomScopes})
	for i, f := range fixers {
		c := tasks.CommonOf(defs[i])
		var want []rbac.Permission
		for _, atom := range repairs.RequiredPermissions(f) {
			s, ok := atomScopes(atom)
			require.True(t, ok, "%s: atom %s resolves", f.ID(), atom)
			want = append(want, s...)
		}
		require.ElementsMatch(t, want, c.Perms.Start.Permissions(), f.ID())
		require.ElementsMatch(t, want, c.Perms.Approve.Permissions(), f.ID())
		route, ok := atomScopes(repairs.RouteGate)
		require.True(t, ok, "the route gate resolves")
		require.ElementsMatch(t, append(slices.Clone(route), want...), c.Perms.View.Permissions(), f.ID())
	}
}
