// file: internal/books/route_starts.go
// version: 1.0.0
// guid: 2d7f4b93-5e18-4c6a-9b02-8a3e1f6c7d45
// last-edited: 2026-12-06

package books

import (
	"fmt"

	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
)

// ABO's F5-18 RouteStarts arms (tasks.Permissions.RouteStarts; design
// task-start-app-corequirement v1.5.1, sections 2.1 and 4.1 step 2). Each arm
// is one HEAD route that starts its kind with the route's own gate in place of
// the kind's Start, records route:<arm>, and skips the app's start floor. The
// arm's Req is the HEAD route's atom gate (Atom.Route, the route requirement
// the legacy manifest resolves the same atom to), so a start through the route
// asks exactly what HEAD asked.
//
// The first six are the owner's kept arms (ruling items 20/24, 2026-11-28). The
// last four are the HEAD routes that answered 500 under the floor because their
// gate was not the kind's Start plus floor (F5-18 oracle, 2026-12-06): series
// duplicates refresh, series deduplicate, bulk write-back and diagnostics
// submit-ai.
type routeArm struct {
	kind  tasks.Kind
	defID string // the HEAD op def the route enqueues (startOnCore's key)
	route string
	atom  string // the HEAD route gate
}

var routeArms = map[string]routeArm{
	// Kept arms (section 2.1).
	"itunes-import":                   {"books.itunes.import", "itunes.import", "POST /api/v1/itunes/import", "library.edit_metadata"},
	"metadata-batch-fetch-candidates": {"books.metadata.candidate-fetch", "metadata.candidate-fetch", "POST /api/v1/metadata/batch-fetch-candidates", "library.edit_metadata"},
	"openlibrary-download":            {"books.openlibrary.download", "openlibrary.download", "POST /api/v1/openlibrary/download", "integrations.manage"},
	"openlibrary-import":              {"books.openlibrary.import", "openlibrary.import", "POST /api/v1/openlibrary/import", "integrations.manage"},
	"authors-duplicates-refresh":      {"books.dedup.author-scan", "dedup.author-scan", "POST /api/v1/authors/duplicates/refresh", "library.edit_metadata"},
	"series-prune":                    {"books.dedup.series-prune", "dedup.series-prune", "POST /api/v1/series/prune", "library.edit_metadata"},
	// The four former-500 routes.
	"series-duplicates-refresh":  {"books.dedup.series-scan", "dedup.series-scan", "POST /api/v1/series/duplicates/refresh", "library.edit_metadata"},
	"series-deduplicate":         {"books.dedup.series-dedup", "dedup.series-dedup", "POST /api/v1/series/deduplicate", "library.edit_metadata"},
	"audiobooks-bulk-write-back": {"books.library.bulk-write-back", "library.bulk-write-back", "POST /api/v1/audiobooks/bulk-write-back", "library.edit_metadata"},
	"diagnostics-submit-ai":      {"books.diagnostics.ai-analyze", "diagnostics.ai-analyze", "POST /api/v1/diagnostics/submit-ai", "settings.manage"},
}

// routeArmForDef is the arm a HEAD def's one request caller stands for, by def
// ID and the kind the def resolved to (an arm names one kind): startOnCore names it on the start, and the executor honours it only for
// a request principal (the module's own system actor's start drops it).
func routeArmForDef(defID string, kind tasks.Kind) string {
	for name, a := range routeArms {
		if a.defID == defID && a.kind == kind {
			return name
		}
	}
	return ""
}

// atomRoute is the route requirement of HEAD's atom name (Atom.Route).
func atomRoute(name string) (rbac.Requirement, error) {
	for _, a := range AtomTable() {
		if a.Name == name {
			return a.Route, nil
		}
	}
	return rbac.Requirement{}, fmt.Errorf("books: route arms: no atom %q", name)
}

// withRouteArms returns defs with each arm added to its kind's definition. A
// kind the lists do not carry, or an arm whose atom is unknown, is a boot error:
// an arm that silently disappears would turn its route back into a 500.
func withRouteArms(defs []tasks.Definition) ([]tasks.Definition, error) {
	byKind := make(map[tasks.Kind]map[string]tasks.RouteStart)
	for name, a := range routeArms {
		req, err := atomRoute(a.atom)
		if err != nil {
			return nil, err
		}
		if byKind[a.kind] == nil {
			byKind[a.kind] = map[string]tasks.RouteStart{}
		}
		byKind[a.kind][name] = tasks.RouteStart{Route: a.route, Req: req}
	}
	out := make([]tasks.Definition, len(defs))
	for i, d := range defs {
		out[i] = d
		if arms, ok := byKind[d.Kind()]; ok {
			out[i] = tasks.WithRouteStarts(d, arms)
			delete(byKind, d.Kind())
		}
	}
	for k := range byKind {
		return nil, fmt.Errorf("books: route arms: %s is not in the task lists", k)
	}
	return out, nil
}
