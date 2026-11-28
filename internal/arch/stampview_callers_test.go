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
// package outside core/ that calls StampView in non-test code. A new caller
// is a change to who may read runs and needs its own ownership cell, then an
// entry here.
var stampViewCallerPackages = []string{"internal/books/cutover/m4"}

// stampViewCallers is the set of package directories (slash-separated, relative
// to the repository root) outside core/ whose non-test files call a method
// named StampView, whatever the receiver.
func stampViewCallers(files map[string][]byte) (map[string]bool, []string) {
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
			if call, ok := n.(*ast.CallExpr); ok {
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "StampView" {
					out[path.Dir(p)] = true
				}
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
