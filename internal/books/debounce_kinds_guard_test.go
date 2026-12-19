// file: internal/books/debounce_kinds_guard_test.go
// guid: 2f6a8d13-9c47-4e50-b8a1-6d0e3c7f5b94

package books

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/tasks"
)

// G3 (F5-18 Requires/Batchable, design 3.6): readiness is core's, and a second
// kind that waits is a reviewed change. Two cells.
//
//   - A kind whose Run reads tasks.DebounceParams (the params shape of a start
//     that core's flush composed) must declare Debounce: started any other way
//     its params are the wrong shape. The scan is of source: a non-test file of
//     the repository, outside core, that names the tasks.DebounceParams type is
//     a reader, and every reader is listed in debounceParamReaders with the
//     kind it serves, whose registered definition then has to declare Debounce.
//   - Every registered kind that declares Debounce.Requires is listed in
//     requiresKinds with the requirement's Name, and every row is registered.

// debounceParamReaders is the files that name tasks.DebounceParams, each with the
// kind that reads it. dedup.check-book is not here: it reads its own params shape
// through Debounce.ParseSubjects, which accepts the flush's too.
var debounceParamReaders = map[string]tasks.Kind{
	// The metadata-apply ASIN follow-on (finish-2026-12 TASK-01): its starts and
	// its flushed run both carry the books as DebounceParams subjects.
	"internal/plugins/metafetch/kinds_asin_backfill_books.go": "books.metafetch.asin-backfill-books",
}

// requiresKinds is every kind that declares Debounce.Requires, with the
// requirement's Name. A second row is a reviewed diff: it is a second kind whose
// readiness core must be able to judge on its own.
var requiresKinds = map[tasks.Kind]string{
	"books.dedup.check-book": "book_sig_v1",
}

// registeredBooksKinds is every kind the books module registers: its own lists
// and, until the dedup plugin's list is wired into bookTaskLists
// (TODO-F5-18-A6-DEDUP), the dedup plugin's, built the way the pair cell builds it.
func registeredBooksKinds(t *testing.T) map[tasks.Kind]tasks.Definition {
	t.Helper()
	defs, err := bookTaskLists(listsFixture(t))
	require.NoError(t, err)
	defs = append(defs, dedupKindsForPairCell(module.Deps{})...)
	out := map[tasks.Kind]tasks.Definition{}
	for _, d := range defs {
		out[d.Kind()] = d
	}
	return out
}

func TestDebounceKinds_RequiresKindsAreTheListedOnes(t *testing.T) {
	kinds := registeredBooksKinds(t)
	got := map[tasks.Kind]string{}
	for k, d := range kinds {
		if db := tasks.CommonOf(d).Debounce; db != nil && db.Requires != nil {
			got[k] = db.Requires.Name
		}
	}
	for k, name := range got {
		want, listed := requiresKinds[k]
		switch {
		case !listed:
			t.Errorf("%s declares Debounce.Requires (%q) and is not in requiresKinds: a second kind that waits is a reviewed diff, add its row with the requirement's Name", k, name)
		case want != name:
			t.Errorf("%s: Debounce.Requires.Name is %q, requiresKinds says %q", k, name, want)
		}
	}
	for k, name := range requiresKinds {
		if _, ok := got[k]; !ok {
			t.Errorf("requiresKinds lists %s (%q) but no registered kind of that name declares Debounce.Requires: remove the row or register the kind", k, name)
		}
	}
	if len(kinds) < 20 {
		t.Fatalf("%d kinds registered: the cell is not looking at the books module's kinds", len(kinds))
	}
}

func TestDebounceKinds_AReaderOfDebounceParamsDeclaresDebounce(t *testing.T) {
	readers := debounceParamsReaders(t, repoRoot(t))
	kinds := registeredBooksKinds(t)
	for file := range readers {
		kind, listed := debounceParamReaders[file]
		if !listed {
			t.Errorf("%s names tasks.DebounceParams and is not in debounceParamReaders: a kind that reads the flush's params declares Debounce; list the file with the kind it serves", file)
			continue
		}
		d, ok := kinds[kind]
		switch {
		case !ok:
			t.Errorf("%s is listed as serving %s, which is not a registered books kind", file, kind)
		case tasks.CommonOf(d).Debounce == nil:
			t.Errorf("%s reads tasks.DebounceParams for %s, which does not declare Debounce: a start that is not core's flush has params of the wrong shape", file, kind)
		}
	}
	for file := range debounceParamReaders {
		if _, ok := readers[file]; !ok {
			t.Errorf("debounceParamReaders lists %s but it no longer names tasks.DebounceParams: remove the row", file)
		}
	}
}

// The scan finds a reader (an aliased import included) and passes a near miss.
func TestDebounceKinds_TheScanSeesAReaderUnderAnyImportName(t *testing.T) {
	dir := t.TempDir()
	write := func(name, src string) {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(src), 0o600))
	}
	write("a/plain.go", "package a\n\nimport \"github.com/falkcorp/mediacore/tasks\"\n\nvar _ tasks.DebounceParams\n")
	write("a/aliased.go", "package a\n\nimport tk \"github.com/falkcorp/mediacore/tasks\"\n\nvar _ tk.DebounceParams\n")
	write("a/other.go", "package a\n\nimport \"example.test/tasks\"\n\nvar _ tasks.DebounceParams\n")
	write("a/near.go", "package a\n\nimport \"github.com/falkcorp/mediacore/tasks\"\n\nvar _ tasks.DebounceParamsX\n")
	write("a/skipped_test.go", "package a\n\nimport \"github.com/falkcorp/mediacore/tasks\"\n\nvar _ tasks.DebounceParams\n")
	write("core/c.go", "package c\n\nimport \"github.com/falkcorp/mediacore/tasks\"\n\nvar _ tasks.DebounceParams\n")
	got := debounceParamsReaders(t, dir)
	var files []string
	for f := range got {
		files = append(files, f)
	}
	sort.Strings(files)
	require.Equal(t, []string{"a/aliased.go", "a/plain.go"}, files)
}

// debounceParamsReaders are the non-test Go files under root, outside core and
// the usual non-source directories, that name the type tasks.DebounceParams
// through an import of core's tasks package (under whatever name it is imported).
func debounceParamsReaders(t *testing.T, root string) map[string]bool {
	t.Helper()
	const tasksPath = "github.com/falkcorp/mediacore/tasks"
	skip := map[string]bool{
		".git": true, "node_modules": true, "web": true, ".worktrees": true,
		"third_party": true, ".standards": true, "vendor": true, "testdata": true, "core": true,
	}
	out := map[string]bool{}
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if skip[d.Name()] && path != root {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution|parser.ImportsOnly)
		if err != nil {
			return err
		}
		name := ""
		for _, imp := range f.Imports {
			if p, _ := strconv.Unquote(imp.Path.Value); p == tasksPath {
				name = "tasks"
				if imp.Name != nil {
					name = imp.Name.Name
				}
			}
		}
		if name == "" {
			return nil
		}
		f, err = parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == "DebounceParams" {
				if id, ok := sel.X.(*ast.Ident); ok && id.Name == name {
					rel, _ := filepath.Rel(root, path)
					out[filepath.ToSlash(rel)] = true
				}
			}
			return true
		})
		return nil
	})
	require.NoError(t, err)
	return out
}
