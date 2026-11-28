// file: core/internal/executor/mount_5077_test.go
// version: 1.0.0
// guid: 45d3b83f-832b-4cec-9c6e-cf6892ca5375
// last-edited: 2026-11-28

package executor

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The mount condition (F5-18 reach review, S2): core's task routes (taskhttp)
// may be mounted only after #5077 removes mayCancel's own-run arm, because until
// then cancel and discard of an imported run are wider than HEAD for the run's
// own actor (widerUntil5077 lists the cells). The routes are built at P7 and
// held in kernelTasks.server, which nothing outside tests reads yet. The day a
// non-test file in core/kernel reads that field (to mount its Handler or its
// Routes) is the day the routes are live, and from then widerUntil5077 must
// answer false for every cell, which means it is deleted along with the arm.

// mountReaders is the non-test files of the kernel package (directory dir) that
// READ a field named server: any selector .server that is not the target of an
// assignment (the P7 build assigns it, which does not mount anything).
func mountReaders(files map[string][]byte) (readers, probs []string) {
	fset := token.NewFileSet()
	for p, src := range files {
		f, err := parser.ParseFile(fset, p, src, parser.SkipObjectResolution)
		if err != nil {
			probs = append(probs, p+": unparsable: "+err.Error())
			continue
		}
		assigned := map[*ast.SelectorExpr]bool{}
		ast.Inspect(f, func(n ast.Node) bool {
			if as, ok := n.(*ast.AssignStmt); ok {
				for _, l := range as.Lhs {
					if sel, ok := l.(*ast.SelectorExpr); ok {
						assigned[sel] = true
					}
				}
			}
			return true
		})
		found := false
		ast.Inspect(f, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == "server" && !assigned[sel] {
				found = true
			}
			return true
		})
		if found {
			readers = append(readers, filepath.Base(p))
		}
	}
	slices.Sort(readers)
	return readers, probs
}

// anyCellWiderUntil5077 reports whether widerUntil5077 holds for some cell of
// the parity table's whole domain.
func anyCellWiderUntil5077() bool {
	for _, op := range []parityOp{opCancel, opDiscard, opView} {
		for _, ownRun := range []bool{false, true} {
			for _, viewer := range []bool{false, true} {
				if widerUntil5077(op, ownRun, viewer) {
					return true
				}
			}
		}
	}
	return false
}

// mountCondition is the rule over its two inputs.
func mountCondition(readers []string, wider bool) error {
	if len(readers) > 0 && wider {
		return fmt.Errorf("the task routes are mounted (core/kernel %v read kernelTasks.server) while widerUntil5077 still lists cells where core is wider than HEAD: #5077 removes mayCancel's own-run arm first, then widerUntil5077 is deleted, then the mount", readers)
	}
	return nil
}

// TestMountWaitsFor5077 pins the condition over the real kernel package.
func TestMountWaitsFor5077(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(wd, "..", "..", "kernel")
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{}
	for _, e := range ents {
		n := e.Name()
		if e.IsDir() || !strings.HasSuffix(n, ".go") || strings.HasSuffix(n, "_test.go") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, n))
		if err != nil {
			t.Fatal(err)
		}
		files[n] = b
	}
	if _, ok := files["tasks.go"]; !ok {
		t.Fatalf("scanned %d kernel files and none is tasks.go: the scan would pass without looking", len(files))
	}
	readers, probs := mountReaders(files)
	if len(probs) > 0 {
		t.Fatalf("unparsable files: %v", probs)
	}
	if err := mountCondition(readers, anyCellWiderUntil5077()); err != nil {
		t.Fatal(err)
	}
}

// TestMountCondition_FailsWhileWider: the rule goes red for a mounted route set
// with a wider cell, and only then.
func TestMountCondition_FailsWhileWider(t *testing.T) {
	for name, c := range map[string]struct {
		readers []string
		wider   bool
		wantErr bool
	}{
		"dark, still wider":  {nil, true, false},
		"dark, not wider":    {nil, false, false},
		"mounted, not wider": {[]string{"http.go"}, false, false},
		"mounted, wider":     {[]string{"http.go"}, true, true},
	} {
		if err := mountCondition(c.readers, c.wider); (err != nil) != c.wantErr {
			t.Errorf("%s: err = %v, want error %v", name, err, c.wantErr)
		}
	}
}

// TestMountReaders_SeesAReadNotTheAssignment: the P7 assignment is not a mount,
// a read of the field is, and so is a method call on it.
func TestMountReaders_SeesAReadNotTheAssignment(t *testing.T) {
	for name, c := range map[string]struct {
		src  string
		want []string
	}{
		"the P7 assignment": {"package k\nfunc f() { kt.defs, kt.server, kt.ops = a, b, c }\n", nil},
		"a handler read":    {"package k\nfunc f() { m.Handle(kt.server.Handler()) }\n", []string{"x.go"}},
		"a value":           {"package k\nfunc f() { s := k.tasks.server; _ = s }\n", []string{"x.go"}},
		"a nil check":       {"package k\nfunc f() bool { return kt.server != nil }\n", []string{"x.go"}},
		"unrelated":         {"package k\nfunc f() { _ = srv.Handler() }\n", nil},
	} {
		got, probs := mountReaders(map[string][]byte{"x.go": []byte(c.src)})
		if len(probs) > 0 || !slices.Equal(got, c.want) {
			t.Errorf("%s: readers %v (problems %v), want %v", name, got, probs, c.want)
		}
	}
}
