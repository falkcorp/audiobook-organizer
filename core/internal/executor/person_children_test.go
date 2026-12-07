// file: core/internal/executor/person_children_test.go
// version: 1.0.1
// guid: c4a81e57-3d92-4b06-8f1a-72e5d09b6c13
// last-edited: 2026-12-07

package executor

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
)

// The kinds of the person-started-parent cells. Every one is a kind of module
// gotham, whose system actor holds only gotham:run (systemPerms drops every
// AuthRequired scope), so a child whose Start also asks for core:system.manage or
// core:audit.view (both AuthRequired) is refused by the module reach rule unless
// the person who started the run tree was checked for it.
//
//	gotham.parent    declares plain, sys, audit, mid
//	gotham.mid       declares leaf, leafaudit (a grandchild level)
//	gotham.plain     Start gotham:run
//	gotham.sys       Start gotham:run + core:system.manage
//	gotham.audit     Start gotham:run + core:audit.view
//	gotham.mid       Start gotham:run + core:system.manage
//	gotham.leaf      Start gotham:run + core:system.manage
//	gotham.leafaudit Start gotham:run + core:audit.view
//	gotham.stray     Start gotham:run + core:system.manage, declared by no one
const (
	pcParent    = tasks.Kind("gotham.parent")
	pcMid       = tasks.Kind("gotham.mid")
	pcPlain     = tasks.Kind("gotham.plain")
	pcSys       = tasks.Kind("gotham.sys")
	pcAudit     = tasks.Kind("gotham.audit")
	pcLeaf      = tasks.Kind("gotham.leaf")
	pcLeafAudit = tasks.Kind("gotham.leafaudit")
	pcStray     = tasks.Kind("gotham.stray")
)

// personTree is the fixture: a parent and a mid-level kind whose bodies enqueue a
// fixed list and record each rc.Enqueue's error.
type personTree struct {
	h       *harness
	mu      sync.Mutex
	verdict map[string]error // "<parent>><child>" -> the rc.Enqueue error
}

func (p *personTree) record(parent, child tasks.Kind, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.verdict[string(parent)+">"+string(child)] = err
}

func (p *personTree) of(parent, child tasks.Kind) (error, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	err, ok := p.verdict[string(parent)+">"+string(child)]
	return err, ok
}

func newPersonTree(t *testing.T, edit func(*Options)) *personTree {
	t.Helper()
	p := &personTree{verdict: map[string]error{}}
	need := func(extra ...rbac.Permission) func(*tasks.Common) {
		return func(c *tasks.Common) {
			c.Perms.Start = rbac.AllOf(append([]rbac.Permission{"gotham:run"}, extra...)...)
		}
	}
	enqueuer := func(self tasks.Kind, kinds ...tasks.Kind) func(rc *tasks.RC, _ noParams) (string, error) {
		return func(rc *tasks.RC, _ noParams) (string, error) {
			for _, k := range kinds {
				_, err := rc.Enqueue(k, noParams{})
				p.record(self, k, err)
			}
			return "dispatched", nil
		}
	}
	declares := func(kinds ...tasks.Kind) func(*tasks.Common) {
		return func(c *tasks.Common) { c.Enqueues = kinds }
	}
	ro := func(k tasks.Kind) func(*tasks.Common) { return readOnly(string(k)) }
	p.h = newHarness(t, []tasks.Definition{
		taskDef(string(pcParent), enqueuer(pcParent, pcPlain, pcSys, pcAudit, pcMid, pcStray), ro(pcParent), declares(pcPlain, pcSys, pcAudit, pcMid)),
		taskDef(string(pcMid), enqueuer(pcMid, pcLeaf, pcLeafAudit, pcStray, pcSys), ro(pcMid), need("core:system.manage"), declares(pcLeaf, pcLeafAudit)),
		taskDef(string(pcPlain), okBody, ro(pcPlain)),
		taskDef(string(pcSys), okBody, ro(pcSys), need("core:system.manage")),
		taskDef(string(pcAudit), okBody, ro(pcAudit), need("core:audit.view")),
		taskDef(string(pcLeaf), okBody, ro(pcLeaf), need("core:system.manage")),
		taskDef(string(pcLeafAudit), okBody, ro(pcLeafAudit), need("core:audit.view")),
		taskDef(string(pcStray), okBody, ro(pcStray), need("core:system.manage")),
	}, func(o *Options) {
		withPrincipal(o)
		o.Catalog = catalogWith(t, "gotham:run")
		o.Manifests = []Manifest{{Module: "gotham", Enabled: true}}
		if edit != nil {
			edit(o)
		}
	})
	return p
}

func (p *personTree) kids(of tasks.RunID) map[tasks.Kind]tasks.RunRecord {
	out := map[tasks.Kind]tasks.RunRecord{}
	for _, id := range p.h.children(of) {
		r := p.h.get(id)
		out[r.Kind] = r
	}
	return out
}

func kindsOf(m map[tasks.Kind]tasks.RunRecord) []tasks.Kind {
	var out []tasks.Kind
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// TestChildrenChecked_ARunTreeIsBoundedByItsStarter: the children of a person's
// run are admitted exactly for the kinds the person's own checker holds the Start
// requirement of (at every declared level), the rest are refused with a reason,
// and nothing undeclared is admitted whoever the person is.
func TestChildrenChecked_ARunTreeIsBoundedByItsStarter(t *testing.T) {
	type outcome struct {
		checked    []tasks.Kind
		parentKids []tasks.Kind
		midKids    []tasks.Kind
		// refused is "<parent>><child>" -> a substring the refusal carries.
		refused map[string]string
	}
	cases := []struct {
		name  string
		start func(p *personTree) (tasks.RunRef, error)
		want  outcome
	}{
		{
			// Holds core:system.manage, not core:audit.view: sys, mid and leaf are the
			// person's to start, audit and leafaudit are not.
			name: "holds system.manage, lacks audit.view",
			start: func(p *personTree) (tasks.RunRef, error) {
				return p.h.x.Start(asUser("selina", "gotham:run", "core:system.manage"), pcParent, tasks.StartRequest{Mode: tasks.ModeRequestLive})
			},
			want: outcome{
				checked:    []tasks.Kind{pcLeaf, pcMid, pcPlain, pcSys},
				parentKids: []tasks.Kind{pcMid, pcPlain, pcSys},
				midKids:    []tasks.Kind{pcLeaf},
				refused: map[string]string{
					"gotham.parent>gotham.audit":  "did not hold its start requirement",
					"gotham.parent>gotham.stray":  "system actor does not hold",
					"gotham.mid>gotham.leafaudit": "did not hold its start requirement",
					"gotham.mid>gotham.stray":     "system actor does not hold",
					"gotham.mid>gotham.sys":       "system actor does not hold",
				},
			},
		},
		{
			// Holds neither AuthRequired scope: only the plain child is the person's.
			name: "holds only gotham:run",
			start: func(p *personTree) (tasks.RunRef, error) {
				return p.h.x.Start(asUser("harvey", "gotham:run"), pcParent, tasks.StartRequest{Mode: tasks.ModeRequestLive})
			},
			want: outcome{
				checked:    []tasks.Kind{pcPlain},
				parentKids: []tasks.Kind{pcPlain},
				refused: map[string]string{
					"gotham.parent>gotham.sys":   "did not hold its start requirement",
					"gotham.parent>gotham.audit": "did not hold its start requirement",
					"gotham.parent>gotham.mid":   "did not hold its start requirement",
					"gotham.parent>gotham.stray": "system actor does not hold",
				},
			},
		},
		{
			// Holds every scope: every declared kind at every level, and still not the
			// undeclared stray nor the mid-level run's sibling (declared by the parent,
			// not by the mid-level run).
			name: "holds every scope",
			start: func(p *personTree) (tasks.RunRef, error) {
				return p.h.x.Start(asAll(), pcParent, tasks.StartRequest{Mode: tasks.ModeRequestLive})
			},
			want: outcome{
				checked:    []tasks.Kind{pcAudit, pcLeaf, pcLeafAudit, pcMid, pcPlain, pcSys},
				parentKids: []tasks.Kind{pcAudit, pcMid, pcPlain, pcSys},
				midKids:    []tasks.Kind{pcLeaf, pcLeafAudit},
				refused: map[string]string{
					"gotham.parent>gotham.stray": "system actor does not hold",
					"gotham.mid>gotham.stray":    "system actor does not hold",
					"gotham.mid>gotham.sys":      "system actor does not hold",
				},
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := newPersonTree(t, nil)
			ref, err := c.start(p)
			if err != nil {
				t.Fatalf("start the parent: %v", err)
			}
			p.h.waitState(ref.ID, tasks.StateSucceeded)
			parent := p.h.get(ref.ID)
			if !slices.Equal(parent.ChildrenChecked, c.want.checked) {
				t.Errorf("ChildrenChecked = %v, want %v", parent.ChildrenChecked, c.want.checked)
			}
			kids := p.kids(ref.ID)
			for _, r := range kids {
				p.h.waitState(r.ID, tasks.StateSucceeded)
			}
			if got := kindsOf(kids); !slices.Equal(got, c.want.parentKids) {
				t.Errorf("the parent's children = %v, want %v", got, c.want.parentKids)
			}
			if m, ok := kids[pcMid]; ok {
				// A child inherits its parent's list unchanged, never a list of its own.
				if !slices.Equal(m.ChildrenChecked, c.want.checked) {
					t.Errorf("the mid-level run's ChildrenChecked = %v, want its parent's %v", m.ChildrenChecked, c.want.checked)
				}
				grand := p.kids(m.ID)
				for _, r := range grand {
					p.h.waitState(r.ID, tasks.StateSucceeded)
				}
				if got := kindsOf(grand); !slices.Equal(got, c.want.midKids) {
					t.Errorf("the mid-level run's children = %v, want %v", got, c.want.midKids)
				}
			}
			for key, why := range c.want.refused {
				parentKind, childKind, _ := strings.Cut(key, ">")
				err, ran := p.of(tasks.Kind(parentKind), tasks.Kind(childKind))
				if !ran {
					t.Errorf("%s: the body never tried it", key)
					continue
				}
				if !isErr(err, tasks.ErrNotPermitted) || !strings.Contains(err.Error(), why) || !strings.Contains(err.Error(), childKind) {
					t.Errorf("%s: %v, want tasks.ErrNotPermitted naming %s and containing %q", key, err, childKind, why)
				}
			}
			// Every enqueue the cell expects admitted returned no error.
			admitted := map[string]bool{}
			for _, k := range c.want.parentKids {
				admitted[string(pcParent)+">"+string(k)] = true
			}
			for _, k := range c.want.midKids {
				admitted[string(pcMid)+">"+string(k)] = true
			}
			for key := range admitted {
				parentKind, childKind, _ := strings.Cut(key, ">")
				if err, ran := p.of(tasks.Kind(parentKind), tasks.Kind(childKind)); !ran || err != nil {
					t.Errorf("%s: %v (ran=%t), want admitted", key, err, ran)
				}
			}
		})
	}
}

// TestChildrenChecked_OnlyAPersonsStartRecordsIt: a start no person made carries
// no list (so its children keep the module rule), and the person's start of a
// kind that declares nothing records none.
func TestChildrenChecked_OnlyAPersonsStartRecordsIt(t *testing.T) {
	p := newPersonTree(t, nil)
	mc, err := ModuleClient(p.h.x, "gotham")
	if err != nil {
		t.Fatal(err)
	}
	ref, err := mc.Start(t.Context(), pcParent, tasks.StartRequest{Mode: tasks.ModeRequestLive})
	if err != nil {
		t.Fatalf("a module client's start of the parent: %v", err)
	}
	p.h.waitState(ref.ID, tasks.StateSucceeded)
	if got := p.h.get(ref.ID).ChildrenChecked; len(got) != 0 {
		t.Errorf("a module client's start recorded ChildrenChecked %v", got)
	}
	for _, kid := range p.h.children(ref.ID) {
		p.h.waitState(kid, tasks.StateSucceeded)
	}
	// The module client's system actor holds no AuthRequired scope, so the sys child
	// is refused to it as it always was.
	if err, ran := p.of(pcParent, pcSys); !ran || !isErr(err, tasks.ErrNotPermitted) {
		t.Errorf("a module client's run enqueuing %s: %v (ran=%t), want tasks.ErrNotPermitted", pcSys, err, ran)
	}
	plain, err := p.h.x.Start(asAll(), pcPlain, tasks.StartRequest{Mode: tasks.ModeRequestLive})
	if err != nil {
		t.Fatal(err)
	}
	p.h.waitState(plain.ID, tasks.StateSucceeded)
	if got := p.h.get(plain.ID).ChildrenChecked; len(got) != 0 {
		t.Errorf("a kind that declares nothing recorded ChildrenChecked %v", got)
	}
}

// TestChildrenChecked_TheRuleReadsTheListNotTheRecordAlone: permitStart with a
// person's run as the parent, over the rule's four inputs. The list is the whole
// grant: a missing list (a record from before the field existed) admits nothing,
// a kind the parent does not declare is not admitted by being listed, and a
// system actor is never admitted by a list.
func TestChildrenChecked_TheRuleReadsTheListNotTheRecordAlone(t *testing.T) {
	p := newPersonTree(t, nil)
	e := p.h.e
	person := tasks.Actor{UserID: "selina", AuthMethod: "session"}
	system := tasks.Actor{AuthMethod: systemMethod, System: "gotham"}
	parent, mid := e.defs[pcParent], e.defs[pcMid]
	checked := runInfo{childrenChecked: []tasks.Kind{pcSys, pcMid}}
	cells := []struct {
		name    string
		d       *def
		actor   tasks.Actor
		s       starter
		allowed bool
	}{
		{"listed and declared", e.defs[pcSys], person, starter{parent: parent, parentRun: "r1", parentInfo: checked}, true},
		{"no list: a record from before the field existed", e.defs[pcSys], person, starter{parent: parent, parentRun: "r1"}, false},
		{"empty list", e.defs[pcSys], person, starter{parent: parent, parentRun: "r1", parentInfo: runInfo{childrenChecked: []tasks.Kind{}}}, false},
		{"declared and not listed", e.defs[pcAudit], person, starter{parent: parent, parentRun: "r1", parentInfo: checked}, false},
		{"listed and not declared by this parent", e.defs[pcSys], person, starter{parent: mid, parentRun: "r2", parentInfo: checked}, false},
		{"a system actor is not admitted by a list", e.defs[pcSys], system, starter{parent: parent, parentRun: "r1", parentInfo: checked}, false},
	}
	// A system actor is refused by the rule's second half (its own module reach)
	// even if the first half let a list through, so the end-to-end cell cannot tell
	// the two apart; the first half is asked on its own as well.
	if sys := (starter{parent: parent, parentRun: "r1", parentInfo: checked}); sys.checkedByStarter(e.defs[pcSys], system) {
		t.Error("checkedByStarter answers true for a module system actor")
	}
	for _, c := range cells {
		t.Run(c.name, func(t *testing.T) {
			err := e.permitStart(c.d, c.actor, c.s)
			if c.allowed && err != nil {
				t.Fatalf("permitStart: %v, want admitted", err)
			}
			if !c.allowed && !isErr(err, tasks.ErrNotPermitted) {
				t.Fatalf("permitStart: %v, want tasks.ErrNotPermitted", err)
			}
		})
	}
}

// namingSites lists the (file, enclosing func, identifier) sites in non-test code
// under core/ that name any of idents, as "file func ident" ("" func for a
// declaration outside one, such as a struct field).
func namingSites(t *testing.T, idents ...string) []string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{}
	for _, id := range idents {
		want[id] = true
	}
	got := map[string]bool{}
	err = filepath.WalkDir(root, func(path string, de fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if de.IsDir() {
			if n := de.Name(); n == "testdata" || n == ".git" || n == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		raw, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		any := false
		for id := range want {
			any = any || strings.Contains(string(raw), id)
		}
		if !any {
			return nil
		}
		fset := token.NewFileSet()
		f, perr := parser.ParseFile(fset, path, raw, 0)
		if perr != nil {
			return perr
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		for _, decl := range f.Decls {
			fn := ""
			if fd, ok := decl.(*ast.FuncDecl); ok {
				fn = fd.Name.Name
			}
			ast.Inspect(decl, func(n ast.Node) bool {
				if id, ok := n.(*ast.Ident); ok && want[id.Name] {
					got[rel+" "+fn+" "+id.Name] = true
				}
				return true
			})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var have []string
	for k := range got {
		have = append(have, k)
	}
	sort.Strings(have)
	return have
}

// TestChildrenChecked_ReadersArePinned: ChildrenChecked is a record the executor
// writes at its two staging sites (stageStart, stageFlushRun) and trusts in two rules (the start check and the fold rule).
// Every mention of the field in non-test code under core/ (the record's, the run
// context's and the prepared start's) is one of the sites below, so a
// StartRequest field, an API, an importer path or a third reader that began to
// accept or consume it is a new site and fails here.
func TestChildrenChecked_ReadersArePinned(t *testing.T) {
	have := namingSites(t, "ChildrenChecked", "childrenChecked")
	want := []string{
		// the record, its refusal at import and the importer
		"tasks/stores.go  ChildrenChecked",
		"tasks/importer.go Run ChildrenChecked",
		// the executor: the one write (stageStart), the one read of the record
		// (startAttempt, into the run's context), the computation and inheritance
		// (childReach), the start rule (checkedByStarter, called by permitStart),
		// the fold rule (mayFoldInto: the run's stamped list against the start's),
		// the prepared start that carries it to stageStart (prepare)
		//
		// The one other write is the debounce flush's run (stageFlushRun): it copies
		// the prepared start's list into the record and computes none of its own. The
		// flush's start is the kind's module's system actor's (childReach answers
		// none for it), so the record is empty.
		"internal/executor/debounce.go stageFlushRun ChildrenChecked",
		"internal/executor/debounce.go stageFlushRun childrenChecked",
		"internal/executor/start.go stageStart ChildrenChecked",
		"internal/executor/start.go stageStart childrenChecked",
		"internal/executor/start.go prepare childrenChecked",
		"internal/executor/start.go  childrenChecked",
		"internal/executor/start.go childReach childrenChecked",
		"internal/executor/start.go checkedByStarter childrenChecked",
		"internal/executor/start.go mayFoldInto ChildrenChecked",
		"internal/executor/start.go mayFoldInto childrenChecked",
		"internal/executor/dispatch.go startAttempt ChildrenChecked",
		"internal/executor/dispatch.go startAttempt childrenChecked",
		"internal/executor/origin.go  childrenChecked",
	}
	sort.Strings(want)
	if !slices.Equal(have, want) {
		t.Errorf("sites naming ChildrenChecked:\n got %s\nwant %s", strings.Join(have, "\n     "), strings.Join(want, "\n     "))
	}
}

// TestGrants_ReadersArePinned: RunRecord.Grants is a digest the executor writes
// (stageStart, from grantsOf at prepare) and only the fold rule (mayFoldInto) and
// the idempotency replay compare. It is never authority: no start check, API,
// importer path or consumer reads it to admit anything, so a new site that does
// fails here.
func TestGrants_ReadersArePinned(t *testing.T) {
	var have []string
	for _, h := range namingSites(t, "Grants", "grants") {
		// The exported name is the record's field; the lowercase one is a local of
		// the executor (the prepared start's and the run context's copy). Other
		// packages' own grants (the rbac and auth packages, the parity kit) are
		// other things.
		if strings.HasSuffix(h, " Grants") || strings.HasPrefix(h, "internal/executor/") {
			have = append(have, h)
		}
	}
	want := []string{
		// the record and its refusal at import
		"tasks/stores.go  Grants",
		"tasks/importer.go Run Grants",
		// the executor: the one write (stageStart, from grantsOf at prepare), the
		// one read of the record into the run context (startAttempt), the fold rule
		// (mayFoldInto, carriesSet) and the idempotency record (stageIdem, whose
		// replay compare is in stageStart)
		//
		// The one other write is the debounce flush's run (stageFlushRun): it copies
		// the prepared start's digest (grantsOf answers "" for the system actor the
		// flush starts as) and reads nothing.
		"internal/executor/debounce.go stageFlushRun Grants",
		"internal/executor/debounce.go stageFlushRun grants",
		"internal/executor/start.go  grants",
		"internal/executor/start.go prepare grants",
		"internal/executor/start.go stageStart Grants",
		"internal/executor/start.go stageStart grants",
		"internal/executor/start.go stageIdem Grants",
		"internal/executor/start.go stageIdem grants",
		"internal/executor/start.go mayFoldInto Grants",
		"internal/executor/start.go mayFoldInto grants",
		"internal/executor/start.go carriesSet grants",
		"internal/executor/start.go grantsOf grants",
		"internal/executor/start.go  Grants",
		"internal/executor/dispatch.go startAttempt Grants",
		"internal/executor/dispatch.go startAttempt grants",
		"internal/executor/origin.go  grants",
	}
	sort.Strings(want)
	if !slices.Equal(have, want) {
		t.Errorf("sites naming Grants:\n got %s\nwant %s", strings.Join(have, "\n     "), strings.Join(want, "\n     "))
	}
}
