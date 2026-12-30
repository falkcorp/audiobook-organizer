// file: core/archtest/guards/outbox_calls.go
// guid: 4b9d7e21-6c03-4f85-a1e7-3d5f0b8c2a94

package guards

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/types"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"

	"github.com/falkcorp/mediacore/archtest"
	"github.com/falkcorp/mediacore/archtest/typedload"
)

// mediacoreRoot is core's module path; the guards below name packages by it.
const mediacoreRoot = "github.com/falkcorp/mediacore"

const (
	outboxPkg   = mediacoreRoot + "/outbox"
	executorPkg = mediacoreRoot + "/internal/executor"
)

// OutboxCallSite is one non-test call of a function whose callers are pinned:
// (*outbox.Tx).StartRun, which takes any registered kind and starts it under the
// outbox origin, and executor.BindOutboxTargets, which fixes the kinds that origin
// may give a kind's Permissions.SystemStart.
type OutboxCallSite struct {
	Callee string // "(*Tx).StartRun" or "BindOutboxTargets"
	Pkg    string // the calling package, relative to core ("kernel", "outbox")
	File   string // base name of the calling file
	Func   string // the enclosing top-level function or method ("" at package level)
}

func (c OutboxCallSite) String() string {
	return fmt.Sprintf("%s called from %s/%s in %s", c.Callee, c.Pkg, c.File, c.Func)
}

// outboxCallSites returns every non-test use (call, method value or method expression) of the two pinned functions in
// pkgs, sorted and unique. The calls are resolved through the type checker, so a
// method value, an alias or an embedded promotion of Tx.StartRun is the same call.
func outboxCallSites(pkgs []*packages.Package) []OutboxCallSite {
	seen := map[OutboxCallSite]bool{}
	for _, p := range pkgs {
		rel := strings.TrimPrefix(strings.TrimPrefix(p.PkgPath, mediacoreRoot), "/")
		for _, f := range nonTestFiles(p) {
			file := path.Base(strings.ReplaceAll(p.Fset.File(f.Pos()).Name(), "\\", "/"))
			for _, d := range f.Decls {
				fn, _ := d.(*ast.FuncDecl)
				name := ""
				if fn != nil {
					name = fn.Name.Name
				}
				ast.Inspect(d, func(n ast.Node) bool {
					id, ok := n.(*ast.Ident)
					if !ok {
						return true
					}
					if callee := pinnedCallee(p.TypesInfo, id); callee != "" {
						seen[OutboxCallSite{Callee: callee, Pkg: rel, File: file, Func: name}] = true
					}
					return true
				})
			}
		}
	}
	out := make([]OutboxCallSite, 0, len(seen))
	for c := range seen {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	return out
}

// pinnedCallee names the pinned function the identifier refers to, or "". It
// reads every use of the name, not only a call, so a method value or a method
// expression (tx.StartRun passed on, Tx.StartRun) is the same use.
func pinnedCallee(info *types.Info, id *ast.Ident) string {
	fn, ok := info.Uses[id].(*types.Func)
	if !ok || fn.Pkg() == nil {
		return ""
	}
	fn = fn.Origin()
	sig, _ := fn.Type().(*types.Signature)
	switch {
	case fn.Pkg().Path() == outboxPkg && fn.Name() == "StartRun" && sig != nil && sig.Recv() != nil:
		t := sig.Recv().Type()
		if p, ok := t.(*types.Pointer); ok {
			t = p.Elem()
		}
		if n, ok := types.Unalias(t).(*types.Named); ok && n.Obj().Name() == "Tx" {
			return "(*Tx).StartRun"
		}
	case fn.Pkg().Path() == executorPkg && fn.Name() == "BindOutboxTargets" && (sig == nil || sig.Recv() == nil):
		return "BindOutboxTargets"
	}
	return ""
}

// pinnedNames are the names a use of a pinned function must spell in its file:
// Go identifiers have no escaped spelling.
func pinnedNames() [][]byte { return [][]byte{[]byte("StartRun"), []byte("BindOutboxTargets")} }

// naming returns the packages patterns match under set that spell one of
// pinnedNames in a non-test file: the only ones that need types. An empty match
// of the patterns themselves is an error.
func naming(set archtest.TagSet, patterns []string) ([]string, error) {
	pkgs, err := packages.Load(tagSetConfig(set, packages.NeedName|packages.NeedFiles), patterns...)
	if err != nil {
		return nil, err
	}
	if len(pkgs) == 0 {
		return nil, fmt.Errorf("no package matched %v under tag set %s; the check would be vacuous", patterns, set.Name)
	}
	var out []string
	for _, p := range pkgs {
		if len(p.GoFiles) == 0 && len(p.Errors) > 0 {
			return nil, fmt.Errorf("%s under tag set %s: %v", p.ID, set.Name, p.Errors[0])
		}
		for _, file := range p.GoFiles {
			src, err := os.ReadFile(file)
			if err != nil {
				return nil, err
			}
			if slices.ContainsFunc(pinnedNames(), func(n []byte) bool { return bytes.Contains(src, n) }) {
				out = append(out, p.PkgPath)
				break
			}
		}
	}
	return out, nil
}

// tagSetConfig is a go/packages Config for one build configuration.
func tagSetConfig(set archtest.TagSet, mode packages.LoadMode) *packages.Config {
	cfg := &packages.Config{Mode: mode, Env: os.Environ()}
	if len(set.Tags) > 0 {
		cfg.BuildFlags = []string{"-tags=" + strings.Join(set.Tags, ",")}
	}
	if set.GOOS != "" {
		cfg.Env = append(cfg.Env, "GOOS="+set.GOOS)
	}
	if set.CGOEnabled != "" {
		cfg.Env = append(cfg.Env, "CGO_ENABLED="+set.CGOEnabled)
	}
	return cfg
}

// loadTypedSet is loadTyped under one build configuration of the tag-set union.
func loadTypedSet(set archtest.TagSet, patterns []string) ([]*packages.Package, error) {
	cfg := tagSetConfig(set, packages.NeedName|packages.NeedFiles|packages.NeedImports|
		packages.NeedTypes|packages.NeedSyntax|packages.NeedTypesInfo)
	pkgs, err := typedload.Load(cfg, patterns...)
	if err != nil {
		return nil, err
	}
	missing, err := missingEmbedOutputs()
	if err != nil {
		return nil, err
	}
	var errs []string
	for _, p := range pkgs {
		for _, e := range p.Errors {
			if missing(e) {
				continue
			}
			errs = append(errs, e.Error())
		}
	}
	if len(errs) > 0 {
		return nil, fmt.Errorf("%d package error(s) under tag set %s:\n  %s", len(errs), set.Name, strings.Join(errs, "\n  "))
	}
	if len(pkgs) == 0 {
		return nil, fmt.Errorf("no package matched %v under tag set %s; the check would be vacuous", patterns, set.Name)
	}
	return pkgs, nil
}

// OutboxCallSitesOver loads patterns once per tag set of sets that selects its own
// files of the module (archtest.DistinctTagSets; a set restricted to its own
// Patterns, which core's list never reaches, is skipped) and returns
// the union of the pinned functions' non-test call sites, sorted and unique. A
// build-tagged file that is the only caller is therefore seen.
func OutboxCallSitesOver(sets []archtest.TagSet, patterns ...string) ([]OutboxCallSite, error) {
	if len(patterns) == 0 {
		return nil, fmt.Errorf("no package pattern; the check would be vacuous")
	}
	if len(sets) == 0 {
		return nil, fmt.Errorf("no tag set was loaded; the check would be vacuous")
	}
	wd, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	root, err := archtest.ModuleRoot(wd)
	if err != nil {
		return nil, err
	}
	if sets, err = archtest.DistinctTagSets(root, sets); err != nil {
		return nil, err
	}
	seen := map[OutboxCallSite]bool{}
	loaded := 0
	for _, set := range sets {
		if set.Patterns != nil {
			continue
		}
		loaded++
		paths, err := naming(set, patterns)
		if err != nil {
			return nil, err
		}
		if len(paths) == 0 {
			continue
		}
		pkgs, err := loadTypedSet(set, paths)
		if err != nil {
			return nil, err
		}
		for _, c := range outboxCallSites(pkgs) {
			seen[c] = true
		}
	}
	if loaded == 0 {
		return nil, fmt.Errorf("no tag set was loaded; the check would be vacuous")
	}
	out := make([]OutboxCallSite, 0, len(seen))
	for c := range seen {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	return out, nil
}

// AssertOutboxCallSites fails t unless the pinned functions' non-test call sites
// over core are exactly want:
//
//   - (*outbox.Tx).StartRun starts any registered kind, so a call is a second way to
//     start a run under the outbox origin besides a ConsumeIntoTask consumer's
//     declared target. The one caller is the consumer's own startRun (its kind is
//     the registered target); a consumer or handler that calls it directly is the
//     route to a SystemStart kind no consumer declared.
//   - executor.BindOutboxTargets sets which kinds that origin admits. Only the
//     kernel (the tasks boot, from the target set P7 checked) may call it; a module
//     or another core package that did would choose its own set. The executor
//     package, which declares it, calls nothing.
//
// A new caller is reviewed here: add it to want with the reason, or remove it.
func AssertOutboxCallSites(t testing.TB, sets []archtest.TagSet, want []OutboxCallSite, patterns ...string) {
	t.Helper()
	got, err := OutboxCallSitesOver(sets, patterns...)
	if err != nil {
		t.Fatalf("AssertOutboxCallSites: %v", err)
		return
	}
	var gs, ws []string
	for _, c := range got {
		gs = append(gs, c.String())
	}
	for _, c := range want {
		ws = append(ws, c.String())
	}
	slices.Sort(ws)
	for _, g := range gs {
		if !slices.Contains(ws, g) {
			t.Errorf("unpinned call: %s", g)
		}
	}
	for _, w := range ws {
		if !slices.Contains(gs, w) {
			t.Errorf("pinned call is gone: %s", w)
		}
	}
}

// embedMissing matches the package error an embed pattern with no file raises.
func embedMissing() *regexp.Regexp {
	return regexp.MustCompile(`pattern (?:all:)?(\S+): no matching files found`)
}

// missingEmbedOutputs returns a predicate for the one package error a tree may
// legitimately carry: an embed pattern that names a build output core's committed
// list (scripts/ci/embed_build_outputs.txt, the list archtest.Load reads) allows to
// be unbuilt, such as examples/hello/web/dist. Any other error, a missing embed
// among them, still fails the load.
func missingEmbedOutputs() (func(packages.Error) bool, error) {
	wd, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	root, err := archtest.ModuleRoot(wd)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(filepath.Join(root, "scripts", "ci", "embed_build_outputs.txt"))
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	var listed []string
	for line := range strings.SplitSeq(string(raw), "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			listed = append(listed, path.Clean(line))
		}
	}
	return func(e packages.Error) bool {
		m := embedMissing().FindStringSubmatch(e.Msg)
		if m == nil {
			return false
		}
		file, _, _ := strings.Cut(e.Pos, ":")
		if !filepath.IsAbs(file) {
			file = filepath.Join(wd, file) // go list positions are relative to the load's directory
		}
		rel, err := filepath.Rel(root, filepath.Join(filepath.Dir(file), filepath.FromSlash(m[1])))
		if err != nil {
			return false
		}
		rel = filepath.ToSlash(rel)
		for _, l := range listed {
			if rel == l || strings.HasPrefix(rel, l+"/") {
				return true
			}
		}
		return false
	}, nil
}
