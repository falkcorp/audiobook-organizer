// file: core/internal/executor/mount_5077_test.go
// guid: 45d3b83f-832b-4cec-9c6e-cf6892ca5375

package executor

import (
	"fmt"
	"go/ast"
	"go/types"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"

	"github.com/falkcorp/mediacore/archtest"
	"github.com/falkcorp/mediacore/archtest/typedload"
)

// The mount condition (F5-18 reach review, S2): core's task routes (taskhttp)
// may be mounted only after #5077 removes mayCancel's own-run arm, because until
// then cancel and discard of an imported run are wider than HEAD for the run's
// own actor (widerUntil5077 lists the cells). The routes are built at P7 and
// held in kernelTasks.server, which nothing outside tests reads yet. The day
// non-test code in core reaches the *taskhttp.Server through any exported
// method (today Handler and Routes, in any spelling) is the day the routes are
// live, and from
// then widerUntil5077 must answer false for every cell, which means it is
// deleted along with the arm.
//
// The scan is typed, not lexical. A scan for a selector named "server" saw one
// spelling of the read; it missed a method called through the local the P7
// build holds the server in, a method value, and a second build of the server
// anywhere in core. So the packages are type-checked and the questions are put
// to the type information: every exported method of *taskhttp.Server counts as
// reaching the routes (read off the type, and pinned by name so a new one is
// reviewed), where any of them is referenced, where a field holding the server
// is read, and how many places build a server (any taskhttp function that
// returns one).

const (
	taskhttpPath = "github.com/falkcorp/mediacore/internal/taskhttp"
	// p7Build is the one file that may build the server (core's P7 step); it is
	// the scan's own proof that it looked: a scan that does not meet it ran over
	// nothing.
	p7Build = "kernel/tasks.go"
)

// mountUse is one place in non-test core code that makes the task routes
// reachable, or builds a server.
type mountUse struct {
	file string // slash path relative to the module root
	line int
	what string
}

func (u mountUse) String() string { return fmt.Sprintf("%s:%d %s", u.file, u.line, u.what) }

// isTaskhttpServer reports whether t is taskhttp.Server or a pointer to it.
func isTaskhttpServer(t types.Type) bool {
	if p, ok := types.Unalias(t).(*types.Pointer); ok {
		t = p.Elem()
	}
	n, ok := types.Unalias(t).(*types.Named)
	if !ok {
		return false
	}
	o := n.Origin().Obj()
	return o.Pkg() != nil && o.Pkg().Path() == taskhttpPath && o.Name() == "Server"
}

// serverMethods returns the names of every exported method of *taskhttp.Server,
// read off the type. Every one counts as reaching the routes: the server is
// nothing but its routes, so a method that returns a handler, takes a mux to
// mount on, or serves HTTP itself is a mount path. An earlier version judged
// methods by whether their results expose a route, which missed the last two.
// Today the set is exactly Handler and Routes (wantServerMethods).
func serverMethods(server *types.Named) map[string]bool {
	out := map[string]bool{}
	for m := range types.NewMethodSet(types.NewPointer(server)).Methods() {
		if fn, ok := m.Obj().(*types.Func); ok && fn.Exported() {
			out[fn.Name()] = true
		}
	}
	return out
}

// wantServerMethods is the reviewed exported method set of *taskhttp.Server. A
// method added to it is counted as a mount path by the scan, but how it mounts
// (a ServeHTTP the server is handed to a mux by, a method taking the mux) needs
// an overlay probe in TestMountScan_SeesEverySpelling, so the set is pinned by
// name and TestRouteMethods_DerivedFromTheType fails until the new method is
// reviewed.
var wantServerMethods = []string{"Handler", "Routes"}

// pinnedMethods is nil when the exported methods of server are exactly
// wantServerMethods.
func pinnedMethods(server *types.Named) error {
	got := slices.Sorted(mapKeys(serverMethods(server)))
	if !slices.Equal(got, wantServerMethods) {
		return fmt.Errorf("exported methods of *taskhttp.Server = %v, want %v: a new one is a mount path nobody has reviewed; add an overlay probe for how it mounts to TestMountScan_SeesEverySpelling, then update wantServerMethods", got, wantServerMethods)
	}
	return nil
}

// findServer is taskhttp.Server in pkgs. A missing package or type, or one that
// is not a named type, is an error and never a nil: the scan would pass without
// looking.
func findServer(pkgs []*packages.Package) (*types.Named, error) {
	for _, p := range pkgs {
		if p.PkgPath != taskhttpPath {
			continue
		}
		if p.Types == nil {
			return nil, fmt.Errorf("%s was loaded without type information: the scan would pass without looking", taskhttpPath)
		}
		obj := p.Types.Scope().Lookup("Server")
		if obj == nil {
			return nil, fmt.Errorf("%s declares no Server: the guard's subject was renamed or moved, and the scan would pass without looking", taskhttpPath)
		}
		n, ok := obj.Type().(*types.Named)
		if !ok {
			return nil, fmt.Errorf("%s.Server is a %T, not a named type: the scan does not know how to read it", taskhttpPath, obj.Type())
		}
		return n, nil
	}
	return nil, fmt.Errorf("%s is not among the %d loaded packages: the scan would pass without looking", taskhttpPath, len(pkgs))
}

// handlerInterface is net/http's Handler, taken from the packages taskhttp
// imports, so Server can be asked whether it is one.
func handlerInterface(server *types.Named) (*types.Interface, error) {
	for _, ip := range server.Obj().Pkg().Imports() {
		if ip.Path() != "net/http" {
			continue
		}
		if obj := ip.Scope().Lookup("Handler"); obj != nil {
			if iface, ok := obj.Type().Underlying().(*types.Interface); ok {
				return iface, nil
			}
		}
	}
	return nil, fmt.Errorf("%s does not import net/http: the scan cannot ask whether Server is an http.Handler", taskhttpPath)
}

// returnsServer reports whether the package-level function fn has a *Server (or
// Server) among its results: it builds one, whatever it is called.
func returnsServer(fn *types.Func) bool {
	for r := range fn.Signature().Results().Variables() {
		if isTaskhttpServer(r.Type()) {
			return true
		}
	}
	return false
}

// byPos orders findings by file, line and text.
func byPos(a, b mountUse) int {
	if c := strings.Compare(a.file, b.file); c != 0 {
		return c
	}
	if a.line != b.line {
		return a.line - b.line
	}
	return strings.Compare(a.what, b.what)
}

// mountScan reads the non-test files of pkgs (taskhttp itself excluded) for
// every reference to an exported method of *taskhttp.Server, every read of
// a field holding the server (a store into it is the P7 build, not a read), and
// every reference to a taskhttp function that returns a server (a build: New
// today, and any NewX or MustNew added later). root makes the reported paths
// relative. A struct literal of the server (taskhttp.Server{}) is not counted;
// it cannot be completed outside the package.
func mountScan(root string, pkgs []*packages.Package) (reach, builds []mountUse, err error) {
	server, err := findServer(pkgs)
	if err != nil {
		return nil, nil, err
	}
	methods := serverMethods(server)
	if !methods["Handler"] || !methods["Routes"] {
		return nil, nil, fmt.Errorf("the exported methods read off taskhttp.Server are %v, expected at least Handler and Routes: the type walk is not seeing the type", slices.Sorted(mapKeys(methods)))
	}
	// A Server that is itself an http.Handler is mounted by handing the value to
	// a mux (mux.Handle(path, srv)), which names no method and so is invisible to
	// a scan for method references. The scan cannot tell that from any other use
	// of the value, so it refuses to run rather than pass over a mount.
	iface, err := handlerInterface(server)
	if err != nil {
		return nil, nil, err
	}
	if types.Implements(types.NewPointer(server), iface) || types.Implements(server, iface) {
		return nil, nil, fmt.Errorf("taskhttp.Server implements http.Handler: it can be mounted by passing the value itself, which names no method, and this scan cannot see that; teach the scan to see a Server value used as a handler, then drop this refusal")
	}
	for _, p := range pkgs {
		if p.PkgPath == taskhttpPath {
			continue
		}
		if p.TypesInfo == nil {
			return nil, nil, fmt.Errorf("package %s was loaded without type information: the scan would pass without looking at it", p.PkgPath)
		}
		for _, f := range p.Syntax {
			name := p.Fset.File(f.Pos()).Name()
			if strings.HasSuffix(name, "_test.go") {
				continue
			}
			rel, rerr := filepath.Rel(root, name)
			if rerr != nil {
				rel = name
			}
			rel = filepath.ToSlash(rel)
			at := func(n ast.Node, what string) mountUse {
				return mountUse{file: rel, line: p.Fset.Position(n.Pos()).Line, what: what}
			}
			stored := map[*ast.SelectorExpr]bool{}
			ast.Inspect(f, func(n ast.Node) bool {
				if as, ok := n.(*ast.AssignStmt); ok {
					for _, l := range as.Lhs {
						if sel, ok := ast.Unparen(l).(*ast.SelectorExpr); ok {
							stored[sel] = true
						}
					}
				}
				return true
			})
			ast.Inspect(f, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.Ident:
					fn, ok := p.TypesInfo.Uses[x].(*types.Func)
					if !ok || fn.Pkg() == nil || fn.Pkg().Path() != taskhttpPath {
						return true
					}
					fn = fn.Origin()
					recv := fn.Signature().Recv()
					switch {
					case recv == nil && returnsServer(fn):
						builds = append(builds, at(x, "references taskhttp."+fn.Name()+", which returns a server"))
					case recv != nil && isTaskhttpServer(recv.Type()) && methods[fn.Name()]:
						reach = append(reach, at(x, "references (*taskhttp.Server)."+fn.Name()))
					}
				case *ast.SelectorExpr:
					if sel := p.TypesInfo.Selections[x]; sel != nil && sel.Kind() == types.FieldVal &&
						isTaskhttpServer(sel.Type()) && !stored[x] {
						reach = append(reach, at(x, "reads the field "+x.Sel.Name+" holding the *taskhttp.Server"))
					}
				}
				return true
			})
		}
	}
	slices.SortFunc(reach, byPos)
	slices.SortFunc(builds, byPos)
	return reach, builds, nil
}

func mapKeys(m map[string]bool) func(yield func(string) bool) {
	return func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

// coreTagSets are the (GOOS, CGO, tags) combinations CI and goreleaser build
// (archtest.TagSets) that include core's packages. A file behind a build tag is
// compiled by some of them and invisible to the others, so the scan runs over
// every one: a route read behind a tag is as live as one in a plain file. A set
// restricted to a package directory core does not have (the Windows mTLS bridge
// lives in the root module) is not core's and is the one thing left out.
func coreTagSets(root string) []archtest.TagSet {
	var out []archtest.TagSet
	for _, set := range archtest.TagSets() {
		if set.Patterns != nil && !slices.ContainsFunc(set.Patterns, func(pat string) bool {
			fi, err := os.Stat(filepath.Join(root, filepath.FromSlash(strings.TrimSuffix(strings.TrimPrefix(pat, "./"), "/..."))))
			return err == nil && fi.IsDir()
		}) {
			continue
		}
		out = append(out, set)
	}
	return out
}

// embedMissing matches the package error of an embed pattern with no file. It is
// anchored as archtest's own (load.go) is: the whole message, so a package error
// that merely mentions the phrase is not tolerated as a missing build output.
var embedMissing = regexp.MustCompile(`^pattern (?:all:)?(\S+): no matching files found$`)

// toleratedEmbedErrors are the missing build outputs core commits as allowed to
// be absent in a source tree (archtest.EmbedOutputsFile): an image-tag package
// embeds a built frontend that a test checkout has not built.
func toleratedEmbedErrors(root string) ([]string, error) {
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(archtest.EmbedOutputsFile)))
	if err != nil {
		return nil, err
	}
	var out []string
	for line := range strings.SplitSeq(string(b), "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			out = append(out, strings.TrimPrefix(line, "./"))
		}
	}
	return out, nil
}

// loadCore type-checks the packages patterns name under the module at root, for
// one tag set, non-test files only. overlay, when non-nil, replaces or adds
// files (the regression probes below). It fails closed: any load or type error
// is an error, never a skip; the one exception is the missing build output core
// lists as allowed to be absent, which is the same error archtest.Load tolerates.
func loadCore(root string, set archtest.TagSet, overlay map[string][]byte, patterns ...string) ([]*packages.Package, error) {
	cfg := &packages.Config{
		Dir:     root,
		Overlay: overlay,
		Env:     os.Environ(),
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedImports |
			packages.NeedTypes | packages.NeedSyntax | packages.NeedTypesInfo,
	}
	if set.GOOS != "" {
		cfg.Env = append(cfg.Env, "GOOS="+set.GOOS)
	}
	if set.CGOEnabled != "" {
		cfg.Env = append(cfg.Env, "CGO_ENABLED="+set.CGOEnabled)
	}
	if len(set.Tags) > 0 {
		cfg.BuildFlags = []string{"-tags", strings.Join(set.Tags, ",")}
	}
	if set.Patterns != nil && len(patterns) == 1 && patterns[0] == "./..." {
		patterns = set.Patterns
	}
	pkgs, err := typedload.Load(cfg, patterns...)
	if err != nil {
		return nil, fmt.Errorf("tag set %s: %w", set.Name, err)
	}
	outputs, err := toleratedEmbedErrors(root)
	if err != nil {
		return nil, fmt.Errorf("tag set %s: %w", set.Name, err)
	}
	var errs []string
	for _, p := range pkgs {
		for _, e := range p.Errors {
			if m := embedMissing.FindStringSubmatch(e.Msg); m != nil && embedOutputListed(root, p, m[1], outputs) {
				continue
			}
			errs = append(errs, e.Error())
		}
	}
	if len(errs) > 0 {
		return nil, fmt.Errorf("tag set %s: %d package error(s):\n  %s", set.Name, len(errs), strings.Join(errs, "\n  "))
	}
	if len(pkgs) == 0 {
		return nil, fmt.Errorf("tag set %s: no package matched %v", set.Name, patterns)
	}
	return pkgs, nil
}

// embedOutputListed reports whether pattern, an embed pattern of p, names (or
// lies under) one of the listed build outputs, module-relative.
func embedOutputListed(root string, p *packages.Package, pattern string, outputs []string) bool {
	if len(p.GoFiles) == 0 {
		return false
	}
	rel, err := filepath.Rel(root, filepath.Dir(p.GoFiles[0]))
	if err != nil {
		return false
	}
	norm := filepath.ToSlash(filepath.Clean(filepath.Join(rel, filepath.FromSlash(pattern))))
	return slices.ContainsFunc(outputs, func(o string) bool { return norm == o || strings.HasPrefix(norm, o+"/") })
}

// scanCore is the whole check's input: the scan of core's non-test packages
// (patterns) over every tag set in sets, the findings unioned and deduplicated
// by position (a plain file is seen by every set). A set that selects the same
// core files as an earlier one is not loaded again (archtest.DistinctTagSets).
// Any set that does not load fails the scan.
//
// Not covered, and documented rather than hidden: a *taskhttp.Server passed or
// returned whole (an escape that needs data-flow analysis, not a reference to
// one of its methods), and a route read through reflection.
func scanCore(root string, overlay map[string][]byte, sets []archtest.TagSet, patterns ...string) (reach, builds []mountUse, err error) {
	if len(sets) == 0 {
		return nil, nil, fmt.Errorf("no tag set: the scan would pass without looking")
	}
	if overlay == nil { // go list does not see an overlay's files, which may be tagged
		if sets, err = archtest.DistinctTagSets(root, sets); err != nil {
			return nil, nil, err
		}
	}
	seenReach, seenBuild := map[mountUse]bool{}, map[mountUse]bool{}
	for _, set := range sets {
		pkgs, err := loadCore(root, set, overlay, patterns...)
		if err != nil {
			return nil, nil, err
		}
		r, b, err := mountScan(root, pkgs)
		if err != nil {
			return nil, nil, fmt.Errorf("tag set %s: %w", set.Name, err)
		}
		for _, u := range r {
			if !seenReach[u] {
				seenReach[u] = true
				reach = append(reach, u)
			}
		}
		for _, u := range b {
			if !seenBuild[u] {
				seenBuild[u] = true
				builds = append(builds, u)
			}
		}
	}
	slices.SortFunc(reach, byPos)
	slices.SortFunc(builds, byPos)
	return reach, builds, nil
}

// coreRoot is core's module root: two directories above this package.
func coreRoot(t testing.TB) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Clean(filepath.Join(wd, "..", ".."))
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("core's go.mod is not at %s: %v", root, err)
	}
	return root
}

// anyCellWiderUntil5077 reports whether some cell of the parity table is wider
// than HEAD. None is: M1 (#5077) is in the tree, run control needs Perms.Manage
// and mayCancel has no own-run arm, so the parity table's exemptions are gone
// and the routes may mount (F5-18 step 5 deletes this guard with the mount).
func anyCellWiderUntil5077() bool { return false }

// mountCondition is the rule over its two inputs: reach is what makes the
// routes live (see mountScan), wider is anyCellWiderUntil5077.
func mountCondition(reach []mountUse, builds []mountUse, wider bool) error {
	if wider && len(reach) > 0 {
		return fmt.Errorf("the task routes are mounted (non-test core code reaches the taskhttp.Server's routes: %v) while widerUntil5077 still lists cells where core is wider than HEAD: #5077 removes mayCancel's own-run arm first, then widerUntil5077 is deleted, then the mount", reach)
	}
	if wider && len(builds) > 1 {
		return fmt.Errorf("a second taskhttp.Server is built (%v; only %s builds one) while widerUntil5077 still lists cells where core is wider than HEAD: a server built anywhere else can be mounted without this guard seeing a read of kernelTasks.server; #5077 removes mayCancel's own-run arm first, then widerUntil5077 is deleted, then the mount", builds, p7Build)
	}
	return nil
}

// TestMountWaitsFor5077 pins the condition over the real core packages, under
// every build-tag set core is built with (coreTagSets). Escape analysis (a
// *taskhttp.Server handed on whole) and reflection are not covered.
func TestMountWaitsFor5077(t *testing.T) {
	root := coreRoot(t)
	reach, builds, err := scanCore(root, nil, coreTagSets(root), "./...")
	if err != nil {
		t.Fatalf("scanning core for the task routes' mount: %v", err)
	}
	if len(builds) == 0 || builds[0].file != p7Build {
		t.Fatalf("the scan met taskhttp.New at %v, not at %s: it would pass without looking at the P7 build", builds, p7Build)
	}
	if err := mountCondition(reach, builds, anyCellWiderUntil5077()); err != nil {
		t.Fatal(err)
	}
}

// TestMountCondition_FailsWhileWider: the rule goes red for a mounted route set
// or a second server with a wider cell, and only then.
func TestMountCondition_FailsWhileWider(t *testing.T) {
	one := []mountUse{{p7Build, 412, "references taskhttp.New"}}
	two := append(slices.Clone(one), mountUse{"app/x.go", 3, "references taskhttp.New"})
	read := []mountUse{{"kernel/http.go", 9, "references (*taskhttp.Server).Handler"}}
	for name, c := range map[string]struct {
		reach, builds []mountUse
		wider         bool
		wantErr       bool
	}{
		"dark, still wider":      {nil, one, true, false},
		"dark, not wider":        {nil, one, false, false},
		"mounted, not wider":     {read, one, false, false},
		"mounted, wider":         {read, one, true, true},
		"second server, wider":   {nil, two, true, true},
		"second server, aligned": {nil, two, false, false},
	} {
		if err := mountCondition(c.reach, c.builds, c.wider); (err != nil) != c.wantErr {
			t.Errorf("%s: err = %v, want error %v", name, err, c.wantErr)
		}
	}
}

// TestMountScan_SeesEverySpelling: probe files, added to the kernel package as
// an overlay (nothing on disk), are each seen by the scan, and the P7 build
// alone is not. The probes are the spellings that got past the earlier,
// lexical scan.
func TestMountScan_SeesEverySpelling(t *testing.T) {
	root := coreRoot(t)
	probe := func(body string) []byte {
		return []byte("package kernel\n\nimport \"" + taskhttpPath + "\"\n\nvar _ = taskhttp.Deps{}\n\n" + body)
	}
	dir := filepath.Join(root, "kernel")
	over := map[string][]byte{
		filepath.Join(dir, "zz_probe_call_local.go"):   probe("func probeCallLocal(srv *taskhttp.Server) { _ = srv.Handler() }\n"),
		filepath.Join(dir, "zz_probe_method_value.go"): probe("func probeMethodValue(srv *taskhttp.Server) { h := srv.Handler; _ = h }\n"),
		filepath.Join(dir, "zz_probe_method_expr.go"):  probe("var probeMethodExpr = (*taskhttp.Server).Routes\n"),
		filepath.Join(dir, "zz_probe_field_call.go"):   probe("func probeFieldCall(kt *kernelTasks) { _ = kt.server.Handler() }\n"),
		filepath.Join(dir, "zz_probe_field_read.go"):   probe("func probeFieldRead(kt *kernelTasks) bool { return kt.server != nil }\n"),
		filepath.Join(dir, "zz_probe_second_new.go"):   probe("func probeSecondNew() { _, _ = taskhttp.New(taskhttp.Deps{}) }\n"),
		filepath.Join(dir, "zz_probe_embedded.go"): probe("type probeEmbeds struct{ *taskhttp.Server }\n\n" +
			"func probeEmbedded(p probeEmbeds) { _ = p.Handler() }\n"),
		filepath.Join(dir, "zz_probe_store.go"): probe("func probeStore(kt *kernelTasks, srv *taskhttp.Server) { kt.server = srv }\n"),
	}
	// Probes that need the taskhttp package to have another way in: a method that
	// takes the mux to mount on (called with the server as receiver, no result
	// involved), and a constructor that is not called New. Each is added to
	// taskhttp as an overlay, with a caller in kernel.
	over[filepath.Join(root, "internal", "taskhttp", "zz_probe_api.go")] = []byte("package taskhttp\n\nimport \"net/http\"\n\n" +
		"func (s *Server) MountOn(mux *http.ServeMux) { mux.Handle(\"/\", s.Handler()) }\n\n" +
		"func MustNewProbe() *Server { return nil }\n")
	over[filepath.Join(dir, "zz_probe_param_mount.go")] = []byte("package kernel\n\nimport (\n\t\"net/http\"\n\n\t\"" + taskhttpPath + "\"\n)\n\n" +
		"func probeParamMount(srv *taskhttp.Server, mux *http.ServeMux) { srv.MountOn(mux) }\n")
	over[filepath.Join(dir, "zz_probe_must_new.go")] = probe("func probeMustNew() { _ = taskhttp.MustNewProbe() }\n")
	reach, builds, err := scanCore(root, over, archtest.DefaultTagSet(), "./kernel", "./internal/taskhttp")
	if err != nil {
		t.Fatal(err)
	}
	inReach := func(file string) bool {
		return slices.ContainsFunc(reach, func(u mountUse) bool { return u.file == "kernel/"+file })
	}
	inBuilds := func(file string) bool {
		return slices.ContainsFunc(builds, func(u mountUse) bool { return u.file == "kernel/"+file })
	}
	for _, f := range []string{"zz_probe_call_local.go", "zz_probe_method_value.go", "zz_probe_method_expr.go",
		"zz_probe_field_call.go", "zz_probe_field_read.go", "zz_probe_embedded.go", "zz_probe_param_mount.go"} {
		if !inReach(f) {
			t.Errorf("%s reaches the routes and the scan did not see it (reach: %v)", f, reach)
		}
	}
	for _, f := range []string{"zz_probe_second_new.go", "zz_probe_must_new.go"} {
		if !inBuilds(f) {
			t.Errorf("a second server built in %s was not seen (builds: %v)", f, builds)
		}
	}
	if inReach("zz_probe_store.go") || inReach("zz_probe_second_new.go") || inReach("zz_probe_must_new.go") || inReach("tasks.go") {
		t.Errorf("a store into the field, a build, or the P7 build alone counts as reaching the routes (reach: %v)", reach)
	}
	if !inBuilds("tasks.go") {
		t.Errorf("the P7 build in tasks.go was not seen (builds: %v)", builds)
	}
}

// TestRouteMethods_DerivedFromTheType: the exported methods of *taskhttp.Server
// are read off the type and pinned by name (wantServerMethods). The scan counts
// every one as a mount path, so a method added later is not missed, but how it
// mounts may need a probe the scan was not written with (a ServeHTTP, a method
// taking a mux), so a new method fails here until it is reviewed.
func TestRouteMethods_DerivedFromTheType(t *testing.T) {
	root := coreRoot(t)
	pkgs, err := loadCore(root, archtest.TagSet{Name: "default"}, nil, "./internal/taskhttp")
	if err != nil {
		t.Fatal(err)
	}
	server, err := findServer(pkgs)
	if err != nil {
		t.Fatal(err)
	}
	if err := pinnedMethods(server); err != nil {
		t.Error(err)
	}
}

// TestMountScan_RefusesWhatItCannotSee: the scan fails closed on a taskhttp it
// cannot judge, instead of passing over it. Each case is an overlay on the
// taskhttp package itself (nothing on disk).
func TestMountScan_RefusesWhatItCannotSee(t *testing.T) {
	root := coreRoot(t)
	taskhttpDir := filepath.Join(root, "internal", "taskhttp")
	probe := func(body string) map[string][]byte {
		return map[string][]byte{
			filepath.Join(taskhttpDir, "zz_probe.go"): []byte("package taskhttp\n\nimport \"net/http\"\n\nvar _ http.Handler\n\n" + body),
		}
	}

	// A ServeHTTP method makes the Server an http.Handler: mux.Handle(p, srv)
	// mounts it with no method named.
	over := probe("func (s *Server) ServeHTTP(http.ResponseWriter, *http.Request) {}\n")
	if _, _, err := scanCore(root, over, archtest.DefaultTagSet(), "./internal/taskhttp"); err == nil {
		t.Error("a ServeHTTP method on taskhttp.Server made it an http.Handler and the scan did not refuse")
	} else if !strings.Contains(err.Error(), "implements http.Handler") {
		t.Errorf("the ServeHTTP probe failed for another reason: %v", err)
	}

	// An exported method added without a pin update breaks the pin, which is the
	// review gate: a ServeHTTP, and a method that takes the mux to mount on.
	for name, body := range map[string]string{
		"ServeHTTP": "func (s *Server) ServeHTTP(http.ResponseWriter, *http.Request) {}\n",
		"MountOn":   "func (s *Server) MountOn(mux *http.ServeMux) {}\n",
	} {
		pkgs, err := loadCore(root, archtest.TagSet{Name: "default"}, probe(body), "./internal/taskhttp")
		if err != nil {
			t.Fatal(err)
		}
		server, err := findServer(pkgs)
		if err != nil {
			t.Fatal(err)
		}
		if pinnedMethods(server) == nil {
			t.Errorf("an exported method %s was added to taskhttp.Server and the pin did not fail", name)
		}
	}

	// A taskhttp package with no Server is a designed failure, not a nil dereference.
	noServer := map[string][]byte{}
	entries, err := os.ReadDir(taskhttpDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".go") && !strings.HasSuffix(e.Name(), "_test.go") {
			noServer[filepath.Join(taskhttpDir, e.Name())] = []byte("package taskhttp\n")
		}
	}
	if _, _, err := scanCore(root, noServer, archtest.DefaultTagSet(), "./internal/taskhttp"); err == nil || !strings.Contains(err.Error(), "declares no Server") {
		t.Errorf("a taskhttp with no Server: err = %v, want the designed refusal", err)
	}
}

// TestEmbedMissing_IsAnchored: only a package error that is exactly an embed
// pattern with no file names a missing build output.
func TestEmbedMissing_IsAnchored(t *testing.T) {
	for msg, want := range map[string]string{
		"pattern all:web/dist: no matching files found":               "web/dist",
		"pattern web/dist: no matching files found":                   "web/dist",
		"x.go:3:12: pattern web/dist: no matching files found":        "",
		"pattern web/dist: no matching files found, and more":         "",
		"could not import: pattern web/dist: no matching files found": "",
	} {
		got := ""
		if m := embedMissing.FindStringSubmatch(msg); m != nil {
			got = m[1]
		}
		if got != want {
			t.Errorf("embedMissing on %q = %q, want %q", msg, got, want)
		}
	}
}

// TestMountScan_SeesATagGatedRead: a read behind a build tag that only some tag
// sets compile is seen by the scan over core's tag sets, and is invisible to the
// default set alone (the control that shows the tag loop is what finds it).
func TestMountScan_SeesATagGatedRead(t *testing.T) {
	root := coreRoot(t)
	over := map[string][]byte{
		filepath.Join(root, "kernel", "zz_probe_tagged.go"): []byte("//go:build bench\n\npackage kernel\n\n" +
			"import \"" + taskhttpPath + "\"\n\nfunc probeTagged(srv *taskhttp.Server) { _ = srv.Handler() }\n"),
	}
	seen := func(sets []archtest.TagSet) bool {
		reach, _, err := scanCore(root, over, sets, "./kernel", "./internal/taskhttp")
		if err != nil {
			t.Fatal(err)
		}
		return slices.ContainsFunc(reach, func(u mountUse) bool { return u.file == "kernel/zz_probe_tagged.go" })
	}
	if seen(archtest.DefaultTagSet()) {
		t.Error("the default tag set compiled a file constrained to the bench tag: the probe is not tag-gated")
	}
	// The sets that select the same files as another add nothing but load time;
	// the probe's file is an overlay, so its own set is added back by its tag.
	sets, err := archtest.DistinctTagSets(root, coreTagSets(root))
	if err != nil {
		t.Fatal(err)
	}
	for _, set := range coreTagSets(root) {
		if slices.Contains(set.Tags, "bench") {
			sets = append(sets, set)
		}
	}
	if !seen(sets) {
		t.Error("a route read behind the bench tag was not seen by the scan over core's tag sets")
	}
}
