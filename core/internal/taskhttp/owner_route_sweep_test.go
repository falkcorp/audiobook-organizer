// file: core/internal/taskhttp/owner_route_sweep_test.go
// version: 0.1.0
// guid: a1cfd66b-071e-421a-ba17-ac05c0a47867
// last-edited: 2026-11-28

package taskhttp

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"unicode"
)

// actorDerivedWords mark a params field that carries who is asking or what they
// may do: the data a caller must not be able to write through the generic start
// (POST /definitions/{kind}/runs), because the run would read it as the truth.
// A word matches a field name or json tag that contains it (the words in
// wholeWordOnly match a whole word only).
var actorDerivedWords = []string{"actor", "perm", "scope", "role", "principal", "user", "owner", "requester", "credential", "token", "grant", "subject",
	"requested", "createdby", "created_by", "startedby", "started_by", "initiator", "submit",
	"caller", "viewer", "identity", "account", "session", "who"}

// wholeWordOnly are the words too short to match inside another word ("who" is
// in "whole", "whose" and "show"): a field name or tag is split into camelCase
// and snake_case words and these must equal one of them.
var wholeWordOnly = []string{"who"}

// ownerRouteOnlyForParams are the core params types with such a field, each
// with why the generic start cannot hand it caller-written data. Every one must
// be OwnerRouteOnly in its definition or carry an entry in ignoresCallerCopy.
// A new core kind whose params look like these fails here until it is listed.
var ownerRouteOnlyForParams = map[string]string{
	"health/diagnostics.ExportParams": "ActorID and Perms are stamped by the diagnostics route from the request's own principal (PermsOf); the kind is OwnerRouteOnly so the generic start cannot supply them",
}

// ignoresCallerCopy are the core params types with such a field whose run
// ignores the caller's copy and reads the stamped actor instead. None today.
var ignoresCallerCopy = map[string]string{}

// uninspectableOK are the params types, or types nested in one, the scan
// cannot read (no struct to walk), each with why nothing in it can carry an
// actor. The key is "<params key>: <what the scan could not read>". None today.
var uninspectableOK = map[string]string{}

// expectedDefinitionLiterals is the exact number of tasks.TaskSpec, BatchSpec
// and FixerSpec literals the scan reads under core/, outside tests and the tasks
// package. A scan that quietly stopped finding kinds would pass an empty sweep;
// a new kind moves this number and so lands in front of a reviewer.
const expectedDefinitionLiterals = 22

type paramsUse struct {
	key            string // "<dir relative to core>.<Type>"
	pos            string
	flagged        []string // the field paths that look actor-derived
	opaque         []string // what the scan could not read
	ownerRouteOnly bool
	permsLiteral   bool // Perms was an inline literal the scan could read
}

// TestOwnerRouteOnly_EveryCoreKindWithActorDerivedParams reads every core task
// definition (a tasks.TaskSpec, BatchSpec or FixerSpec literal outside tests and
// the tasks package itself) and its params struct, walking nested and embedded
// struct types through the package and through the core packages it imports. A
// kind whose params carry a field named for an actor, a permission, a scope, a
// role, a principal, a user, an owner, a caller, a viewer, an identity, an
// account, a session or a "who" must be OwnerRouteOnly (so only its own route
// starts it) or be listed as one that ignores the caller's copy. A params type
// the scan cannot read fails too, unless uninspectableOK lists it. Today
// core.diagnostics.export is the one kind with such a field.
func TestOwnerRouteOnly_EveryCoreKindWithActorDerivedParams(t *testing.T) {
	wd, err := os.Getwd() // not runtime.Caller: CI builds with -trimpath
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(wd, "..", "..") // core/
	pk := parseCore(t, root)
	uses, scanned := pk.scan("github.com/falkcorp/mediacore")
	if !checkScanCount(t, scanned, expectedDefinitionLiterals) {
		t.FailNow()
	}
	t.Logf("scanned %d definition literals", scanned)
	checkUses(t, uses, coreRules())
}

// reporter is what checkUses needs of a *testing.T, so the cells below can run
// it against a recorder and see it fail.
type reporter interface {
	Helper()
	Errorf(format string, args ...any)
}

// checkScanCount reports whether the scan read exactly want definition literals.
func checkScanCount(t reporter, scanned, want int) bool {
	t.Helper()
	if scanned != want {
		t.Errorf("the scan read %d definition literals, want exactly %d: a kind was added or removed, or the scan stopped finding them", scanned, want)
		return false
	}
	return true
}

// sweepRules are the reviewed lists a scan is held to.
type sweepRules struct {
	ownerRouteOnly, ignoresCopy, uninspectable map[string]string
}

// coreRules are core's own lists.
func coreRules() sweepRules {
	return sweepRules{ownerRouteOnly: ownerRouteOnlyForParams, ignoresCopy: ignoresCallerCopy, uninspectable: uninspectableOK}
}

// checkUses applies the sweep's rule to what a scan read.
func checkUses(t reporter, uses []paramsUse, r sweepRules) {
	t.Helper()
	flagged := map[string]paramsUse{}
	seenOpaque := map[string]bool{}
	for _, u := range uses {
		if len(u.flagged) > 0 {
			flagged[u.key] = u
		}
		for _, o := range u.opaque {
			k := u.key + ": " + o
			seenOpaque[k] = true
			if _, ok := r.uninspectable[k]; !ok {
				t.Errorf("%s (%s): the scan cannot read %s, so it cannot tell whether it carries an actor. Give the params a plain struct, or list it in uninspectableOK with the reason", u.key, u.pos, o)
			}
		}
	}
	var keys []string
	for k := range flagged {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		u := flagged[k]
		_, listedOwner := r.ownerRouteOnly[k]
		_, listedIgnore := r.ignoresCopy[k]
		switch {
		case !listedOwner && !listedIgnore:
			t.Errorf("%s (%s) carries %v: a caller could write it through the generic start. Make the kind OwnerRouteOnly, or make the run ignore the caller's copy, and list it in this test with the reason", k, u.pos, u.flagged)
		case listedOwner && !u.ownerRouteOnly:
			t.Errorf("%s (%s) is listed as OwnerRouteOnly but its definition sets no OwnerRouteOnly reason (Perms literal read: %v)", k, u.pos, u.permsLiteral)
		}
	}
	for _, listed := range []map[string]string{r.ownerRouteOnly, r.ignoresCopy} {
		for k := range listed {
			if _, ok := flagged[k]; !ok {
				t.Errorf("%s is listed here but no core definition has it with an actor-derived field: drop the entry or fix the scan", k)
			}
		}
	}
	for k := range r.uninspectable {
		if !seenOpaque[k] {
			t.Errorf("uninspectableOK lists %q but the scan reads it fine now: drop the entry", k)
		}
	}
}

// words splits a name or a json tag into its lower-case camelCase and
// snake_case words.
func words(s string) []string {
	var out []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			out = append(out, strings.ToLower(string(cur)))
			cur = cur[:0]
		}
	}
	rs := []rune(s)
	for i, r := range rs {
		switch {
		case !unicode.IsLetter(r) && !unicode.IsDigit(r):
			flush()
		case unicode.IsUpper(r) && i > 0 && (unicode.IsLower(rs[i-1]) || (i+1 < len(rs) && unicode.IsLower(rs[i+1]))):
			flush()
			cur = append(cur, r)
		default:
			cur = append(cur, r)
		}
	}
	flush()
	return out
}

func looksActorDerived(name, tag string) bool {
	hay := strings.ToLower(name + " " + tag)
	ws := append(words(name), words(tag)...)
	for _, w := range actorDerivedWords {
		if slices.Contains(wholeWordOnly, w) {
			if slices.Contains(ws, w) {
				return true
			}
			continue
		}
		if strings.Contains(hay, w) {
			return true
		}
	}
	return false
}

// declared is a named type declaration the scan can walk from.
type declared struct {
	expr ast.Expr
	file *ast.File
}

type corePkg struct {
	name  string
	files []*ast.File
	types map[string]declared
}

// corePkgs is every parsed non-test package of core, by dir relative to core.
type corePkgs struct {
	pkgs map[string]*corePkg
	fset *token.FileSet
	// literalDirs are the dirs whose definition literals the sweep reads: every
	// dir but core/tasks, the framework (its taskstest kit builds throwaway kinds).
	skipLiterals func(dir string) bool
}

func parseCore(t *testing.T, root string) *corePkgs {
	t.Helper()
	pk := &corePkgs{pkgs: map[string]*corePkg{}, fset: token.NewFileSet(), skipLiterals: func(dir string) bool {
		return dir == "tasks" || strings.HasPrefix(dir, "tasks"+string(filepath.Separator))
	}}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		f, err := parser.ParseFile(pk.fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		pk.add(filepath.Dir(rel), f)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return pk
}

// add records one parsed file of dir.
func (pk *corePkgs) add(dir string, f *ast.File) {
	p := pk.pkgs[dir]
	if p == nil {
		p = &corePkg{name: f.Name.Name, types: map[string]declared{}}
		pk.pkgs[dir] = p
	}
	p.files = append(p.files, f)
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.TYPE {
			continue
		}
		for _, sp := range gd.Specs {
			ts := sp.(*ast.TypeSpec)
			p.types[ts.Name.Name] = declared{expr: ts.Type, file: f}
		}
	}
}

// predeclared are the builtin types a field may name; none can hold an actor.
var predeclared = []string{"string", "bool", "byte", "rune", "int", "int8", "int16", "int32", "int64", "uint", "uint8", "uint16",
	"uint32", "uint64", "uintptr", "float32", "float64", "complex64", "complex128"}

// walker reads one params type: the flagged field paths and what it could not read.
type walker struct {
	pk      *corePkgs
	module  string
	visited map[string]bool
	flagged []string
	opaque  []string
}

// importFor resolves the package name a selector uses in file to the import path.
func (w *walker) importFor(file *ast.File, name string) (string, bool) {
	for _, im := range file.Imports {
		path, _ := strconv.Unquote(im.Path.Value)
		have := filepath.Base(path)
		if im.Name != nil {
			have = im.Name.Name
		} else if rel, ok := strings.CutPrefix(path, w.module+"/"); ok {
			if p := w.pk.pkgs[filepath.FromSlash(rel)]; p != nil {
				have = p.name
			}
		}
		if have == name {
			return path, true
		}
	}
	return "", false
}

// walkType reads the type expression e, found at path in a struct of dir/file.
func (w *walker) walkType(dir string, file *ast.File, e ast.Expr, path string) {
	switch x := e.(type) {
	case *ast.Ident:
		if slices.Contains(predeclared, x.Name) {
			return
		}
		w.walkNamed(dir, x.Name, path)
	case *ast.StarExpr:
		w.walkType(dir, file, x.X, path)
	case *ast.ParenExpr:
		w.walkType(dir, file, x.X, path)
	case *ast.ArrayType:
		w.walkType(dir, file, x.Elt, path)
	case *ast.Ellipsis:
		w.walkType(dir, file, x.Elt, path)
	case *ast.MapType:
		w.walkType(dir, file, x.Key, path)
		w.walkType(dir, file, x.Value, path)
	case *ast.StructType:
		w.walkStruct(dir, file, x, path)
	case *ast.SelectorExpr:
		pkgID, ok := x.X.(*ast.Ident)
		if !ok {
			w.opaque = append(w.opaque, path+" (a selector on a non-package)")
			return
		}
		imp, ok := w.importFor(file, pkgID.Name)
		switch {
		case !ok:
			w.opaque = append(w.opaque, path+" ("+pkgID.Name+"."+x.Sel.Name+", an import the scan cannot resolve)")
		case strings.HasPrefix(imp, w.module+"/"):
			target := filepath.FromSlash(strings.TrimPrefix(imp, w.module+"/"))
			if _, ok := w.pk.pkgs[target]; !ok {
				w.opaque = append(w.opaque, path+" ("+imp+"."+x.Sel.Name+", a core package the scan did not read)")
				return
			}
			w.walkNamed(target, x.Sel.Name, path)
		case !strings.Contains(strings.SplitN(imp, "/", 2)[0], "."):
			// The standard library: time.Time, json.RawMessage and the like hold
			// no caller identity a params field would name.
		default:
			w.opaque = append(w.opaque, path+" ("+imp+"."+x.Sel.Name+", a type outside core)")
		}
	case *ast.InterfaceType:
		w.opaque = append(w.opaque, path+" (an interface)")
	default:
		w.opaque = append(w.opaque, path+" ("+describe(e)+")")
	}
}

// describe names a type expression the scan has no rule for.
func describe(e ast.Expr) string {
	switch e.(type) {
	case *ast.FuncType:
		return "a func"
	case *ast.ChanType:
		return "a chan"
	}
	return "an unreadable type"
}

// walkNamed follows the named type name of dir.
func (w *walker) walkNamed(dir, name, path string) {
	p := w.pk.pkgs[dir]
	if p == nil {
		w.opaque = append(w.opaque, path+" ("+name+")")
		return
	}
	key := dir + "." + name
	if w.visited[key] {
		return
	}
	d, ok := p.types[name]
	if !ok {
		w.opaque = append(w.opaque, path+" ("+key+", no declaration found)")
		return
	}
	w.visited[key] = true
	w.walkType(dir, d.file, d.expr, path)
}

func (w *walker) walkStruct(dir string, file *ast.File, st *ast.StructType, path string) {
	for _, fl := range st.Fields.List {
		tag := ""
		if fl.Tag != nil {
			tag = fl.Tag.Value
		}
		names := []string{""}
		embedded := len(fl.Names) == 0
		if !embedded {
			names = names[:0]
			for _, n := range fl.Names {
				names = append(names, n.Name)
			}
		} else {
			names = []string{embeddedName(fl.Type)}
		}
		for _, nm := range names {
			sub := nm
			if path != "" {
				sub = path + "." + nm
			}
			if looksActorDerived(nm, tag) {
				w.flagged = append(w.flagged, sub)
			}
			w.walkType(dir, file, fl.Type, sub)
		}
	}
}

func embeddedName(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.StarExpr:
		return embeddedName(x.X)
	case *ast.SelectorExpr:
		return x.Sel.Name
	case *ast.IndexExpr:
		return embeddedName(x.X)
	}
	return ""
}

// paramsOf reads the params type expression of a definition literal found in
// dir/file: its key ("<dir>.<Type>" of the type's own package), what it flags
// and what it could not read.
func (pk *corePkgs) paramsOf(module, dir string, file *ast.File, e ast.Expr) (key string, flagged, opaque []string) {
	w := &walker{pk: pk, module: module, visited: map[string]bool{}}
	switch pt := e.(type) {
	case *ast.Ident:
		if pt.Name == "any" {
			return dir + ".any", nil, nil
		}
		key = dir + "." + pt.Name
		w.walkNamed(dir, pt.Name, "")
	case *ast.SelectorExpr:
		id, ok := pt.X.(*ast.Ident)
		if !ok {
			return dir + ".<selector>", nil, []string{"the params type (an unreadable selector)"}
		}
		imp, ok := w.importFor(file, id.Name)
		if !ok || !strings.HasPrefix(imp, module+"/") {
			return dir + "." + pt.Sel.Name, nil, []string{"the params type (" + id.Name + "." + pt.Sel.Name + ", outside core)"}
		}
		target := filepath.FromSlash(strings.TrimPrefix(imp, module+"/"))
		key = target + "." + pt.Sel.Name
		w.walkNamed(target, pt.Sel.Name, "")
	case *ast.StructType:
		key = dir + ".<inline>"
		w.walkStruct(dir, file, pt, "")
	default:
		return dir + ".<unreadable>", nil, []string{"the params type (" + describe(e) + ")"}
	}
	return key, w.flagged, w.opaque
}

// scan reads every tasks.TaskSpec, BatchSpec and FixerSpec literal of a dir the
// sweep covers.
func (pk *corePkgs) scan(module string) (uses []paramsUse, scanned int) {
	dirs := make([]string, 0, len(pk.pkgs))
	for d := range pk.pkgs {
		dirs = append(dirs, d)
	}
	slices.Sort(dirs)
	for _, dir := range dirs {
		if pk.skipLiterals(dir) {
			continue
		}
		for _, f := range pk.pkgs[dir].files {
			ast.Inspect(f, func(n ast.Node) bool {
				cl, ok := n.(*ast.CompositeLit)
				if !ok {
					return true
				}
				var x, first ast.Expr
				switch ty := cl.Type.(type) {
				case *ast.IndexListExpr:
					x, first = ty.X, ty.Indices[0]
				case *ast.IndexExpr:
					x, first = ty.X, ty.Index
				default:
					return true
				}
				sel, ok := x.(*ast.SelectorExpr)
				if !ok || !slices.Contains([]string{"TaskSpec", "BatchSpec", "FixerSpec"}, sel.Sel.Name) {
					return true
				}
				if id, ok := sel.X.(*ast.Ident); !ok || id.Name != "tasks" {
					return true
				}
				scanned++
				u := paramsUse{pos: pk.fset.Position(cl.Pos()).String()}
				u.key, u.flagged, u.opaque = pk.paramsOf(module, dir, f, first)
				for _, el := range cl.Elts {
					kv, ok := el.(*ast.KeyValueExpr)
					if !ok {
						continue
					}
					if k, ok := kv.Key.(*ast.Ident); !ok || k.Name != "Perms" {
						continue
					}
					pl, ok := kv.Value.(*ast.CompositeLit)
					if !ok {
						continue
					}
					u.permsLiteral = true
					for _, pe := range pl.Elts {
						pkv, ok := pe.(*ast.KeyValueExpr)
						if !ok {
							continue
						}
						if k, ok := pkv.Key.(*ast.Ident); ok && k.Name == "OwnerRouteOnly" {
							if bl, ok := pkv.Value.(*ast.BasicLit); !ok || bl.Value != `""` {
								u.ownerRouteOnly = true
							}
						}
					}
				}
				uses = append(uses, u)
				return true
			})
		}
	}
	return uses, scanned
}

// ---- the scan's own cells -----------------------------------------------------

const cellModule = "example.test/mod"

// scanSource scans the in-memory packages (dir -> file name -> source) the way
// the sweep scans core, and returns the uses.
func scanSource(t *testing.T, srcs map[string]map[string]string) []paramsUse {
	t.Helper()
	pk := &corePkgs{pkgs: map[string]*corePkg{}, fset: token.NewFileSet(), skipLiterals: func(string) bool { return false }}
	for dir, files := range srcs {
		for name, src := range files {
			f, err := parser.ParseFile(pk.fset, filepath.Join(dir, name), src, parser.SkipObjectResolution)
			if err != nil {
				t.Fatalf("%s/%s: %v", dir, name, err)
			}
			pk.add(dir, f)
		}
	}
	uses, _ := pk.scan(cellModule)
	return uses
}

// kindSource is one package declaring a definition over params type body.
func kindSource(extraImports, decls string) map[string]map[string]string {
	return map[string]map[string]string{"gotham": {"k.go": "package gotham\n\nimport (\n\t\"" + cellModule + "/tasks\"\n" + extraImports + ")\n\n" +
		decls + "\nvar _ = tasks.Task(\"gotham.patrol\", tasks.TaskSpec[Params, struct{}]{Perms: tasks.Permissions{}})\n"}}
}

// TestOwnerRouteSweep_FieldCells: what the scan flags, how it reaches nested and
// embedded types, and what it will not read.
func TestOwnerRouteSweep_FieldCells(t *testing.T) {
	cases := []struct {
		name    string
		src     map[string]map[string]string
		flagged []string
		opaque  int
	}{
		{"a Caller field", kindSource("", "type Params struct{ Caller string }"), []string{"Caller"}, 0},
		{"a Viewer struct", kindSource("", "type Params struct{ Viewer struct{ ID string } }"), []string{"Viewer"}, 0},
		{"an inline struct hides an Identity", kindSource("", "type Params struct{ Detail struct{ Identity string } }"), []string{"Detail.Identity"}, 0},
		{"a nested named struct hides an Account", kindSource("", "type Params struct{ Meta Inner }\ntype Inner struct{ Account string }"), []string{"Meta.Account"}, 0},
		{"an embedded struct hides a Session", kindSource("", "type Params struct{ Base }\ntype Base struct{ Session string }"), []string{"Base.Session"}, 0},
		{"a pointer to a struct", kindSource("", "type Params struct{ Meta *Inner }\ntype Inner struct{ Account string }"), []string{"Meta.Account"}, 0},
		{"a slice of structs", kindSource("", "type Params struct{ Items []Item }\ntype Item struct{ Identity string }"), []string{"Items.Identity"}, 0},
		{"a map value struct", kindSource("", "type Params struct{ By map[string]Item }\ntype Item struct{ Identity string }"), []string{"By.Identity"}, 0},
		{"a json tag names who", kindSource("", "type Params struct{ N string `json:\"who_asked\"` }"), []string{"N"}, 0},
		{"Who is a whole word", kindSource("", "type Params struct{ Who string }"), []string{"Who"}, 0},
		{"whole and show are not who", kindSource("", "type Params struct{ Whole string; ShowAll bool; Whoever int }"), nil, 0},
		{"a type that names itself ends", kindSource("", "type Params struct{ Next *Params; Plain string }"), nil, 0},
		{"a defined slice type", kindSource("", "type Params struct{ L List }\ntype List []Item\ntype Item struct{ Caller string }"), []string{"L.Caller"}, 0},
		{"the standard library is not opaque", kindSource("\t\"time\"\n\t\"encoding/json\"\n", "type Params struct{ At time.Time; Raw json.RawMessage }"), nil, 0},
		{"a third-party type is opaque", kindSource("\t\"github.com/jackc/pgx\"\n", "type Params struct{ C pgx.Conn }"), nil, 1},
		{"an interface is opaque", kindSource("", "type Params struct{ V interface{ M() } }"), nil, 1},
		{"a func is opaque", kindSource("", "type Params struct{ F func() }"), nil, 1},
		{"an undeclared type is opaque", kindSource("", "type Params struct{ U Missing }"), nil, 1},
		{"a core package type is walked", func() map[string]map[string]string {
			m := kindSource("\t\""+cellModule+"/other\"\n", "type Params struct{ O other.Thing }")
			m["other"] = map[string]string{"o.go": "package other\n\ntype Thing struct{ Principal string }\n"}
			return m
		}(), []string{"O.Principal"}, 0},
		{"a core package type that is missing is opaque", kindSource("\t\""+cellModule+"/absent\"\n", "type Params struct{ O absent.Thing }"), nil, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			uses := scanSource(t, tc.src)
			var u *paramsUse
			for i := range uses {
				if uses[i].key == "gotham.Params" {
					u = &uses[i]
				}
			}
			if u == nil {
				t.Fatalf("the scan did not read the gotham definition: %+v", uses)
			}
			if !slices.Equal(u.flagged, tc.flagged) {
				t.Errorf("flagged %v, want %v", u.flagged, tc.flagged)
			}
			if len(u.opaque) != tc.opaque {
				t.Errorf("opaque %v, want %d", u.opaque, tc.opaque)
			}
		})
	}
}

// TestOwnerRouteSweep_CountIsExact: one more or one fewer literal than pinned fails.
func TestOwnerRouteSweep_CountIsExact(t *testing.T) {
	for _, n := range []int{expectedDefinitionLiterals - 1, expectedDefinitionLiterals + 1, 0} {
		if checkScanCount(&recorder{}, n, expectedDefinitionLiterals) {
			t.Errorf("a scan of %d literals passed the pin of %d", n, expectedDefinitionLiterals)
		}
	}
	if !checkScanCount(&recorder{}, expectedDefinitionLiterals, expectedDefinitionLiterals) {
		t.Error("the pinned count was refused")
	}
}

// TestOwnerRouteSweep_ReadsEverySpecShape: the scan reads a TaskSpec, a
// BatchSpec and a FixerSpec literal, plain or with type arguments.
func TestOwnerRouteSweep_ReadsEverySpecShape(t *testing.T) {
	for _, spec := range []string{"TaskSpec", "BatchSpec", "FixerSpec"} {
		src := map[string]map[string]string{"gotham": {"k.go": "package gotham\n\nimport \"" + cellModule + "/tasks\"\n\n" +
			"type Params struct{ Caller string }\n\nvar _ = tasks." + spec + "[Params, struct{}]{}\nvar _ = tasks." + spec + "[Params]{}\n"}}
		uses := scanSource(t, src)
		if len(uses) != 2 {
			t.Errorf("%s: the scan read %d literals, want 2", spec, len(uses))
			continue
		}
		for _, u := range uses {
			if !slices.Equal(u.flagged, []string{"Caller"}) {
				t.Errorf("%s: flagged %v, want [Caller]", spec, u.flagged)
			}
		}
	}
	// A literal of some other type is not a definition.
	uses := scanSource(t, map[string]map[string]string{"gotham": {"k.go": "package gotham\n\nimport \"" + cellModule + "/tasks\"\n\ntype P struct{ Caller string }\n\nvar _ = tasks.Other[P]{}\n"}})
	if len(uses) != 0 {
		t.Errorf("a tasks.Other literal was read as a definition: %+v", uses)
	}
}

type recorder struct{ errs []string }

func (r *recorder) Helper() {}
func (r *recorder) Errorf(format string, args ...any) {
	r.errs = append(r.errs, strings.TrimSpace(strings.Join(strings.Fields(format), " ")))
}

// TestOwnerRouteSweep_VerdictCells: checkUses fails an unlisted actor-derived
// params type and an unreadable one, and passes an OwnerRouteOnly listed one.
func TestOwnerRouteSweep_VerdictCells(t *testing.T) {
	run := func(u paramsUse) []string {
		r := &recorder{}
		checkUses(r, []paramsUse{u}, sweepRules{})
		return r.errs
	}
	if errs := run(paramsUse{key: "gotham.Params", flagged: []string{"Caller"}}); len(errs) == 0 {
		t.Error("an unlisted params type with a Caller field was accepted")
	}
	if errs := run(paramsUse{key: "gotham.Params", opaque: []string{"V (an interface)"}}); len(errs) == 0 {
		t.Error("an unreadable params type that is not allowlisted was accepted")
	}
	if errs := run(paramsUse{key: "gotham.Params"}); len(errs) != 0 {
		t.Errorf("a clean params type was refused: %v", errs)
	}
	listed := sweepRules{ownerRouteOnly: map[string]string{"gotham.Params": "the route stamps it"}}
	for name, tc := range map[string]struct {
		u    paramsUse
		want bool // an error
	}{
		"listed and OwnerRouteOnly":     {paramsUse{key: "gotham.Params", flagged: []string{"Caller"}, ownerRouteOnly: true}, false},
		"listed but not OwnerRouteOnly": {paramsUse{key: "gotham.Params", flagged: []string{"Caller"}}, true},
		"listed but no longer flagged":  {paramsUse{key: "gotham.Params"}, true},
	} {
		r := &recorder{}
		checkUses(r, []paramsUse{tc.u}, listed)
		if (len(r.errs) > 0) != tc.want {
			t.Errorf("%s: errors %v, want an error: %v", name, r.errs, tc.want)
		}
	}
}
