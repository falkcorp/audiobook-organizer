// file: internal/server/wire_integrations_kept_routes_test.go
// version: 0.1.0
// guid: 2f8c6b14-d7a3-4e90-b5c1-6a9e03d4f782
// last-edited: 2026-11-28

package server

import (
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// keptIntegrationPredecessors are the legacy routes that serve what core's
// integration routes cannot express per kind yet (F7-09 round 2, per-kind table:
// docs/plans/platform-core/f7-09-integrations-per-kind-reach.md, table 5). Each
// stays alive after the F7-09 mount:
//
//   - GET /metadata/providers/throttles asks library.view; core's metadata health
//     asks the settings atom's seven scopes, and core cannot express books:view
//     yet, so library.view holders would lose the read.
//   - POST /ai/test-connection asks library.edit_metadata, the same for ai test.
//   - GET /deluge/status and POST /deluge/test-connection ask the
//     integrations.manage atom, which core serves for no download-kind route until
//     the W6 per-kind co-requirement lands (core answers 404 and names these).
//
// This is the retirement guard: the cells fail if one of them is registered as a
// 410 stub (the retired*Routes lists of the *_gone_test.go files are what retire a
// route), is dropped from the router, or is added to a retired list.
var keptIntegrationPredecessors = []struct{ method, pattern, path string }{
	{http.MethodGet, "/api/v1/metadata/providers/throttles", "/api/v1/metadata/providers/throttles"},
	{http.MethodPost, "/api/v1/ai/test-connection", "/api/v1/ai/test-connection"},
	{http.MethodGet, "/api/v1/deluge/status", "/api/v1/deluge/status"},
	{http.MethodPost, "/api/v1/deluge/test-connection", "/api/v1/deluge/test-connection"},
}

// TestKeptIntegrationPredecessors_AreRegisteredAndNotGone: each route is on the
// router and answers for real, not with the shared 410 stub.
func TestKeptIntegrationPredecessors_AreRegisteredAndNotGone(t *testing.T) {
	f := setupCredGuardServer(t)
	registered := map[string]bool{}
	for _, r := range f.srv.router.Routes() {
		registered[r.Method+" "+r.Path] = true
	}
	for _, k := range keptIntegrationPredecessors {
		t.Run(k.method+" "+k.pattern, func(t *testing.T) {
			require.True(t, registered[k.method+" "+k.pattern], "route not registered: retiring it needs a core route that can express its requirement")
			w := f.do(t, f.sessionToken, k.method, k.path, nil)
			assert.NotEqual(t, http.StatusGone, w.Code, w.Body.String())
			assert.NotContains(t, w.Body.String(), `"error":"gone"`)
		})
	}
}

// retiredRouteList is one retired*Routes list reduced to the routes it names:
// method and the pattern the router registers (the pattern field, or the path
// for the two lists that carry only a path, whose routes have no path params).
type retiredRouteList struct {
	name   string
	routes [][2]string
}

// retiredRouteLists is every retired*Routes list of the package's tests. The lists
// have different struct shapes, so each is converted by hand; the cell below
// (TestRetiredRouteLists_AreAllIterated) fails when a list exists that this
// function does not return, or names one that no longer exists, so a tenth list
// cannot slip past the kept-route guard.
func retiredRouteLists() []retiredRouteList {
	var out []retiredRouteList
	add := func(name string, n int, at func(i int) [2]string) {
		l := retiredRouteList{name: name}
		for i := range n {
			l.routes = append(l.routes, at(i))
		}
		out = append(out, l)
	}
	add("retiredMergeUndoRoutes", len(retiredMergeUndoRoutes), func(i int) [2]string {
		return [2]string{retiredMergeUndoRoutes[i].method, retiredMergeUndoRoutes[i].pattern}
	})
	add("retiredBookDuplicatesRoutes", len(retiredBookDuplicatesRoutes), func(i int) [2]string {
		return [2]string{retiredBookDuplicatesRoutes[i].method, retiredBookDuplicatesRoutes[i].path}
	})
	add("retiredVersionAliasRoutes", len(retiredVersionAliasRoutes), func(i int) [2]string {
		return [2]string{retiredVersionAliasRoutes[i].method, retiredVersionAliasRoutes[i].pattern}
	})
	add("retiredLifecycleRoutes", len(retiredLifecycleRoutes), func(i int) [2]string {
		return [2]string{retiredLifecycleRoutes[i].method, retiredLifecycleRoutes[i].pattern}
	})
	add("retiredCatalogReviewRoutes", len(retiredCatalogReviewRoutes), func(i int) [2]string {
		return [2]string{retiredCatalogReviewRoutes[i].method, retiredCatalogReviewRoutes[i].pattern}
	})
	add("retiredAudiobookRoutes", len(retiredAudiobookRoutes), func(i int) [2]string {
		return [2]string{retiredAudiobookRoutes[i].method, retiredAudiobookRoutes[i].pattern}
	})
	add("retiredLibraryRoutes", len(retiredLibraryRoutes), func(i int) [2]string {
		return [2]string{retiredLibraryRoutes[i].method, retiredLibraryRoutes[i].path}
	})
	add("retiredEntityRoutes", len(retiredEntityRoutes), func(i int) [2]string {
		return [2]string{retiredEntityRoutes[i].method, retiredEntityRoutes[i].pattern}
	})
	add("retiredMetadataRoutes", len(retiredMetadataRoutes), func(i int) [2]string {
		return [2]string{retiredMetadataRoutes[i].method, retiredMetadataRoutes[i].pattern}
	})
	return out
}

// TestKeptIntegrationPredecessors_AreInNoRetiredList: no retired*Routes list
// names a kept route, so adding GET throttles (or another) to any of them fails
// by name before the 410 stub is even wired. Every list is checked, not only the
// ones that name neighbours of these routes.
func TestKeptIntegrationPredecessors_AreInNoRetiredList(t *testing.T) {
	for _, l := range retiredRouteLists() {
		retired := map[string]bool{}
		for _, r := range l.routes {
			retired[r[0]+" "+r[1]] = true
		}
		for _, k := range keptIntegrationPredecessors {
			assert.False(t, retired[k.method+" "+k.pattern], "%s %s is kept for the per-kind reach and must not be in %s", k.method, k.pattern, l.name)
		}
	}
}

// TestRetiredRouteLists_AreAllIterated keeps the guard above whole: it parses the
// package's test files for every top-level `var retired<Name>Routes` and requires
// retiredRouteLists to return exactly that set, so a list added to a *_gone_test.go
// and not to the function fails here by name, and so does a list the function
// still names after it was deleted.
func TestRetiredRouteLists_AreAllIterated(t *testing.T) {
	dir, err := os.Getwd() // not runtime.Caller: CI builds with -trimpath
	require.NoError(t, err)
	declared, err := declaredRetiredRouteLists(dir)
	require.NoError(t, err)
	require.NotEmpty(t, declared, "the scan found no retired*Routes list: the pattern or the directory is wrong")

	iterated := map[string]bool{}
	for _, l := range retiredRouteLists() {
		iterated[l.name] = true
	}
	for name := range declared {
		assert.True(t, iterated[name], "%s is declared in %s but retiredRouteLists does not return it: the kept-route guard skips it", name, declared[name])
	}
	for name := range iterated {
		_, ok := declared[name]
		assert.True(t, ok, "retiredRouteLists returns %s, which no test file declares", name)
	}
}

// retiredListName matches the lists the guard covers.
var retiredListName = regexp.MustCompile(`^retired\w+Routes$`)

// declaredRetiredRouteLists is the top-level vars of dir's *_test.go files named
// retired<...>Routes, with the file each is in. It reads the source rather than
// the package, because Go cannot enumerate package-level variables at run time.
func declaredRetiredRouteLists(dir string) (map[string]string, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*_test.go"))
	if err != nil {
		return nil, err
	}
	found := map[string]string{}
	fset := token.NewFileSet()
	for _, f := range files {
		file, err := parser.ParseFile(fset, f, nil, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		for _, d := range file.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || gd.Tok != token.VAR {
				continue
			}
			for _, sp := range gd.Specs {
				for _, n := range sp.(*ast.ValueSpec).Names {
					if retiredListName.MatchString(n.Name) {
						found[n.Name] = filepath.Base(f)
					}
				}
			}
		}
	}
	return found, nil
}
