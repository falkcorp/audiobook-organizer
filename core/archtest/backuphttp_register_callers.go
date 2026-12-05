// file: core/archtest/backuphttp_register_callers.go
// version: 1.0.0
// guid: f9c81fe8-8d7b-494c-9cba-664208d7ed3a
// last-edited: 2026-11-29

package archtest

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// The names of the mount obligation: backuphttp.Register mounts the backup
// routes, and the Deps it takes decide whether the routes that apply an archive
// (import, restore, revert) are refused while no owner is set.
const (
	backuphttpRegister = "Register"
	backuphttpDeps     = "Deps"
	backuphttpOwnerSet = "OwnerSet"
	backuphttpAllow    = "AllowApplyBeforeOwner"
)

// BackuphttpRegisterCallers fails t when a non-test file outside
// core/internal/backuphttp mounts the backup routes without deciding what
// happens to an archive applied before an owner exists. The routes that apply
// an archive refuse every caller while Deps.OwnerSet reports no owner, and a nil
// OwnerSet refuses for ever; a mount that sets neither OwnerSet nor
// AllowApplyBeforeOwner would therefore lock the apply routes without anyone
// having chosen it, and one that chose the opt-out for the wrong reason would
// open them (05-backup §5B.3.8, F4-08). The rule is syntactic and strict, so it
// holds without type information:
//
//   - a Deps literal outside backuphttp must be keyed and set OwnerSet to
//     something other than nil, or AllowApplyBeforeOwner to the literal true;
//   - backuphttp.Register may only be called, with a Deps literal as its second
//     argument;
//   - Deps may be used only as the type of such a literal (no variable, field,
//     parameter or conversion of the type, which the check could not follow).
//
// A mount that builds its Deps elsewhere has to inline the literal, or change
// this guard on purpose. Test files are exempt. Today nothing mounts the
// package, so the guard passes with nothing to check; the fixture tests in
// TestArchtest_BackuphttpRegisterCallers are the evidence that it looks. It
// loads core, the module above the working directory, over the whole tag-set
// union.
func BackuphttpRegisterCallers(t testing.TB) {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("BackuphttpRegisterCallers: %v", err)
	}
	root, err := ModuleRoot(wd)
	if err != nil {
		t.Fatalf("BackuphttpRegisterCallers: %v", err)
	}
	findings, err := BackuphttpRegisterCallerFindings(root)
	if err != nil {
		t.Fatalf("BackuphttpRegisterCallers: %v", err)
	}
	if len(findings) > 0 {
		t.Errorf("%d mount(s) of %s.%s that leave the apply-before-owner decision open (pass the kernel's owner reader as Deps.OwnerSet, or set AllowApplyBeforeOwner: true on purpose):\n  %s",
			len(findings), backuphttpPath, backuphttpRegister, strings.Join(findings, "\n  "))
	}
}

// BackuphttpRegisterCallerFindings loads the core module at dir over TagSets()
// and returns one line per mount BackuphttpRegisterCallers reports, sorted. It
// returns an error when the load fails, when backuphttp is not among the loaded
// packages, or when no non-test file was scanned: each would make the guard
// pass without looking.
func BackuphttpRegisterCallerFindings(dir string) ([]string, error) {
	pkgs, err := Load(LoadOptions{Dir: dir, TagSets: TagSets()})
	if err != nil {
		return nil, err
	}
	if _, ok := pkgs[backuphttpPath]; !ok {
		return nil, fmt.Errorf("archtest: %s is not among the %d loaded packages; the guard would be vacuous", backuphttpPath, len(pkgs))
	}
	var out []string
	scanned := 0
	for _, p := range pkgs {
		if p.ImportPath == backuphttpPath {
			continue
		}
		for _, f := range p.GoFiles {
			scanned++
			found, err := backuphttpMountRefs(f)
			if err != nil {
				return nil, err
			}
			out = append(out, found...)
		}
	}
	if scanned == 0 {
		return nil, fmt.Errorf("archtest: no non-test Go file outside backuphttp under %s; the guard would be vacuous", dir)
	}
	sort.Strings(out)
	return uniq(out), nil
}

// backuphttpMountRefs parses one file and reports its uses of backuphttp.Register
// and backuphttp.Deps that the rule above does not allow, through any import
// form, and a //go:linkname naming either.
func backuphttpMountRefs(file string) ([]string, error) {
	fset := token.NewFileSet()
	af, err := parser.ParseFile(fset, file, nil, parser.SkipObjectResolution|parser.ParseComments)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %v", file, err)
	}
	names := map[string]bool{}
	dot := false
	for _, imp := range af.Imports {
		if p, err := strconv.Unquote(imp.Path.Value); err != nil || p != backuphttpPath {
			continue
		}
		switch {
		case imp.Name == nil:
			names["backuphttp"] = true
		case imp.Name.Name == ".":
			dot = true
		case imp.Name.Name != "_":
			names[imp.Name.Name] = true
		}
	}
	var out []string
	report := func(pos token.Pos, why string) {
		out = append(out, fmt.Sprintf("%s: %s", fset.Position(pos), why))
	}
	if len(names) > 0 || dot {
		// ref reports whether e names backuphttp's name (a selector through an
		// import, or a bare identifier under a dot import).
		ref := func(e ast.Expr, name string) bool {
			switch e := e.(type) {
			case *ast.SelectorExpr:
				x, ok := e.X.(*ast.Ident)
				return ok && names[x.Name] && e.Sel.Name == name
			case *ast.Ident:
				return dot && e.Name == name
			}
			return false
		}
		handled := map[ast.Expr]bool{} // the Deps type of a checked literal, the Fun of a checked call
		sels := map[*ast.Ident]bool{}  // identifiers that are a selector's field, never a dot-imported name
		isDepsLit := func(e ast.Expr) (*ast.CompositeLit, bool) {
			for {
				p, ok := e.(*ast.ParenExpr)
				if !ok {
					break
				}
				e = p.X
			}
			cl, ok := e.(*ast.CompositeLit)
			if !ok || cl.Type == nil || !ref(cl.Type, backuphttpDeps) {
				return nil, false
			}
			return cl, true
		}
		ast.Inspect(af, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.SelectorExpr:
				sels[n.Sel] = true
			case *ast.CompositeLit:
				if n.Type != nil && ref(n.Type, backuphttpDeps) {
					handled[n.Type] = true
					if why := backuphttpDepsLitProblem(n); why != "" {
						report(n.Pos(), why)
					}
				}
			case *ast.CallExpr:
				if ref(n.Fun, backuphttpRegister) {
					handled[n.Fun] = true
					if len(n.Args) != 2 {
						report(n.Pos(), "backuphttp.Register called with a different argument list than (group, Deps)")
					} else if _, ok := isDepsLit(n.Args[1]); !ok {
						report(n.Pos(), "backuphttp.Register is not given a backuphttp.Deps literal, so the owner decision cannot be checked; inline the literal")
					}
				}
			}
			return true
		})
		ast.Inspect(af, func(n ast.Node) bool {
			e, ok := n.(ast.Expr)
			if !ok || handled[e] {
				return true
			}
			for _, name := range []string{backuphttpRegister, backuphttpDeps} {
				if id, isID := e.(*ast.Ident); isID && sels[id] {
					continue
				}
				if ref(e, name) {
					report(e.Pos(), "backuphttp."+name+" is used other than as a called Register or the type of a Deps literal, which the guard cannot follow")
				}
			}
			return true
		})
	}
	for _, cg := range af.Comments {
		for _, c := range cg.List {
			rest, ok := strings.CutPrefix(c.Text, "//go:linkname ")
			if !ok {
				continue
			}
			for field := range strings.FieldsSeq(rest) {
				if field == backuphttpPath+"."+backuphttpRegister || field == backuphttpPath+"."+backuphttpDeps {
					report(c.Pos(), "//go:linkname naming "+field)
					break
				}
			}
		}
	}
	return out, nil
}

// backuphttpDepsLitProblem returns why a backuphttp.Deps literal leaves the
// apply-before-owner decision open, or "" when it makes it: OwnerSet set to
// something other than nil, or AllowApplyBeforeOwner set to the literal true.
func backuphttpDepsLitProblem(cl *ast.CompositeLit) string {
	for _, el := range cl.Elts {
		kv, ok := el.(*ast.KeyValueExpr)
		if !ok {
			return "a backuphttp.Deps literal with positional fields; key them so OwnerSet is visible"
		}
		key, ok := kv.Key.(*ast.Ident)
		if !ok {
			continue
		}
		val, isIdent := kv.Value.(*ast.Ident)
		switch key.Name {
		case backuphttpOwnerSet:
			if !(isIdent && val.Name == "nil") {
				return ""
			}
		case backuphttpAllow:
			if isIdent && val.Name == "true" {
				return ""
			}
		}
	}
	return "a backuphttp.Deps literal sets neither OwnerSet (non-nil) nor AllowApplyBeforeOwner: true, so the apply routes would be refused for ever, or opened by an omission"
}
