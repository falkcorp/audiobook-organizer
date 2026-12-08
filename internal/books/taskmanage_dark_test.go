// file: internal/books/taskmanage_dark_test.go
// version: 0.2.0
// guid: 3b8d2c61-7a4e-4f19-9c05-e1a6d7f20b84
// last-edited: 2026-12-06

package books

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/mediacore/module"
)

// F5-18 M1's per-kind Perms.Manage rule was dark while books registered no
// task kind. The switch commit turned the tasks flip on for good and books now
// registers its kinds from registerTaskLists (tasks_register.go), so the rule
// is live: TestF5_EveryBuiltKindStatesTheBooksManage (tasklists_test.go) pins
// that every built kind states taskmanage.Requirement as its Manage, and core's
// Definition validation (core/tasks/definition.go manageProblem) refuses a kind
// with no scoped Manage at registration.
//
// What stays pinned here is that registerTaskLists is the only door. The kinds
// it registers are the ones taskLedgerForManifest lists and P7 checks, so a
// second production .Tasks(...) call would register kinds outside that ledger
// and outside the Manage pin above.

// TestRegister_StoragelessRegistersNoTaskKind: Register run without storage
// (the declaration alone) records no task definition, because the task lists
// are built from the server's services, which only the storage path builds.
func TestRegister_StoragelessRegistersNoTaskKind(t *testing.T) {
	withConfig(t, config.Config{})
	m := Module().(*booksModule)
	r := module.NewRegistrar(module.RegistrarConfig{Context: t.Context(), Deps: module.Deps{Module: ID}})
	require.NoError(t, m.Register(r))
	require.NoError(t, r.Err())
	require.Empty(t, r.Close().Tasks, "books registered a task kind without storage: the task lists no longer come from the built server")
}

// TestOneProductionCallRegistersTasks: over the whole root module's source,
// the only non-test file under cmd/, internal/ or the root that passes
// definitions to a Registrar.Tasks call is tasks_register.go, once. (core/ is
// a separate module; its one production caller is the hello example, which no
// books binary links.)
func TestOneProductionCallRegistersTasks(t *testing.T) {
	root := filepath.Join("..", "..")
	want := filepath.Join(root, "internal", "books", "tasks_register.go")
	var scanned int
	var calls []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case "core", "node_modules", ".git", ".worktrees", "web", "testdata", "vendor", ".claude":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		scanned++
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Tasks" && len(call.Args) > 0 {
				calls = append(calls, fset.Position(call.Pos()).String())
				if path != want {
					t.Errorf("%s registers task definitions through a .Tasks(...) call outside registerTaskLists: its kinds miss the ledger and the Manage pin", fset.Position(call.Pos()))
				}
			}
			return true
		})
		return nil
	})
	require.NoError(t, err)
	require.Greater(t, scanned, 500, "the scan found almost no Go files: the root path is wrong")
	require.Len(t, calls, 1, "want exactly one production .Tasks(...) call, in registerTaskLists: %v", calls)
}
