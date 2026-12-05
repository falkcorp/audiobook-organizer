// file: internal/books/no_default_transport_swap_test.go
// version: 0.1.0
// guid: d41b8c6e-7a25-4f93-b0e8-3c92a5f61d07
// last-edited: 2026-11-29

package books

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"testing"
)

// A books test that boots the composition must never assign http.DefaultTransport
// or http.DefaultClient. Both are process-wide: the assignment's restore at the
// test's end is a write that races any goroutine of the server still sending
// (the revoke of a disabled guest's Cloudflare entry runs in the server's
// background group, past the call that started it), and CI caught exactly that
// in TestAccountLifecycle_AddressChangeEndsTheEntryNotTheKey. A fake Cloudflare
// rides in the http.Client the boot hands the server instead
// (withCloudflareHTTP, server.WithCloudflareHTTPClient).
func TestBootTests_NeverAssignAProcessGlobalHTTPClient(t *testing.T) {
	files, err := filepath.Glob("*_test.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("no test files found (%v): the scan would pass on nothing", err)
	}
	fset := token.NewFileSet()
	for _, name := range files {
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		local := ""
		for _, is := range f.Imports {
			if p, _ := strconv.Unquote(is.Path.Value); p == "net/http" {
				local = "http"
				if is.Name != nil {
					local = is.Name.Name
				}
			}
		}
		if local == "" {
			continue
		}
		ast.Inspect(f, func(n ast.Node) bool {
			as, ok := n.(*ast.AssignStmt)
			if !ok {
				return true
			}
			for _, lhs := range as.Lhs {
				sel, ok := lhs.(*ast.SelectorExpr)
				if !ok {
					continue
				}
				if id, ok := sel.X.(*ast.Ident); ok && id.Name == local &&
					(sel.Sel.Name == "DefaultTransport" || sel.Sel.Name == "DefaultClient") {
					t.Errorf("%s: assigns http.%s: pass the fake in an http.Client through withCloudflareHTTP instead",
						fset.Position(lhs.Pos()), sel.Sel.Name)
				}
			}
			return true
		})
	}
}
