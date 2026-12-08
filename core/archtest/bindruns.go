// file: core/archtest/bindruns.go
// version: 0.1.0
// guid: 6d2f8b14-3a95-4e07-8c61-b09e4d7a1c52
// last-edited: 2026-11-28

package archtest

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"sort"
)

// BindRunsCallers returns one line per call of a BindRuns method in a non-test Go
// file of the module rooted at root whose argument is not the outbox handle the
// executor mints (executor.OutboxRuns): either that call itself, or an identifier
// the same file assigns from one. Ordering promise #27: the relay's nudge
// (Runs.Start) carries its own origin only through that handle, and a raw executor
// bound instead starts the relay as a system actor with no origin, which the start
// rule refuses ("system actor with no origin"), so the relay would never start.
//
// The check is syntactic. It reports a selector call named BindRuns on any
// receiver; it returns an error when no file was scanned, which would make it pass
// without looking. A module with no BindRuns caller passes (core's kernel binds
// none until the events flip).
func BindRunsCallers(root string) ([]string, error) {
	files, err := moduleSourceFiles(root, nil)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, f := range files {
		rel, err := filepath.Rel(root, f)
		if err != nil {
			return nil, err
		}
		hits, err := bindRunsRefs(f, nil)
		if err != nil {
			return nil, err
		}
		for _, h := range hits {
			out = append(out, filepath.ToSlash(rel)+":"+h)
		}
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("archtest: no non-test Go file under %s; the BindRuns check would be vacuous", root)
	}
	sort.Strings(out)
	return out, nil
}

// bindRunsRefs parses one file (src when non-nil) and returns "line: what" for
// each BindRuns call whose argument is not an executor.OutboxRuns handle.
func bindRunsRefs(path string, src any) ([]string, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, src, parser.SkipObjectResolution)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	minted := map[string]bool{} // identifiers this file assigns from an OutboxRuns call
	isMint := func(e ast.Expr) bool {
		c, ok := e.(*ast.CallExpr)
		if !ok {
			return false
		}
		switch fn := c.Fun.(type) {
		case *ast.SelectorExpr:
			return fn.Sel.Name == "OutboxRuns"
		case *ast.Ident:
			return fn.Name == "OutboxRuns"
		}
		return false
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch v := n.(type) {
		case *ast.AssignStmt:
			if len(v.Rhs) == 1 && isMint(v.Rhs[0]) {
				if id, ok := v.Lhs[0].(*ast.Ident); ok {
					minted[id.Name] = true
				}
			}
		case *ast.ValueSpec:
			if len(v.Values) == 1 && isMint(v.Values[0]) && len(v.Names) > 0 {
				minted[v.Names[0].Name] = true
			}
		}
		return true
	})
	var out []string
	ast.Inspect(f, func(n ast.Node) bool {
		c, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := c.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "BindRuns" {
			return true
		}
		line := fset.Position(c.Pos()).Line
		switch {
		case len(c.Args) != 1:
			out = append(out, fmt.Sprintf("%d: BindRuns with %d arguments", line, len(c.Args)))
		case isMint(c.Args[0]):
		default:
			if id, ok := c.Args[0].(*ast.Ident); ok && minted[id.Name] {
				break
			}
			out = append(out, fmt.Sprintf("%d: BindRuns argument is not executor.OutboxRuns(...)", line))
		}
		return true
	})
	return out, nil
}
