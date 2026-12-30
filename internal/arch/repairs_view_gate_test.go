// file: internal/arch/repairs_view_gate_test.go
// guid: ce54d748-951f-43b8-9704-3b2556d63bd1

package arch

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"testing"

	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/plugins/maintenance"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

// Ordering promise (F5-18 reach review, B1'): the book task lists are dark, and
// the moment anything outside tests builds them the Repairs kinds' live
// definitions become the rule a run of the kind is read under (a live
// definition decides before any stored snapshot). HEAD refused a reader without
// library.view at the route before the fixer check ran, so the live View must
// carry that gate. This cell is the promise: it fails if a non-test caller of
// bookTaskLists (or of repairs.BooksTaskLists outside the one place that builds
// the lists) exists while the View the real builder produces lacks the gate.

// taskListsFile is where bookTaskLists is declared and where it calls
// repairs.BooksTaskLists, so it is the one file that is not a caller.
const taskListsFile = "internal/books/tasklists.go"

// taskListCallers is the production files outside taskListsFile that name
// bookTaskLists (call it, or take it as a method value or a func value) or
// repairs.BooksTaskLists.
func taskListCallers(files map[string][]byte) (callers, probs []string) {
	fset := token.NewFileSet()
	for p, src := range files {
		if p == taskListsFile || !spells(src, "bookTaskLists", "BooksTaskLists") {
			continue
		}
		f, err := parser.ParseFile(fset, p, src, parser.SkipObjectResolution)
		if err != nil {
			probs = append(probs, p+": unparsable: "+err.Error())
			continue
		}
		found := false
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.Ident:
				if x.Name == "bookTaskLists" {
					found = true
				}
			case *ast.SelectorExpr:
				if q, ok := x.X.(*ast.Ident); ok && q.Name == "repairs" && x.Sel.Name == "BooksTaskLists" {
					found = true
				}
			}
			return true
		})
		if found {
			callers = append(callers, p)
		}
	}
	slices.Sort(callers)
	return callers, probs
}

// distinctiveGate is the scope the probe resolver gives library.view, one no
// other atom resolves to, so a View that holds it holds the gate and nothing
// else could have put it there.
const distinctiveGate rbac.Permission = "gotham:gatekeeper"

// probeScopes resolves library.view to the distinctive gate scope and every
// other atom to one shared scope that is not the gate's.
func probeScopes(atom auth.Permission) ([]rbac.Permission, bool) {
	if atom == auth.PermLibraryView {
		return []rbac.Permission{distinctiveGate}, true
	}
	return []rbac.Permission{"gotham:fixer"}, true
}

// liveRepairsViewsCarryTheGate builds every Repairs kind the way the books
// module does (repairs.Kinds over HEAD's registry, with a resolver) and reports
// the first kind whose live View does not hold the distinctive gate scope.
func liveRepairsViewsCarryTheGate() error {
	fixers := maintenance.New(nil).Repairs().List()
	if len(fixers) == 0 {
		return fmt.Errorf("HEAD's Repairs registry has no fixer to build a kind from")
	}
	defs := repairs.Kinds(fixers, repairs.KindDeps{Scopes: probeScopes})
	for _, d := range defs {
		view := tasks.CommonOf(d).Perms.View
		if !slices.Contains(view.Permissions(), distinctiveGate) {
			return fmt.Errorf("%s: live Perms.View = %s lacks library.view's scope %s", d.Kind(), view, distinctiveGate)
		}
	}
	return nil
}

// orderingPromise is the check over its two inputs: no caller, or a gate that
// holds, passes.
func orderingPromise(callers []string, gate error) error {
	if len(callers) > 0 && gate != nil {
		return fmt.Errorf("the book task lists are built outside tests by %v while the live Repairs View lacks the route gate: %w", callers, gate)
	}
	return nil
}

// TestRepairsView_NoLiveCallerWithoutTheRouteGate pins the promise over the
// real tree.
func TestRepairsView_NoLiveCallerWithoutTheRouteGate(t *testing.T) {
	callers, probs := taskListCallers(productionGoFiles(t))
	if len(probs) > 0 {
		t.Fatalf("unparsable files: %v", probs)
	}
	if err := orderingPromise(callers, liveRepairsViewsCarryTheGate()); err != nil {
		t.Fatal(err)
	}
}

// TestRepairsView_LiveBuilderCarriesTheRouteGate is the gate half on its own,
// asserted whether or not anything calls the lists yet: the first caller must
// find it already true.
func TestRepairsView_LiveBuilderCarriesTheRouteGate(t *testing.T) {
	if err := liveRepairsViewsCarryTheGate(); err != nil {
		t.Fatal(err)
	}
}

// TestRepairsView_OrderingPromiseFailsOnACallerWithoutTheGate: the check itself
// goes red for a caller plus a missing gate, and only then.
func TestRepairsView_OrderingPromiseFailsOnACallerWithoutTheGate(t *testing.T) {
	missing := fmt.Errorf("no gate")
	for name, c := range map[string]struct {
		callers []string
		gate    error
		wantErr bool
	}{
		"dark, gate missing":  {nil, missing, false},
		"dark, gate present":  {nil, nil, false},
		"caller, gate there":  {[]string{"internal/server/x.go"}, nil, false},
		"caller, gate absent": {[]string{"internal/server/x.go"}, missing, true},
	} {
		if err := orderingPromise(c.callers, c.gate); (err != nil) != c.wantErr {
			t.Errorf("%s: err = %v, want error %v", name, err, c.wantErr)
		}
	}
}

// TestTaskListCallers_SeesACallerOfEitherEntryPoint: the scan finds a bare
// bookTaskLists (called or taken as a value) and repairs.BooksTaskLists in
// another file, and ignores the one file that declares and sanctions them.
func TestTaskListCallers_SeesACallerOfEitherEntryPoint(t *testing.T) {
	for name, c := range map[string]struct {
		files map[string][]byte
		want  []string
	}{
		"call":           {map[string][]byte{"internal/books/x.go": []byte("package books\nfunc f() { _, _ = bookTaskLists(taskListInputs{}) }\n")}, []string{"internal/books/x.go"}},
		"func value":     {map[string][]byte{"internal/books/x.go": []byte("package books\nvar g = bookTaskLists\n")}, []string{"internal/books/x.go"}},
		"repairs call":   {map[string][]byte{"internal/server/x.go": []byte("package server\nfunc f() { _, _ = repairs.BooksTaskLists(in) }\n")}, []string{"internal/server/x.go"}},
		"declaring file": {map[string][]byte{taskListsFile: []byte("package books\nfunc bookTaskLists() { _, _ = repairs.BooksTaskLists(in) }\n")}, nil},
		"unrelated":      {map[string][]byte{"internal/server/x.go": []byte("package server\nfunc f() { other.BooksTaskLists() }\n")}, nil},
	} {
		got, probs := taskListCallers(c.files)
		if len(probs) > 0 || !slices.Equal(got, c.want) {
			t.Errorf("%s: callers %v (problems %v), want %v", name, got, probs, c.want)
		}
	}
}
