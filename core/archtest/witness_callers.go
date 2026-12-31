// file: core/archtest/witness_callers.go
// guid: 9d4e7b21-5a3c-4c80-b6f1-2e8a0c7d3b59

package archtest

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// The packages and names WitnessCallers guards (F5-18). storage declares the
// presence reads an offline restore records about a store; the two packages
// that own the keys build the WitnessKeys, and core/kernel/restore.go is the
// one file that reads them.
const (
	witnessStoragePath = mediacorePath + "/storage"
	witnessJournalPath = mediacorePath + "/backup/journal"
	witnessAuthPath    = mediacorePath + "/internal/authstore"
	witnessKernelPath  = mediacorePath + "/kernel"
	witnessKernelFile  = "restore.go"
	witnessType        = "WitnessKey"
)

// witnessConstructors may be named only by the packages that own the keys;
// witnessReaders only by core/kernel/restore.go.
func witnessConstructors() map[string]bool {
	return map[string]bool{"WitnessKeyOf": true, "WitnessKeyspaceOf": true}
}

func witnessReaders() map[string]bool {
	return map[string]bool{"ReadWitnesses": true, "WitnessGeneration": true}
}

// WitnessCallers fails t when a non-test file breaks the fence around
// storage's witness reads. A WitnessKey names one key or keyspace whose
// presence an offline restore records, and ReadWitnesses and WitnessGeneration
// read it from a store without the plan gate every other read has, so they are
// open to one caller only:
//
//   - storage.WitnessKeyOf and storage.WitnessKeyspaceOf may be named only in
//     core/backup/journal and core/internal/authstore, which own the keys
//     (RestoreWitnessKeys, AccountsWitnessKey);
//   - a storage.WitnessKey composite literal, or a conversion to it, is
//     reported anywhere outside core/storage, the allowed packages included:
//     a key built by hand is a key no owner vouched for;
//   - the selectors ReadWitnesses and WitnessGeneration may appear only in
//     core/kernel/restore.go.
//
// Test files are exempt. The check is syntactic, so it over-approximates: the
// two reader names count whatever the receiver's type, which is why the
// WitnessGeneration accessor does not carry the common name Generation. It
// loads core, the module above the working directory, over the whole tag-set
// union.
func WitnessCallers(t testing.TB) {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("WitnessCallers: %v", err)
	}
	root, err := ModuleRoot(wd)
	if err != nil {
		t.Fatalf("WitnessCallers: %v", err)
	}
	findings, err := WitnessCallerFindings(root)
	if err != nil {
		t.Fatalf("WitnessCallers: %v", err)
	}
	if len(findings) > 0 {
		t.Errorf("%d use(s) of storage's witness reads outside their owners (constructors: core/backup/journal and core/internal/authstore only; ReadWitnesses and WitnessGeneration: core/kernel/restore.go only; no WitnessKey literal or conversion outside core/storage):\n  %s",
			len(findings), strings.Join(findings, "\n  "))
	}
}

// WitnessCallersRoot is WitnessCallers for the module above the working
// directory when that is not core: the root module, whose packages import
// core's storage as well. The allow lists do not change, and no root package
// is on them, so any use of the four constructors, the two readers or a
// WitnessKey literal there is reported. It fails rather than pass when it
// loaded core itself (WitnessCallers is the one for that) or scanned no file.
func WitnessCallersRoot(t testing.TB) {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("WitnessCallersRoot: %v", err)
	}
	root, err := ModuleRoot(wd)
	if err != nil {
		t.Fatalf("WitnessCallersRoot: %v", err)
	}
	findings, err := WitnessCallerFindingsRoot(root)
	if err != nil {
		t.Fatalf("WitnessCallersRoot: %v", err)
	}
	if len(findings) > 0 {
		t.Errorf("%d use(s) of storage's witness reads in the root module, where no package may use them (they belong to core/backup/journal, core/internal/authstore and core/kernel/restore.go):\n  %s",
			len(findings), strings.Join(findings, "\n  "))
	}
}

// WitnessCallerFindingsRoot loads the module at dir (not core) over TagSets()
// and returns one line per use WitnessCallersRoot reports, sorted. It returns
// an error when the load fails, when core's own storage package is among what
// was loaded (the wrong module), or when no non-test file was scanned.
func WitnessCallerFindingsRoot(dir string) ([]string, error) {
	pkgs, err := Load(LoadOptions{Dir: dir, TagSets: TagSets()})
	if err != nil {
		return nil, err
	}
	if _, ok := pkgs[witnessStoragePath]; ok {
		return nil, fmt.Errorf("archtest: %s loaded core's storage package; WitnessCallerFindings is the guard for core", dir)
	}
	var out []string
	scanned := 0
	for _, p := range pkgs {
		for _, f := range witnessFiles(p) {
			scanned++
			found, err := witnessRefs(f, p.ImportPath, false)
			if err != nil {
				return nil, err
			}
			out = append(out, found...)
		}
	}
	if scanned == 0 {
		return nil, fmt.Errorf("archtest: no non-test Go file under %s; the guard would be vacuous", dir)
	}
	sort.Strings(out)
	return uniq(out), nil
}

// WitnessCallerFindings loads the core module at dir over TagSets() and
// returns one line per use WitnessCallers reports, sorted. It returns an error
// when the load fails, when storage, the two key owners or the kernel's
// restore.go are not among what was loaded, or when no non-test file was
// scanned: each would make the guard pass without looking.
func WitnessCallerFindings(dir string) ([]string, error) {
	pkgs, err := Load(LoadOptions{Dir: dir, TagSets: TagSets()})
	if err != nil {
		return nil, err
	}
	for _, p := range []string{witnessStoragePath, witnessJournalPath, witnessAuthPath, witnessKernelPath} {
		if _, ok := pkgs[p]; !ok {
			return nil, fmt.Errorf("archtest: %s is not among the %d loaded packages; the guard would be vacuous", p, len(pkgs))
		}
	}
	var out []string
	scanned, sawKernelFile := 0, false
	for _, p := range pkgs {
		if p.ImportPath == witnessStoragePath {
			continue // the declarations and storage's own uses
		}
		for _, f := range witnessFiles(p) {
			scanned++
			isRestore := p.ImportPath == witnessKernelPath && filepath.Base(f) == witnessKernelFile
			sawKernelFile = sawKernelFile || isRestore
			found, err := witnessRefs(f, p.ImportPath, isRestore)
			if err != nil {
				return nil, err
			}
			out = append(out, found...)
		}
	}
	if scanned == 0 {
		return nil, fmt.Errorf("archtest: no non-test Go file outside storage under %s; the guard would be vacuous", dir)
	}
	if !sawKernelFile {
		return nil, fmt.Errorf("archtest: %s/%s was not scanned; the guard would not know its one reader", witnessKernelPath, witnessKernelFile)
	}
	sort.Strings(out)
	return uniq(out), nil
}

// witnessFiles is every non-test Go file of p the fences read: the files some
// tag set compiles (GoFiles) and the ones every loaded tag set excludes
// (IgnoredGoFiles), such as a file for a platform TagSets() does not name. A
// file no build compiles today is still one a later build tag can pull in.
func witnessFiles(p *Package) []string {
	out := make([]string, 0, len(p.GoFiles)+len(p.IgnoredGoFiles))
	out = append(out, p.GoFiles...)
	return append(out, p.IgnoredGoFiles...)
}

// witnessRefs parses one file of package pkg and reports every forbidden use:
// selectors through an import of storage that name a constructor (outside the
// two key owners), a WitnessKey composite literal or conversion through such
// an import (anywhere), dot-imported uses of any of those names, the reader
// selectors outside restore.go (isRestore), and //go:linkname lines naming a
// guarded symbol.
func witnessRefs(file, pkg string, isRestore bool) ([]string, error) {
	if lacksImport(file, nil, witnessStoragePath) && spellsNone(file, nil, slices.Collect(maps.Keys(witnessReaders()))...) {
		return nil, nil
	}
	fset := token.NewFileSet()
	af, err := parser.ParseFile(fset, file, nil, parser.SkipObjectResolution|parser.ParseComments)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %v", file, err)
	}
	names := map[string]bool{} // local names of an import of storage
	dot := false
	for _, imp := range af.Imports {
		if p, err := strconv.Unquote(imp.Path.Value); err != nil || p != witnessStoragePath {
			continue
		}
		switch {
		case imp.Name == nil:
			names["storage"] = true
		case imp.Name.Name == ".":
			dot = true
		case imp.Name.Name != "_":
			names[imp.Name.Name] = true
		}
	}
	owner := pkg == witnessJournalPath || pkg == witnessAuthPath
	constructors, readers := witnessConstructors(), witnessReaders()
	var out []string
	report := func(pos token.Pos, what string) {
		out = append(out, fmt.Sprintf("%s: %s", fset.Position(pos), what))
	}
	viaStorage := func(e ast.Expr) (string, bool) { // storage.<Name>
		sel, ok := e.(*ast.SelectorExpr)
		if !ok {
			return "", false
		}
		x, ok := sel.X.(*ast.Ident)
		if !ok || !names[x.Name] {
			return "", false
		}
		return sel.Sel.Name, true
	}
	bareOrQualified := func(e ast.Expr) (string, bool) { // Name or storage.Name
		if n, ok := viaStorage(e); ok {
			return n, true
		}
		if id, ok := e.(*ast.Ident); ok && dot {
			return id.Name, true
		}
		return "", false
	}
	skip := map[*ast.Ident]bool{} // selector fields and declared names
	ast.Inspect(af, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.SelectorExpr:
			skip[n.Sel] = true
			if name, ok := viaStorage(n); ok && constructors[name] && !owner {
				report(n.Pos(), "storage."+name+" outside core/backup/journal and core/internal/authstore")
			}
			if readers[n.Sel.Name] && !isRestore {
				report(n.Pos(), "."+n.Sel.Name+" outside core/kernel/restore.go")
			}
		case *ast.FuncDecl:
			skip[n.Name] = true
		case *ast.CompositeLit:
			if name, ok := bareOrQualified(n.Type); ok && name == witnessType {
				report(n.Pos(), "storage.WitnessKey composite literal")
			}
		case *ast.CallExpr:
			if name, ok := bareOrQualified(n.Fun); ok && name == witnessType {
				report(n.Pos(), "conversion to storage.WitnessKey")
			}
			if _, ok := n.Fun.(*ast.ParenExpr); ok { // (storage.WitnessKey)(x), (*storage.WitnessKey)(&x)
				inner := unparen(n.Fun)
				if star, ok := inner.(*ast.StarExpr); ok {
					inner = unparen(star.X)
				}
				if name, ok := bareOrQualified(inner); ok && name == witnessType {
					report(n.Pos(), "conversion to storage.WitnessKey")
				}
			}
		case *ast.TypeSpec:
			skip[n.Name] = true
			if name, ok := bareOrQualified(unparen(n.Type)); ok && name == witnessType && !owner {
				report(n.Pos(), "a type declared from storage.WitnessKey")
			}
		case *ast.Ident:
			if dot && !skip[n] && constructors[n.Name] && !owner {
				report(n.Pos(), "storage."+n.Name+" (dot-imported) outside core/backup/journal and core/internal/authstore")
			}
		}
		return true
	})
	for _, cg := range af.Comments {
		for _, c := range cg.List {
			rest, ok := strings.CutPrefix(c.Text, "//go:linkname ")
			if !ok || !strings.Contains(rest, witnessStoragePath) {
				continue
			}
			for _, w := range append(sortedKeys(constructors), sortedKeys(readers)...) {
				if strings.Contains(rest, w) {
					report(c.Pos(), "//go:linkname naming "+w)
				}
			}
		}
	}
	return out, nil
}

func unparen(e ast.Expr) ast.Expr {
	for {
		p, ok := e.(*ast.ParenExpr)
		if !ok {
			return e
		}
		e = p.X
	}
}
