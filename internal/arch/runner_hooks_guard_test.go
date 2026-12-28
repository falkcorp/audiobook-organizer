// file: internal/arch/runner_hooks_guard_test.go
// guid: 689ac799-2e34-44c5-94e9-69f76ee56ac0

package arch

import (
	"bytes"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

// registryPkg declares and threads the runner hooks.
const registryPkg = "internal/operations/registry"

// registryTestSeam are the registry identifiers only the registry's own code
// and tests may name. They drove the operations test harness (pkg/ops/opstest),
// which is deleted; the seam goes with the registry
// (docs/plans/2026-12-retire-head-job-system.md, PR 11).
var registryTestSeam = []string{"RunnerHooksForTest", "RunnerHooks"}

// TestRunnerHooksStayInTheRegistry: no file outside the registry names its test
// seam. The scan covers files the build excludes (a build tag, another GOOS):
// they compile on some other build, and a seam use hidden in one is as live as
// in any other file.
func TestRunnerHooksStayInTheRegistry(t *testing.T) {
	root := repoRoot(t)
	pkgs := listPackages(t, root)
	if len(pkgs) < minModulePackages {
		t.Fatalf("the loader is broken, not the code: loaded %d module packages, want at least %d", len(pkgs),
			minModulePackages)
	}
	sawSeam := false
	for _, p := range pkgs {
		key, ok := rel(p.ImportPath)
		if !ok {
			continue
		}
		for _, f := range slices.Concat(p.GoFiles, p.TestGoFiles, p.XTestGoFiles, p.IgnoredGoFiles) {
			for _, name := range seamUses(t, filepath.Join(p.Dir, f)) {
				if key == registryPkg {
					sawSeam = true
					continue
				}
				t.Errorf("%s names the registry test seam %s: only %s may", filepath.Join(key, f), name, registryPkg)
			}
		}
	}
	if !sawSeam {
		t.Fatal("the scan is broken, not the code: the registry declares the seam and the scan did not see it")
	}
}

type listedPackage struct {
	ImportPath, Dir                                    string
	Imports                                            []string
	GoFiles, TestGoFiles, XTestGoFiles, IgnoredGoFiles []string
}

func listPackages(t *testing.T, root string) []listedPackage {
	t.Helper()
	cmd := exec.Command("go", "list", "-json=ImportPath,Dir,Imports,GoFiles,TestGoFiles,XTestGoFiles,IgnoredGoFiles",
		"./...")
	cmd.Dir = root
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("go list: %v\n%s", err, stderr.String())
	}
	var out []listedPackage
	dec := json.NewDecoder(&stdout)
	for {
		var p listedPackage
		if err := dec.Decode(&p); err == io.EOF {
			return out
		} else if err != nil {
			t.Fatalf("decode go list output: %v", err)
		}
		out = append(out, p)
	}
}

// seamUses lists the registry test seam identifiers path names, as an
// identifier or a selector (registry.RunnerHooks, Options{RunnerHooksForTest:
// ...}). Files that do not mention them are not parsed.
func seamUses(t *testing.T, path string) []string {
	t.Helper()
	src, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if !bytes.Contains(src, []byte("RunnerHooks")) {
		return nil
	}
	f, err := parser.ParseFile(token.NewFileSet(), path, src, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	var out []string
	ast.Inspect(f, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && slices.Contains(registryTestSeam, id.Name) {
			out = append(out, id.Name)
		}
		return true
	})
	return out
}
