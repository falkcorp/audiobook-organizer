// file: internal/books/operator_layers_enumeration_test.go
// version: 1.0.0
// guid: 3b7e5d21-9c48-4a06-8f1d-62e0a4c97b35
// last-edited: 2026-11-28

package books

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// operatorLayerExclusions are the refuse* functions of this package that are NOT
// refusals over the operator layers, each with the reason config check does not
// run it. Every other refuse* function (RefuseOperatorLayers itself aside) must
// be reached through RefuseOperatorLayers and only through it.
var operatorLayerExclusions = map[string]string{
	"refuseOrphanedStore":    "needs the resolved store path and state directory; config check does no storage resolution",
	"refuseOwnerRequiredOff": "is Register's check over core's loaded config; config check never runs a module's Register",
	"refuseStoreRoot":        "guards the reset hook's store root, a destructive-command argument, not an operator layer",
	"refuseUnmarkedStore":    "is Register's check over the opened store's spec (the identity flip's marker); it needs the store and reads no operator layer",
}

// operatorLayersFunc is the single function.
const operatorLayersFunc = "RefuseOperatorLayers"

var refuseName = regexp.MustCompile(`^[rR]efuse`)

// TestRefuseOperatorLayers_IsTheOnlyCallerOfEveryOperatorLayerRefusal pins the
// claim in RefuseOperatorLayers's comment, "every refusal the boot makes over the
// operator layers", by deriving the list from the package's own source rather than
// from a hand-typed list (F7-09 D6 r3 item 1).
//
// It parses every non-test file of this package, collects each function whose
// name begins refuse or Refuse, and for each that is not a named exclusion asks
// two questions: is it called inside RefuseOperatorLayers (so config check runs
// it, and the failure names the one that is missing), and is it called from
// nowhere else in the package (so a boot path cannot call it directly and drift
// from config check). A refusal added later on the boot path, under any refuse*
// name, trips the cell the first time it is written: it is either called from
// ResolveBootPaths and not from RefuseOperatorLayers, or not called there at all.
// It then has to be added to RefuseOperatorLayers or named in
// operatorLayerExclusions with the reason config check does not run it. A
// stale exclusion (a name that no longer exists) fails too.
//
// Mutant: a scratch refusal called from ResolveBootPaths only fails this cell,
// naming it.
func TestRefuseOperatorLayers_IsTheOnlyCallerOfEveryOperatorLayerRefusal(t *testing.T) {
	fset := token.NewFileSet()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	declared := map[string]bool{}
	callers := map[string][]string{} // refuse* name -> the functions that call it
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		af, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range af.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			if refuseName.MatchString(fd.Name.Name) {
				declared[fd.Name.Name] = true
			}
			owner := fd.Name.Name
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				if id, ok := call.Fun.(*ast.Ident); ok && refuseName.MatchString(id.Name) {
					callers[id.Name] = append(callers[id.Name], owner)
				}
				return true
			})
		}
	}
	for name := range operatorLayerExclusions {
		if !declared[name] {
			t.Errorf("operatorLayerExclusions names %s, which no longer exists: remove it", name)
		}
	}
	// The members: the refusals config check must run.
	var members []string
	for name := range declared {
		if _, excluded := operatorLayerExclusions[name]; !excluded && name != operatorLayersFunc {
			members = append(members, name)
		}
	}
	slices.Sort(members)
	if len(members) == 0 {
		t.Fatal("no operator-layer refusal found: the cell reads nothing")
	}
	for _, name := range members {
		inside := false
		for _, c := range callers[name] {
			if c == operatorLayersFunc {
				inside = true
				continue
			}
			t.Errorf("%s is called from %s: a boot refusal over the operator layers is called only through RefuseOperatorLayers, "+
				"so config check runs it too (add it there, or name it in operatorLayerExclusions with the reason config check cannot run it)", name, c)
		}
		if !inside {
			t.Errorf("%s is not called by RefuseOperatorLayers, so config check does not run it: add it there, or name it in operatorLayerExclusions with the reason", name)
		}
	}
	t.Logf("operator-layer refusals pinned: %s", strings.Join(members, ", "))
}
