// file: internal/books/route_starts_test.go
// version: 1.0.0
// guid: 8b1e5c27-4f93-4d06-a7e8-3c9d2f5a6b14
// last-edited: 2026-12-06

package books

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/books/cutover/kindrename"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
)

// The arms register on the real task lists: each arm's kind carries it with
// the HEAD route's atom gate as Req, no arm kind declares an Approval (P7), and
// every arm's def ID resolves to its kind through M4's mapping, so startOnCore
// names it for that route's start.
func TestRouteArms_RegisterOnTheRealLists(t *testing.T) {
	defs, err := bookTaskLists(listsFixture(t))
	require.NoError(t, err)
	defs, err = withRouteArms(defs)
	require.NoError(t, err)
	byKind := map[tasks.Kind]tasks.Definition{}
	for _, d := range defs {
		byKind[d.Kind()] = d
	}
	require.Len(t, routeArms, 10, "6 kept arms (ruling items 20/24) and the 4 former-500 routes")
	for name, a := range routeArms {
		d, ok := byKind[a.kind]
		require.True(t, ok, "%s: kind %s is not registered", name, a.kind)
		assert.Empty(t, tasks.Problems(d), "%s", name)
		c := tasks.CommonOf(d)
		arm, ok := c.Perms.RouteStarts[name]
		require.True(t, ok, "%s: not on %s", name, a.kind)
		want, err := atomRoute(a.atom)
		require.NoError(t, err)
		assert.Equal(t, want.String(), arm.Req.String(), "%s: Req is not the HEAD gate %s", name, a.atom)
		assert.Nil(t, c.Approval, "%s: an arm kind may not declare an Approval", name)
		tg, err := kindrename.Resolve(a.defID)
		require.NoError(t, err, "%s", name)
		rt, err := tg.ForRun(nil)
		require.NoError(t, err, "%s", name)
		assert.Equal(t, a.kind, rt.Kind, "%s: def %s resolves elsewhere", name, a.defID)
		assert.Equal(t, name, routeArmForDef(a.defID, a.kind))
	}
	assert.Empty(t, routeArmForDef("dedup.series-scan", "books.dedup.author-scan"), "an arm names one kind")
}

// C25 at ABO's table: an arm holder who lacks books:scan (and the kind's Start)
// still starts the kind through the route, because the arm replaces Start and
// the floor (the executor's TestRouteStart_* cells pin the mechanism). Pinned
// here as data: no arm's Req asks books:scan.
func TestRouteArms_ArmHoldersNeedNoScan(t *testing.T) {
	for name, a := range routeArms {
		req, err := atomRoute(a.atom)
		require.NoError(t, err)
		assert.False(t, slices.Contains(req.Permissions(), "books:scan"), "%s: the route gate never asked scan.trigger", name)
	}
}

// C12b's route-parent arm: a route-started parent's declared children are
// covered by the arm's Req alone (never Start plus floor). A pair that is not
// covered fails here and is escalated, never fixed by flooring the parent.
func TestRouteArms_ChildrenCoveredByTheArm(t *testing.T) {
	defs, err := bookTaskLists(listsFixture(t))
	require.NoError(t, err)
	floors := map[tasks.Kind]rbac.Requirement{}
	for _, r := range taskStartCoRequirements() {
		if !r.Need.IsZero() {
			floors[r.Kind] = r.Need
		}
	}
	enq := map[tasks.Kind][]tasks.Kind{}
	for _, d := range defs {
		enq[d.Kind()] = tasks.CommonOf(d).Enqueues
	}
	var uncovered []string
	for name, a := range routeArms {
		req, err := atomRoute(a.atom)
		require.NoError(t, err)
		var cover []rbac.Permission
		if req.Kind() == rbac.KindAllOf {
			cover = req.Permissions()
		}
		for _, child := range enq[a.kind] {
			for _, p := range floors[child].Permissions() {
				if !slices.Contains(cover, p) {
					uncovered = append(uncovered, name+": "+string(a.kind)+" -> "+string(child))
					break
				}
			}
		}
	}
	assert.Empty(t, uncovered, "a route parent's floored child is not covered by the arm's Req")
}
