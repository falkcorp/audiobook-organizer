// file: internal/books/tasks_person_children_test.go
// guid: 7b3d9e52-1c64-4f08-a5d7-3e0b8c2f6a91

package books

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/app"
	"github.com/falkcorp/mediacore/auth"
	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
)

// What this cell measures (F5-18 finding 3). A person starts a parent by hand;
// the parent's body calls rc.Enqueue for each child it declares. The executor
// judges that enqueue with permitStart under the parent's definition: the module
// reach rule (moduleReach) asks the OWNING MODULE'S SYSTEM ACTOR whether it holds
// the child's Start requirement, and that actor holds no core:admin and no
// AuthRequired scope (systemPerms). Every one of these children's Start asks for
// the settings.manage expansion, which names the AuthRequired core:system.manage,
// so before the checked-children record a person's run could enqueue none of them
// (11 of 11 refused, owner and settings.manage person alike, while HEAD admitted
// all of them: its enqueue passed only WithParent).
//
// The rule now reads the person: at the person's start the executor checks every
// declared child (and what those declare) against the person's OWN checker and
// records the ones they hold (RunRecord.ChildrenChecked), and a declared child on
// that list skips the system actor's requirement. This cell pins the resulting
// verdict for the real parents' definitions: all 11 (parent, child) pairs are
// ADMITTED for the owner and for a settings.manage person who also holds
// books:scan; a person holding the atom alone is refused the start by the
// app's start co-requirement (HEAD asked scan.trigger), and one holding it
// less core:system.manage cannot start the parents at all. The
// executor's TestChildrenChecked_* cells carry the rule's other rows (a person who
// lacks one child's requirement, an undeclared child or grandchild, the record's
// readers); the cutover cell TestIdentityCutover_SettingsManagersKeepSystemManage
// pins that every HEAD settings manager is a settings.manage person after M3.
//
// The five parents are measured through test-only stand-ins: kind names
// "books.pcell.*" whose Common is a copy of the REAL parent's (module, Perms,
// Enqueues, Effects) and whose children are stand-ins that copy the REAL
// child's Common (Perms.Start, Perms.SystemStart). The rule reads only those
// fields, the module manifest's TaskStarts and the catalog, so the verdict is
// the real kinds' verdict; the stand-in bodies exist so that nothing the real
// bodies do (a library walk, a fingerprint scan, a network call) runs. The
// real parents' Enqueues are checked equal to the table, so a drift fails here.
// Nothing registers outside this test.

// personPair is one parent and the children its Enqueues declare.
var personPairs = []struct {
	parent   tasks.Kind
	children []tasks.Kind
}{
	{"books.maintenance.library-optimize", []tasks.Kind{
		"books.maintenance.temp-file-cleanup", "books.acoustid.fingerprint-rescan",
		"books.acoustid.scan", "books.acoustid.backfill"}},
	{"books.dedup.run-all", []tasks.Kind{
		"books.dedup.embed-scan", "books.acoustid.scan", "books.dedup.full-scan", "books.dedup.llm-review"}},
	{"books.maintenance.extract-wav-clips", []tasks.Kind{"books.maintenance.extract-wav-clips.batch"}},
	{"books.maintenance.intro-migrate-single-file", []tasks.Kind{"books.maintenance.intro-migrate-single-file.batch"}},
	{"books.maintenance.transcribe-file-intros", []tasks.Kind{"books.maintenance.transcribe-file-intros.batch"}},
}

func pcellParent(i int) tasks.Kind { return tasks.Kind(fmt.Sprintf("books.pcell.p%d", i)) }
func pcellChild(i, j int) tasks.Kind {
	return tasks.Kind(fmt.Sprintf("books.pcell.p%dc%d", i, j))
}

// The starters. owner holds everything (core:admin included); person holds the
// settings.manage atom's scopes; noSystemManage holds that atom less
// core:system.manage (a role core's identity mode can build, HEAD's single atom
// cannot).
type personStarter struct {
	name string
	who  scopeHolder
	// refusedStart: why the starter cannot start the parent at all, so no child
	// is ever enqueued ("" when it can).
	refusedStart string
}

func personStarters() []personStarter {
	person := scopeHolder{held: map[rbac.Permission]bool{}}
	noSys := scopeHolder{held: map[rbac.Permission]bool{}}
	for _, p := range personSettingsManage {
		person.held[p] = true
		if p != "core:system.manage" {
			noSys.held[p] = true
		}
	}
	scan := scopeHolder{held: maps.Clone(person.held)}
	scan.held["books:scan"] = true
	return []personStarter{
		{"owner", scopeHolder{all: true}, ""},
		{"settings.manage + books:scan person", scan, ""},
		// The app's start co-requirement (task_start_corequirements.go): HEAD
		// asked scan.trigger of all five parents, so settings.manage alone was
		// refused there and is here.
		{"settings.manage person", person, "lacks books:scan, the parent's start co-requirement"},
		{"settings.manage minus system.manage", noSys, "lacks core:system.manage that the parent's Start requires"},
	}
}

// personSettingsManage is the scopes the settings.manage atom grants, read from
// the atom table itself (atoms.go) so the person here is exactly what HEAD's atom
// maps to: internal/books/cutover's TestIdentityCutover_SettingsManagersKeepSystemManage
// pins that M3 gives every HEAD holder of the atom those scopes, and this test
// that a holder of them starts each parent below.
var personSettingsManage = func() []rbac.Permission {
	for _, a := range AtomTable() {
		if a.Name == "settings.manage" {
			return slices.Clone(a.Scopes)
		}
	}
	panic("books: the atom table has no settings.manage row")
}()

// scopeHolder is the checker of a principal holding the scopes in held, or all.
type scopeHolder struct {
	all  bool
	held map[rbac.Permission]bool
}

func (h scopeHolder) Has(p rbac.Permission) bool { return h.all || h.held[p] }
func (h scopeHolder) Satisfies(r rbac.Requirement) bool {
	switch r.Kind() {
	case rbac.KindAllOf:
		for _, p := range r.Permissions() {
			if !h.Has(p) {
				return false
			}
		}
		return true
	case rbac.KindAnyOf:
		for _, p := range r.Permissions() {
			if h.Has(p) {
				return true
			}
		}
	}
	return false
}
func (h scopeHolder) Confined() bool { return false }
func (h scopeHolder) Concrete() []rbac.Permission {
	if h.all {
		return []rbac.Permission{rbac.CoreAdmin}
	}
	var out []rbac.Permission
	for p := range h.held {
		out = append(out, p)
	}
	return out
}

func personContext(ctx context.Context, who scopeHolder) context.Context {
	return auth.WithPrincipal(ctx, &auth.Principal{
		User:   &auth.User{ID: "u-selina", Username: "selina"},
		Method: auth.MethodSession, Perms: who,
	})
}

// personRegistration is pairRegistration plus the stand-in parents and children.
type personRegistration struct {
	pairRegistration
	mu      sync.Mutex
	verdict map[string]error // "<starter>|<parent>|<child>" -> the rc.Enqueue error
	done    chan int         // a stand-in parent's body ended, by pair index
	starter string           // the starter of the run in flight
	// notes are what Register saw of the real definitions (schedule, Start).
	notes []string
}

func (p *personRegistration) Manifest() module.Manifest {
	m := p.pairRegistration.Manifest()
	for i, pr := range personPairs {
		m.TaskLedger = append(m.TaskLedger, pcellParent(i))
		for j := range pr.children {
			m.TaskLedger = append(m.TaskLedger, pcellChild(i, j))
		}
	}
	return m
}

func (p *personRegistration) Register(r *module.Registrar) error {
	if err := p.pairRegistration.Register(r); err != nil {
		return err
	}
	bm, ok := p.Module.(*booksModule)
	if !ok {
		return fmt.Errorf("personRegistration wraps %T, not the books module", p.Module)
	}
	in, err := taskInputsFrom(r.Deps(), bm.srv.Load())
	if err != nil {
		return err
	}
	all := map[tasks.Kind]tasks.Definition{}
	real, err := bookTaskLists(in)
	if err != nil {
		return err
	}
	for _, d := range real {
		all[d.Kind()] = d
	}
	for _, d := range p.defs {
		all[d.Kind()] = d
	}
	if err := p.checkParentSerialisation(all); err != nil {
		return err
	}
	p.verdict = map[string]error{}
	p.done = make(chan int, len(personPairs))
	var defs []tasks.Definition
	for i, pr := range personPairs {
		pd, ok := all[pr.parent]
		if !ok {
			return fmt.Errorf("person cell: parent %s has no definition", pr.parent)
		}
		pc := tasks.CommonOf(pd)
		if got := slices.Clone(pc.Enqueues); !sameKinds(got, pr.children) {
			return fmt.Errorf("person cell: %s declares Enqueues %v, the cell's table says %v", pr.parent, got, pr.children)
		}
		p.notes = append(p.notes, fmt.Sprintf("%s Start=%s Schedule=%t", pr.parent, pc.Perms.Start, pc.Schedule != nil))
		var stubKids []tasks.Kind
		for j, ck := range pr.children {
			cd, ok := all[ck]
			if !ok {
				return fmt.Errorf("person cell: child %s of %s has no definition", ck, pr.parent)
			}
			cc := tasks.CommonOf(cd)
			p.notes = append(p.notes, fmt.Sprintf("  child %s Start=%s SystemStart=%q", ck, cc.Perms.Start, cc.Perms.SystemStart))
			cc.Schedule, cc.Enqueues, cc.Ready, cc.Subjects = nil, nil, nil, nil
			// The grant is the system-started parents' (a person's start never
			// reads it: admitsSystemStart is asked of system origins only), and
			// a stand-in parent is not system-startable, so boot would refuse
			// the grant as unused.
			cc.Perms.SystemStart = ""
			cc.ConcurrencyKey = tasks.Key(pcellChild(i, j))
			sk := pcellChild(i, j)
			stubKids = append(stubKids, sk)
			defs = append(defs, tasks.Task(sk, tasks.TaskSpec[struct{}, struct{}]{
				Common: cc, Run: func(*tasks.RC, struct{}) (struct{}, error) { return struct{}{}, nil },
			}))
		}
		pc.Schedule, pc.Enqueues, pc.Ready, pc.Subjects = nil, stubKids, nil, nil
		pc.ConcurrencyKey = tasks.Key(pcellParent(i))
		i, pr := i, pr
		defs = append(defs, tasks.Task(pcellParent(i), tasks.TaskSpec[struct{}, struct{}]{
			Common: pc, Run: func(rc *tasks.RC, _ struct{}) (struct{}, error) {
				for j, sk := range stubKids {
					_, err := rc.Enqueue(sk, struct{}{})
					p.mu.Lock()
					p.verdict[p.starter+"|"+string(pr.parent)+"|"+string(pr.children[j])] = err
					p.mu.Unlock()
				}
				p.done <- i
				return struct{}{}, nil
			},
		}))
	}
	r.Tasks(defs...)
	return nil
}

// serialisedParents are every real kind that declares Enqueues: the parents
// the fold rule is judged over (F5-18 B1 fold fix, analysis (a)). The cell below
// fails when a parent joins or leaves, so the analysis cannot go stale unseen.
var serialisedParents = []tasks.Kind{
	"books.dedup.label-refinement", "books.dedup.lsh-index-build", "books.dedup.run-all",
	"books.fix.authors", "books.fix.duplicates", "books.fix.files", "books.fix.indexes",
	"books.fix.metadata", "books.fix.series", "books.fix.titles", "books.fix.versions",
	"books.library.bulk-metadata-fetch", "books.library.folder-auto-scan",
	"books.library.scan", "books.library.scan-full", "books.library.scan-process",
	"books.maintenance.extract-wav-clips", "books.maintenance.intro-migrate-single-file",
	"books.maintenance.library-optimize", "books.maintenance.transcribe-file-intros",
	"books.repairs.maintenance.author-named-series", "books.repairs.maintenance.scan-title-revert",
}

// effectiveKey is the ConcurrencyKey the dispatcher gates on: the declared one, or
// the kind itself when none is declared (tasks.Common.ConcurrencyKey).
func effectiveKey(k tasks.Kind, c tasks.Common) tasks.Key {
	if c.ConcurrencyKey != "" {
		return c.ConcurrencyKey
	}
	return tasks.Key(k)
}

// checkParentSerialisation is the per-class cell behind the fold rule's claim that
// a start the rule does not fold inserts a run the kind's ConcurrencyKey serialises
// behind the first. For each real parent it checks, over the real
// definitions: no declared
// child (the closure included) shares the parent's key or a NotWhile naming it
// (the executor refuses to await such a child, awaitSelfBlock). Every kind has an
// effective key, so two runs of one parent are gated against each other. A parent that awaits stays in the executor's running set and
// so keeps its key through its children, so two runs of one parent are never live
// together and the children of one are over before the next parent run starts.
func (p *personRegistration) checkParentSerialisation(all map[tasks.Kind]tasks.Definition) error {
	var parents []tasks.Kind
	for k, d := range all {
		c := tasks.CommonOf(d)
		if len(c.Enqueues) > 0 && strings.HasPrefix(string(k), "books.") && !strings.HasPrefix(string(k), "books.pcell.") {
			parents = append(parents, k)
		}
	}
	slices.Sort(parents)
	if !slices.Equal(parents, serialisedParents) {
		return fmt.Errorf("serialisation cell: the real parents are %v, the cell's table says %v", parents, serialisedParents)
	}
	for _, k := range parents {
		pc := tasks.CommonOf(all[k])
		pk := effectiveKey(k, pc)
		seen := map[tasks.Kind]bool{}
		queue := slices.Clone(pc.Enqueues)
		for len(queue) > 0 {
			ck := queue[0]
			queue = queue[1:]
			if seen[ck] {
				continue
			}
			seen[ck] = true
			if ck == k {
				// A chain's next link (bulk-metadata-fetch's continuation): it is
				// queued behind the run that enqueues it, which does not wait for
				// it, so sharing the key is the point, not a self-wait.
				continue
			}
			cd, ok := all[ck]
			if !ok {
				continue // owned by another module: not a books kind
			}
			cc := tasks.CommonOf(cd)
			if effectiveKey(ck, cc) == pk {
				return fmt.Errorf("serialisation cell: child %s of %s shares its ConcurrencyKey %q: the parent would wait on itself", ck, k, pk)
			}
			if slices.Contains(cc.NotWhile, k) {
				return fmt.Errorf("serialisation cell: child %s of %s has NotWhile naming the parent", ck, k)
			}
			queue = append(queue, cc.Enqueues...)
		}
		p.notes = append(p.notes, fmt.Sprintf("serialised parent %s key=%s children=%d", k, pk, len(seen)))
	}
	return nil
}

// pcellStartFloors gives each stand-in the start co-requirement row of the
// real kind it copies, so the floor is part of the measured verdict too.
func pcellStartFloors(o *app.Options) {
	rows := make(map[tasks.Kind]tasks.StartCoRequirement, len(o.TaskStartCoRequirements))
	for _, r := range o.TaskStartCoRequirements {
		rows[r.Kind] = r
	}
	stand := func(as, real tasks.Kind) {
		r := rows[real]
		r.Kind = as
		o.TaskStartCoRequirements = append(o.TaskStartCoRequirements, r)
	}
	for i, pr := range personPairs {
		stand(pcellParent(i), pr.parent)
		for j, ck := range pr.children {
			stand(pcellChild(i, j), ck)
		}
	}
}

func sameKinds(a, b []tasks.Kind) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

func TestPersonStartedParents_ChildrenAreJudged(t *testing.T) {
	if parent, out := inFreshProcess(t); parent {
		logCells(t, out)
		return
	}
	reg := &personRegistration{}
	runComposedWith(t, func(c *config.Config) { c.EnableAuth = true }, func(*database.PebbleStore) {}, pcellStartFloors, nil,
		func(m module.Module) module.Module { reg.Module = m; return reg })
	if reg.client == nil {
		t.Fatal("no Deps.Tasks captured")
	}
	for _, n := range reg.notes {
		t.Logf("person cell definition %s", n)
	}
	for _, st := range personStarters() {
		ctx := personContext(t.Context(), st.who)
		for i, pr := range personPairs {
			reg.mu.Lock()
			reg.starter = st.name
			reg.mu.Unlock()
			_, err := reg.client.Start(ctx, pcellParent(i), tasks.StartRequest{Mode: tasks.ModeRequestLive})
			if err != nil {
				t.Logf("person cell [%s] %s: START REFUSED: %v", st.name, pr.parent, err)
				if st.refusedStart == "" {
					t.Errorf("[%s] %s: the start was refused: %v", st.name, pr.parent, err)
				}
				continue
			}
			if st.refusedStart != "" {
				t.Errorf("[%s] %s: the start was admitted, but the starter %s", st.name, pr.parent, st.refusedStart)
			}
			select {
			case <-reg.done:
			case <-time.After(30 * time.Second):
				t.Errorf("[%s] %s: the stand-in body did not end", st.name, pr.parent)
				continue
			}
			var lines []string
			reg.mu.Lock()
			for _, ck := range pr.children {
				err, ran := reg.verdict[st.name+"|"+string(pr.parent)+"|"+string(ck)]
				if !ran {
					lines = append(lines, "MISSING "+string(ck))
					t.Errorf("[%s] %s: the stand-in body recorded no verdict for %s, so nothing here shows it was admitted", st.name, pr.parent, ck)
					continue
				}
				if err != nil {
					lines = append(lines, fmt.Sprintf("REFUSED %s: %v", ck, err))
					t.Errorf("[%s] %s enqueued %s and it was refused: %v (the starter held every child's Start requirement when the run began, so the checked-children record admits it)", st.name, pr.parent, ck, err)
					continue
				}
				lines = append(lines, "ADMITTED "+string(ck))
			}
			reg.mu.Unlock()
			sort.Strings(lines)
			t.Logf("person cell [%s] %s -> %s", st.name, pr.parent, strings.Join(lines, " | "))
		}
	}
}
