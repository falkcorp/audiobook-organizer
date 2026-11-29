// file: core/archtest/releaseholds_native.go
// version: 0.1.0
// guid: 5c7e1a93-d204-4b68-9f3a-86e0b2c1d475
// last-edited: 2026-11-28

package archtest

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"sort"
	"strings"
)

// providerhttpDir is the one directory (slash path under the module root) whose
// files may name the native release-holds body.
const providerhttpDir = "integrations/providerhttp/"

// NativeReleaseHoldsReachable returns one line per place a non-test Go file of
// the module rooted at root, outside core/integrations/providerhttp, makes
// providerhttp's NATIVE release-holds body (Registry.ReleaseHolds) reachable:
//
//   - a selector named ReleaseHolds (a call or a method value), and
//   - a use of ReleaseHoldsTask that is not the kernel's one interim shape,
//     ReleaseHoldsTask(b) with b bound by `if b := <x>.Interim.Holds; ...`.
//     *providerhttp.Registry satisfies InterimHolds, so a Registry handed to
//     ReleaseHoldsTask (directly, or as the interim backend) is the native body;
//     the check pins the one argument that is the app's own backend.
//
// The shape is syntactic (no type check), so it is conservative: a selector
// named ReleaseHolds on any receiver is reported. It exists for one promise:
// the native body refuses a named provider until F7-09 (a) writes the instance-Ref
// filter, and the day the body is wired this reports it
// (TestNativeReleaseHolds_PromiseF7_09). It returns an error when no file was
// scanned, which would make the check pass without looking.
func NativeReleaseHoldsReachable(root string) ([]string, error) {
	files, err := moduleSourceFiles(root, nil)
	if err != nil {
		return nil, err
	}
	var out []string
	scanned := 0
	for _, f := range files {
		rel, err := filepath.Rel(root, f)
		if err != nil {
			return nil, err
		}
		rel = filepath.ToSlash(rel)
		if strings.HasPrefix(rel, providerhttpDir) {
			continue
		}
		scanned++
		hits, err := releaseHoldsRefs(f, nil)
		if err != nil {
			return nil, err
		}
		for _, h := range hits {
			out = append(out, rel+":"+h)
		}
	}
	if scanned == 0 {
		return nil, fmt.Errorf("archtest: no non-test Go file outside %s under %s; the check would be vacuous", providerhttpDir, root)
	}
	sort.Strings(out)
	return out, nil
}

// releaseHoldsRefs parses one file (src when non-nil) and returns "line: what"
// for each reference NativeReleaseHoldsReachable reports.
func releaseHoldsRefs(path string, src any) ([]string, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, src, parser.SkipObjectResolution)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	var out []string
	report := func(pos token.Pos, what string) {
		out = append(out, fmt.Sprintf("%d: %s", fset.Position(pos).Line, what))
	}
	okCall := map[*ast.CallExpr]bool{} // ReleaseHoldsTask calls of the interim shape
	skip := map[ast.Node]bool{}        // the callee of an okCall, not a second finding
	var stack []ast.Node
	ast.Inspect(f, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		stack = append(stack, n)
		switch n := n.(type) {
		case *ast.FuncDecl:
			// A declaration of a method named ReleaseHolds is not a reference.
			skip[n.Name] = true
		case *ast.CallExpr:
			if isReleaseHoldsTask(n.Fun) {
				if interimShaped(n, stack) {
					okCall[n] = true
					skip[n.Fun] = true
					if sel, ok := n.Fun.(*ast.SelectorExpr); ok {
						skip[sel.Sel] = true
					}
				}
			}
		case *ast.SelectorExpr:
			if n.Sel.Name == "ReleaseHolds" {
				report(n.Sel.Pos(), "selects ReleaseHolds")
			}
			if n.Sel.Name == "ReleaseHoldsTask" && !skip[n] {
				report(n.Sel.Pos(), "uses ReleaseHoldsTask other than ReleaseHoldsTask(b) with b := <x>.Interim.Holds")
			}
		case *ast.Ident:
			if n.Name == "ReleaseHoldsTask" && !skip[n] && !isSelectorSel(stack) {
				report(n.Pos(), "uses ReleaseHoldsTask other than ReleaseHoldsTask(b) with b := <x>.Interim.Holds")
			}
		}
		return true
	})
	return out, nil
}

func isReleaseHoldsTask(fun ast.Expr) bool {
	switch f := fun.(type) {
	case *ast.SelectorExpr:
		return f.Sel.Name == "ReleaseHoldsTask"
	case *ast.Ident:
		return f.Name == "ReleaseHoldsTask"
	}
	return false
}

// isSelectorSel reports whether the identifier at the top of stack is the Sel of
// its parent selector (reported through the selector, not on its own).
func isSelectorSel(stack []ast.Node) bool {
	if len(stack) < 2 {
		return false
	}
	sel, ok := stack[len(stack)-2].(*ast.SelectorExpr)
	return ok && sel.Sel == stack[len(stack)-1]
}

// interimShaped reports whether call is ReleaseHoldsTask(b) with exactly one
// identifier argument b bound by an enclosing `if b := <x>.Interim.Holds; ...`.
func interimShaped(call *ast.CallExpr, stack []ast.Node) bool {
	if len(call.Args) != 1 {
		return false
	}
	arg, ok := call.Args[0].(*ast.Ident)
	if !ok {
		return false
	}
	for _, s := range slices.Backward(stack) {
		ifs, ok := s.(*ast.IfStmt)
		if !ok {
			continue
		}
		as, ok := ifs.Init.(*ast.AssignStmt)
		if !ok || as.Tok != token.DEFINE || len(as.Lhs) != 1 || len(as.Rhs) != 1 {
			continue
		}
		lhs, ok := as.Lhs[0].(*ast.Ident)
		if !ok || lhs.Name != arg.Name {
			continue
		}
		holds, ok := as.Rhs[0].(*ast.SelectorExpr)
		if !ok || holds.Sel.Name != "Holds" {
			continue
		}
		interim, ok := holds.X.(*ast.SelectorExpr)
		return ok && interim.Sel.Name == "Interim"
	}
	return false
}
