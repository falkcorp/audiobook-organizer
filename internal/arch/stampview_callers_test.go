// file: internal/arch/stampview_callers_test.go
// version: 1.0.0
// guid: 2e6a9c14-b7d3-4f81-9a05-c18e4d7b3f60
// last-edited: 2026-11-28

package arch

import (
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"path"
	"slices"
	"strings"
	"testing"
)

// The View snapshot an import stamps decides who may read every run of a kind,
// so the kernel scopes each manifest's tasks importer to that module and
// refuses a stamp of another module's kind (lateTasks.StampView, F5-18 reach
// N1). That only holds if every caller outside core is accounted for: the
// owner check is proven for the importer M4 is handed, and for the kinds M4
// stamps. A second caller of StampView would stamp kinds nothing here has
// checked. The set is closed: books' M4 (internal/books/cutover/m4) is the only
// package outside core/ that names StampView in non-test code. A new caller
// is a change to who may read runs and needs its own ownership cell, then an
// entry here.
var stampViewCallerPackages = []string{"internal/books/cutover/m4"}

// RenameKind is the same kind of reach: a rename moves a kind's definition
// snapshot, and its View rule, onto the new name, so lateTasks.RenameKind admits
// only a rename between the calling module's own kinds (F5-18 reach S1). No
// package outside core/ names it in non-test code today, and the set is closed
// the same way: a first caller needs its own ownership cell and then an entry
// here.
var renameKindCallerPackages = []string(nil)

// A call is not the only way to reach a method: `f := x.StampView` and
// `defer x.RenameKind(...)` name it without a CallExpr of their own, so both
// scans look at every selector with the method's name, a call or a method value,
// and not only at call expressions.

// stampViewCallers is the set of package directories (slash-separated, relative
// to the repository root) outside core/ whose non-test files name a method
// called StampView (a call or a method value), whatever the receiver.
func stampViewCallers(files map[string][]byte) (map[string]bool, []string) {
	return methodUsers(files, "StampView")
}

// renameKindCallers is stampViewCallers for RenameKind.
func renameKindCallers(files map[string][]byte) (map[string]bool, []string) {
	return methodUsers(files, "RenameKind")
}

// methodUsers is the set of package directories outside core/ whose non-test
// files select a method named name.
func methodUsers(files map[string][]byte, name string) (map[string]bool, []string) {
	var probs []string
	out := map[string]bool{}
	fset := token.NewFileSet()
	for p, src := range files {
		if strings.HasPrefix(p, "core/") {
			continue
		}
		f, err := parser.ParseFile(fset, p, src, parser.SkipObjectResolution)
		if err != nil {
			probs = append(probs, p+": unparsable: "+err.Error())
			continue
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == name {
				out[path.Dir(p)] = true
			}
			return true
		})
	}
	return out, probs
}

// TestStampView_CallersOutsideCoreAreExactlyM4 pins the set over the real tree.
func TestStampView_CallersOutsideCoreAreExactlyM4(t *testing.T) {
	got, probs := stampViewCallers(productionGoFiles(t))
	if len(probs) > 0 {
		t.Fatalf("unparsable files: %v", probs)
	}
	have := slices.Sorted(maps.Keys(got))
	if !slices.Equal(have, stampViewCallerPackages) {
		t.Fatalf("non-test callers of StampView outside core/ are %v, want exactly %v: a new caller stamps kinds no ownership cell has checked (see the comment on stampViewCallerPackages)", have, stampViewCallerPackages)
	}
}

// TestRenameKind_CallersOutsideCoreAreNone pins the RenameKind set over the real
// tree.
func TestRenameKind_CallersOutsideCoreAreNone(t *testing.T) {
	got, probs := renameKindCallers(productionGoFiles(t))
	if len(probs) > 0 {
		t.Fatalf("unparsable files: %v", probs)
	}
	have := slices.Sorted(maps.Keys(got))
	if !slices.Equal(have, renameKindCallerPackages) {
		t.Fatalf("non-test users of RenameKind outside core/ are %v, want exactly %v: a new caller renames kinds no ownership cell has checked (see the comment on renameKindCallerPackages)", have, renameKindCallerPackages)
	}
}

// TestRenameKindCallers_SeesACallAndAMethodValue: the scans find a call, a
// method value and a deferred call, ignore core/ and a declaration, and the
// StampView scan sees a method value too.
func TestRenameKindCallers_SeesACallAndAMethodValue(t *testing.T) {
	src := func(body string) map[string][]byte {
		return map[string][]byte{"internal/scratch/x.go": []byte("package scratch\n" + body + "\n")}
	}
	for name, c := range map[string]struct {
		scan  func(map[string][]byte) (map[string]bool, []string)
		files map[string][]byte
		want  []string
	}{
		"rename call":         {renameKindCallers, src("func f(i interface{ RenameKind() }) { i.RenameKind() }"), []string{"internal/scratch"}},
		"rename method value": {renameKindCallers, src("func f(i interface{ RenameKind() }) { g := i.RenameKind; g() }"), []string{"internal/scratch"}},
		"rename deferred":     {renameKindCallers, src("func f(i interface{ RenameKind() }) { defer i.RenameKind() }"), []string{"internal/scratch"}},
		"rename in core":      {renameKindCallers, map[string][]byte{"core/kernel/x.go": []byte("package k\nfunc f(i interface{ RenameKind() }) { i.RenameKind() }\n")}, nil},
		"rename declaration":  {renameKindCallers, src("type T struct{}\nfunc (T) RenameKind() {}"), nil},
		"stamp method value":  {stampViewCallers, src("func f(i interface{ StampView() }) { g := i.StampView; g() }"), []string{"internal/scratch"}},
		"stamp via a field":   {stampViewCallers, src("var h = struct{ f func() }{f: s.Tasks.StampView}"), []string{"internal/scratch"}},
	} {
		t.Run(name, func(t *testing.T) {
			got, probs := c.scan(c.files)
			if len(probs) > 0 {
				t.Fatal(probs)
			}
			if have := slices.Sorted(maps.Keys(got)); !slices.Equal(have, c.want) {
				t.Errorf("users %v, want %v", have, c.want)
			}
		})
	}
}

// TestStampViewCallers_SeesAnotherPackageCalling: the scan itself finds a call
// added in a non-test file of another package, whatever its receiver, and ignores
// core/, test files' absence, and a declaration of a StampView method.
func TestStampViewCallers_SeesAnotherPackageCalling(t *testing.T) {
	m4 := []byte("package m4\nfunc f(s interface{ StampView() }) { s.StampView() }\n")
	for name, c := range map[string]struct {
		files map[string][]byte
		want  []string
	}{
		"only m4":                    {map[string][]byte{"internal/books/cutover/m4/viewstamp.go": m4}, []string{"internal/books/cutover/m4"}},
		"another package calls too":  {map[string][]byte{"internal/books/cutover/m4/viewstamp.go": m4, "internal/scratch/x.go": []byte("package scratch\nfunc f(v interface{ StampView() }) { v.StampView() }\n")}, []string{"internal/books/cutover/m4", "internal/scratch"}},
		"core is not this set":       {map[string][]byte{"core/kernel/x.go": m4}, nil},
		"a declaration is no caller": {map[string][]byte{"internal/scratch/x.go": []byte("package scratch\ntype T struct{}\nfunc (T) StampView() {}\n")}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			got, probs := stampViewCallers(c.files)
			if len(probs) > 0 {
				t.Fatal(probs)
			}
			if have := slices.Sorted(maps.Keys(got)); !slices.Equal(have, c.want) {
				t.Errorf("callers %v, want %v", have, c.want)
			}
		})
	}
}
