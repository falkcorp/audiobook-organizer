// file: internal/arch/head_jobs_ratchet_test.go
// guid: e5663269-2252-4e01-b4a3-da18caf5ae5f

package arch

import (
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"golang.org/x/sync/errgroup"
)

// These ratchets hold the surface of HEAD's job system still while it is taken
// apart (docs/plans/2026-12-retire-head-job-system.md, section 8). Each list
// under testdata/headjobs may only shrink: a file that is not listed fails when
// it starts importing one of the packages or calling EnqueueOp, and a listed
// file that stopped fails too, so the PR that frees a file also drops its line.
// Drop lines with
//
//	go test ./internal/arch -run 'TestHeadJobs' -update-headjobs
//
// The flag only removes lines and lowers counts. A new importer is refused with
// or without it: use core's tasks package, or a books package, instead. A file
// that moves has its line moved by hand.
var updateHeadJobs = flag.Bool("update-headjobs", false, "shrink testdata/headjobs to what the tree still uses")

const headJobsDir = "testdata/headjobs"

// headJobsPackages are the packages the plan deletes or empties, and the list
// each one's importers (tests included) are held in. pkg/ops has two lists,
// split by headJobsUse.
var headJobsPackages = map[string]string{
	"internal/operations/registry":  "registry.txt",
	"internal/operations/opswriter": "opswriter.txt",
	"internal/opsmetrics":           "opsmetrics.txt",
	"internal/scheduler":            "scheduler.txt",
	"internal/walkresume":           "walkresume.txt",
	"pkg/plugin/sdk":                "sdk.txt",
	"pkg/ops":                       "ops_sdk.txt",
}

const (
	// opsVocabularyList holds the files that take only the resource names from
	// pkg/ops: they move to a books package by codemod (PR 8). ops_sdk.txt holds
	// the files that use the v3 authoring SDK, which is deleted (PR 11).
	opsVocabularyList = "ops_resources.txt"
	enqueueOpList     = "enqueue_op.txt"
)

// headJobsUse is what one file takes from HEAD's job system.
type headJobsUse struct {
	lists     []string // the importer lists it belongs in
	enqueueOp int      // selections of a method or field named EnqueueOp
}

// headJobsUseOf reads one file. The count is by name, not by type: nothing else
// in the module is called EnqueueOp, and the name also catches the interfaces
// that wrap the registry, a method value, and a file behind any build tag, which
// a typed load of one tag set would miss.
func headJobsUseOf(name string, src []byte) (headJobsUse, error) {
	var u headJobsUse
	f, err := parser.ParseFile(token.NewFileSet(), name, src, parser.SkipObjectResolution)
	if err != nil {
		return u, err
	}
	dir := path.Dir(name)
	for _, imp := range f.Imports {
		p, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			return u, err
		}
		pkg, ok := rel(p)
		if !ok || pkg == dir {
			continue // an external test package importing its own package
		}
		list, ok := headJobsPackages[pkg]
		if !ok {
			continue
		}
		if pkg == "pkg/ops" && onlyOpsResources(f, imp) {
			list = opsVocabularyList
		}
		u.lists = append(u.lists, list)
	}
	ast.Inspect(f, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == "EnqueueOp" {
			u.enqueueOp++
		}
		return true
	})
	return u, nil
}

// onlyOpsResources reports whether every name f takes through imp is the
// Resource type or one of its Res constants. A dot or blank import is not.
func onlyOpsResources(f *ast.File, imp *ast.ImportSpec) bool {
	alias := "ops"
	if imp.Name != nil {
		alias = imp.Name.Name
	}
	if alias == "." || alias == "_" {
		return false
	}
	only := true
	ast.Inspect(f, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if id, ok := sel.X.(*ast.Ident); ok && id.Name == alias && !isOpsResourceName(sel.Sel.Name) {
			only = false
		}
		return only
	})
	return only
}

func isOpsResourceName(name string) bool {
	rest, ok := strings.CutPrefix(name, "Res")
	return name == "Resource" || (ok && rest != "" && rest[0] >= 'A' && rest[0] <= 'Z')
}

// headJobsTree is every .go file of the root module with something to list, by
// slash path. The core module cannot import any of these packages.
var headJobsTree = sync.OnceValues(func() (map[string]headJobsUse, error) {
	root := filepath.Join("..", "..")
	var files []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if p != root && (strings.HasPrefix(name, ".") || name == "node_modules" || name == "testdata") {
				return filepath.SkipDir
			}
			if p != root {
				if _, err := os.Stat(filepath.Join(p, "go.mod")); err == nil {
					return filepath.SkipDir
				}
			}
			return nil
		}
		if strings.HasSuffix(p, ".go") {
			files = append(files, p)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	uses := make([]headJobsUse, len(files))
	var g errgroup.Group
	g.SetLimit(runtime.NumCPU())
	for i, p := range files {
		g.Go(func() error {
			src, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			name, err := filepath.Rel(root, p)
			if err != nil {
				return err
			}
			files[i] = filepath.ToSlash(name)
			uses[i], err = headJobsUseOf(files[i], src)
			return err
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	out := map[string]headJobsUse{}
	for i, u := range uses {
		if len(u.lists) > 0 || u.enqueueOp > 0 {
			out[files[i]] = u
		}
	}
	return out, nil
})

// readHeadJobsList reads "path" or "path count" lines; # starts a comment. A
// missing file is an empty list: the last importer is gone.
func readHeadJobsList(t *testing.T, name string) map[string]int {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(headJobsDir, name))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]int{}
	for line := range strings.Lines(string(b)) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		file, count, counted := strings.Cut(line, " ")
		n := 1
		if counted {
			if n, err = strconv.Atoi(count); err != nil {
				t.Fatalf("%s: line %q: %v", name, line, err)
			}
		}
		if _, dup := out[file]; dup {
			t.Fatalf("%s lists %s twice", name, file)
		}
		out[file] = n
	}
	return out
}

func writeHeadJobsList(t *testing.T, name string, list map[string]int, counted bool) {
	t.Helper()
	p := filepath.Join(headJobsDir, name)
	old, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for line := range strings.Lines(string(old)) {
		if !strings.HasPrefix(line, "#") {
			break
		}
		b.WriteString(line)
	}
	for _, f := range slices.Sorted(maps.Keys(list)) {
		if counted {
			fmt.Fprintf(&b, "%s %d\n", f, list[f])
		} else {
			fmt.Fprintf(&b, "%s\n", f)
		}
	}
	if err := os.WriteFile(p, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

// headJobsDrift compares a list with the tree: grown is what the tree has beyond
// it (never accepted), stale what the list has beyond the tree.
func headJobsDrift(listed, found map[string]int) (grown, stale []string) {
	for _, f := range slices.Sorted(maps.Keys(found)) {
		if found[f] > listed[f] {
			grown = append(grown, fmt.Sprintf("%s (%d, listed %d)", f, found[f], listed[f]))
		}
	}
	for _, f := range slices.Sorted(maps.Keys(listed)) {
		if listed[f] > found[f] {
			stale = append(stale, fmt.Sprintf("%s (%d, listed %d)", f, found[f], listed[f]))
		}
	}
	return grown, stale
}

func checkHeadJobsList(t *testing.T, name string, found map[string]int, counted bool, grownHelp string) {
	t.Helper()
	grown, stale := headJobsDrift(readHeadJobsList(t, name), found)
	for _, g := range grown {
		t.Errorf("%s is not in %s/%s: %s", g, headJobsDir, name, grownHelp)
	}
	if len(stale) == 0 || len(grown) > 0 {
		return
	}
	if *updateHeadJobs {
		writeHeadJobsList(t, name, found, counted)
		return
	}
	t.Errorf("%s/%s lists more than the tree uses; run `go test ./internal/arch -run TestHeadJobs -update-headjobs`:\n  %s",
		headJobsDir, name, strings.Join(stale, "\n  "))
}

// TestHeadJobs_ImportersOnlyShrink: no new file imports a package of HEAD's job
// system.
func TestHeadJobs_ImportersOnlyShrink(t *testing.T) {
	tree, err := headJobsTree()
	if err != nil {
		t.Fatal(err)
	}
	lists := map[string]map[string]int{opsVocabularyList: {}}
	for _, l := range headJobsPackages {
		lists[l] = map[string]int{}
	}
	for f, u := range tree {
		for _, l := range u.lists {
			lists[l][f] = 1
		}
	}
	for l, found := range lists {
		checkHeadJobsList(t, l, found, false,
			"HEAD's job system is being removed and takes no new importers; use core's tasks package or a books package")
	}
	onDisk, err := filepath.Glob(filepath.Join(headJobsDir, "*.txt"))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range onDisk {
		if l := filepath.Base(p); lists[l] == nil && l != enqueueOpList {
			t.Errorf("%s is no list of this test: delete it with the package it held", p)
		}
	}
}

// TestHeadJobs_EnqueueOpSitesOnlyShrink: no new non-test call starts a job
// through HEAD's registry.
func TestHeadJobs_EnqueueOpSitesOnlyShrink(t *testing.T) {
	tree, err := headJobsTree()
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]int{}
	for f, u := range tree {
		if u.enqueueOp > 0 && !strings.HasSuffix(f, "_test.go") {
			found[f] = u.enqueueOp
		}
	}
	checkHeadJobsList(t, enqueueOpList, found, true, "start the job through core's tasks.Client, not the registry's forwarder")
}

func TestHeadJobs_UseOf(t *testing.T) {
	const imp = `import ops "` + modulePath + `/pkg/ops"` + "\n"
	for _, tc := range []struct {
		name, file, src string
		lists           []string
		enqueues        int
	}{
		{"resources only", "internal/gotham/a.go", "package a\n" + imp + "var _ ops.Resource = ops.ResBooks\n", []string{opsVocabularyList}, 0},
		{"the SDK", "internal/gotham/a.go", "package a\n" + imp + "var _ = ops.ResBooks\nvar _ ops.TaskSpec\n", []string{"ops_sdk.txt"}, 0},
		{"a name that only starts like one", "internal/gotham/a.go", "package a\n" + imp + "var _ = ops.Resume\n", []string{"ops_sdk.txt"}, 0},
		{"blank import", "internal/gotham/a.go", "package a\nimport _ \"" + modulePath + "/pkg/ops\"\n", []string{"ops_sdk.txt"}, 0},
		{"its own external test", "pkg/ops/a_test.go", "package ops_test\n" + imp + "var _ ops.TaskSpec\n", nil, 0},
		{"tagged file, call and method value", "internal/gotham/a.go",
			"//go:build never\n\npackage a\nfunc f(r R) { r.EnqueueOp(); g := r.EnqueueOp; g() }\n", nil, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u, err := headJobsUseOf(tc.file, []byte(tc.src))
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(u.lists, tc.lists) || u.enqueueOp != tc.enqueues {
				t.Errorf("got %+v, want lists %v and %d", u, tc.lists, tc.enqueues)
			}
		})
	}
}

func TestHeadJobs_Drift(t *testing.T) {
	grown, stale := headJobsDrift(map[string]int{"joker.go": 2, "bane.go": 1}, map[string]int{"joker.go": 1, "riddler.go": 1})
	if want := []string{"riddler.go (1, listed 0)"}; !slices.Equal(grown, want) {
		t.Errorf("grown = %v, want %v", grown, want)
	}
	if want := []string{"bane.go (0, listed 1)", "joker.go (1, listed 2)"}; !slices.Equal(stale, want) {
		t.Errorf("stale = %v, want %v", stale, want)
	}
}
