// file: internal/books/tasks_person_children_test.go
// version: 0.1.0
// guid: 7b3d9e52-1c64-4f08-a5d7-3e0b8c2f6a91
// last-edited: 2026-11-28

package books

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/auth"
	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/plugins/maintenance"
)

// What this cell measures (F5-18 finding 3). A person starts a parent by hand;
// the parent's body calls rc.Enqueue for each child it declares. The executor
// judges that enqueue with permitStart under the parent's definition and the
// parent's recorded origin (none, for a person's start): the module reach rule
// (moduleReach), which asks the OWNING MODULE'S SYSTEM ACTOR, not the person,
// whether it holds the child's Start requirement. The system actor holds no
// core:admin and no AuthRequired scope (systemPerms), so a child whose Start
// asks for one is refused to a person's run, whatever the person holds.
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
//
// THE PINNED VERDICT IS THE CURRENT RULE'S, NOT A DESIGN GOAL. Measured at this
// tip: every (parent, child) pair, 11 of 11 (5 parents), is REFUSED for the owner and for a
// person holding settings.manage alike, because the child is judged on the
// module's system actor and not on the person (core/internal/executor/start.go
// permitStart, moduleReach), and every one of these children's Start asks for
// the settings.manage expansion, which names the AuthRequired core:system.manage.
// HEAD admits all of them (v3Host.Enqueue, internal/operations/registry/
// v3_adapter.go, passes only WithParent). A ruling that admits them replaces
// these rows; this cell is the one that must change with it.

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
	// refusedStart: the starter cannot start the parent at all (its Start asks
	// for core:system.manage), so no child is ever enqueued.
	refusedStart bool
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
	return []personStarter{
		{"owner", scopeHolder{all: true}, false},
		{"settings.manage person", person, false},
		{"settings.manage minus system.manage", noSys, true},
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
	sched := NewSchedules(ScheduleDeps{Config: r.Deps().Config, Log: r.Deps().Log})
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
	// The 14 group-6 maintenance kinds are held back from books' registration
	// (TODO-F5-11-HOLD-RENEW) so a real boot has no library-optimize and no
	// temp-file-cleanup. Their definitions are built here, never run (the
	// stores are absent), so the pair has real Commons to copy.
	held, err := maintenance.BooksHeldTaskLists(maintenance.HeldTaskInputs{
		Ops: struct{ maintenance.OpsStore }{}, Host: struct{ maintenance.G6BootHost }{},
		ActivityFullDetailDays: func() int { return 30 }, StandDownKey: "books.library-scan",
		RootDir: func() string { return "" }, ITunesRoots: func() ([]string, error) { return nil, nil },
		Schedules: sched,
	})
	if err != nil {
		return err
	}
	for _, d := range held {
		all[d.Kind()] = d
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
	t.Cleanup(SetTasksFlipForTest(true))
	reg := &personRegistration{}
	runComposedWith(t, func(c *config.Config) { c.EnableAuth = true }, func(*database.PebbleStore) {}, nil, nil,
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
				if !st.refusedStart {
					t.Errorf("[%s] %s: the start was refused: %v", st.name, pr.parent, err)
				}
				continue
			}
			if st.refusedStart {
				t.Errorf("[%s] %s: the start was admitted, but the starter lacks core:system.manage that the parent's Start requires", st.name, pr.parent)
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
				err := reg.verdict[st.name+"|"+string(pr.parent)+"|"+string(ck)]
				switch {
				case err == nil:
					lines = append(lines, "ADMITTED "+string(ck))
					t.Errorf("[%s] %s enqueued %s and it was ADMITTED: the pinned verdict is REFUSED (the module's system actor cannot hold the settings.manage expansion, which names the AuthRequired core:system.manage). If a ruling widens the start rule this row flips and the ruling's cell replaces it", st.name, pr.parent, ck)
				case !strings.Contains(err.Error(), "system actor does not hold"):
					lines = append(lines, fmt.Sprintf("REFUSED(other) %s: %v", ck, err))
					t.Errorf("[%s] %s enqueued %s: refused for another reason than the module reach rule: %v", st.name, pr.parent, ck, err)
				default:
					lines = append(lines, fmt.Sprintf("REFUSED %s: %v", ck, err))
				}
			}
			reg.mu.Unlock()
			sort.Strings(lines)
			t.Logf("person cell [%s] %s -> %s", st.name, pr.parent, strings.Join(lines, " | "))
		}
	}
}
