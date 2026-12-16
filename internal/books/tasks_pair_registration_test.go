// file: internal/books/tasks_pair_registration_test.go
// guid: 4e8b1c37-5d92-4a60-b7f3-0c6a9d2e8145

package books

import (
	"fmt"
	"sort"
	"testing"

	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/tasks"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/plugins/acoustid"
	"github.com/falkcorp/audiobook-organizer/internal/plugins/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
)

// The dedup plugin's kinds are not in bookTaskLists yet (TODO-F5-18-A6-DEDUP:
// its KindDeps builder), so no real boot registers label-refinement and its
// children, and the (parent, child) rule the kernel applies at P7 for every
// Enqueues pair of a system-startable parent (executor.CheckChildStart) had no
// real registration to judge. A synthetic fixture proves the rule; it cannot
// show that the REAL definitions satisfy it, which is how label-refinement's
// two children lost the grant they need without a test noticing.
//
// This cell registers them for the test only. pairRegistration wraps the books
// module and, after the module's own Register, records the whole dedup plugin's
// kinds (with its nil-deps list: the definitions are built, their bodies are
// never run) through the same Registrar, naming them in the manifest ledger as
// core requires. Nothing is wired into production boot: the wrapper exists only
// in this test file, the real Register is untouched, and the kinds are built with
// the books module's own NewSchedules hook, so label-refinement is scheduled
// exactly as a real boot schedules it.
//
// The boot is the assertion: with the tasks flip on, P7 runs checkEnqueues at
// executor.New and CheckChildStart for every declared pair of every
// system-startable kind, and a refused pair is a boot problem that names the
// parent and the child. The test also asserts the cell is not vacuous: the dedup
// parents it exists to judge are registered, and label-refinement is
// system-startable (its schedule is live).
type pairRegistration struct {
	module.Module
	kinds []tasks.Kind // filled by Register, read by the test
	defs  []tasks.Definition
	// client is the module's Deps.Tasks, taken at Register: a call with a
	// request principal in its context acts as that principal (the person
	// cell, tasks_person_children_test.go).
	client tasks.Client
}

func dedupKindsForPairCell(deps module.Deps) []tasks.Definition {
	sched := NewSchedules(ScheduleDeps{
		Config:              deps.Config,
		Log:                 deps.Log,
		HasDedupPlugin:      func() bool { return true },
		HasActivitySvc:      func() bool { return true },
		HasMetadataFetchSvc: func() bool { return true },
	})
	return (&dedup.Plugin{}).Kinds(dedup.KindDeps{}, sched)
}

func (p *pairRegistration) Manifest() module.Manifest {
	m := p.Module.Manifest()
	// The ledger already lists every kind the lists build (the dedup kinds
	// included), so only a kind it lacks is added: a second entry is a
	// DuplicateTaskKind at boot.
	listed := map[tasks.Kind]bool{}
	for _, k := range m.TaskLedger {
		listed[k] = true
	}
	add := func(k tasks.Kind) {
		if !listed[k] {
			listed[k] = true
			m.TaskLedger = append(m.TaskLedger, k)
		}
	}
	for _, d := range dedupKindsForPairCell(module.Deps{}) {
		add(d.Kind())
	}
	for k := range withheldKinds() {
		add(k)
	}
	return m
}

func (p *pairRegistration) Register(r *module.Registrar) error {
	if err := p.Module.Register(r); err != nil {
		return err
	}
	p.client = r.Deps().Tasks
	bm, ok := p.Module.(*booksModule)
	if !ok {
		return fmt.Errorf("pairRegistration wraps %T, not the books module", p.Module)
	}
	in, err := taskInputsFrom(r.Deps(), bm.srv.Load())
	if err != nil {
		return err
	}
	// A server with a dedup plugin (since stage 4a, any boot with books' AI
	// layer: services.go's buildDedupEngine) has its real lists register the dedup
	// kinds already; the cell judges those and registers no second copy.
	// Without one, the cell registers the plugin's kinds itself.
	var register []tasks.Definition
	if in.DedupEnabled {
		want := map[tasks.Kind]bool{}
		for _, d := range dedupKindsForPairCell(module.Deps{}) {
			want[d.Kind()] = true
		}
		real, err := bookTaskLists(in)
		if err != nil {
			return err
		}
		for _, d := range real {
			if want[d.Kind()] {
				p.defs = append(p.defs, d)
			}
		}
	} else {
		p.defs = dedupKindsForPairCell(r.Deps())
		register = append(register, p.defs...)
	}
	// run-all declares books.acoustid.scan as a child, and bookTaskLists withholds
	// that kind (withheldKinds): the real definition is built from the same
	// inputs here, so the pair has a registered child to be judged against.
	ac := in.Acoustid
	ac.Schedules = NewSchedules(ScheduleDeps{Config: r.Deps().Config, Log: r.Deps().Log})
	all, err := acoustid.BooksTaskLists(ac)
	if err != nil {
		return err
	}
	for _, d := range all {
		if _, withheld := withheldKinds()[d.Kind()]; withheld {
			p.defs = append(p.defs, d)
			register = append(register, d)
		}
	}
	for _, d := range p.defs {
		p.kinds = append(p.kinds, d.Kind())
	}
	r.Tasks(register...)
	return nil
}

// TestTasksPairRegistration_RealDedupKindsPassTheChildStartRule boots the
// composed app with the tasks flip on and the real dedup kinds registered beside
// books' own, and requires the boot to pass P7's pair rule over them.
func TestTasksPairRegistration_RealDedupKindsPassTheChildStartRule(t *testing.T) {
	if parent, out := inFreshProcess(t); parent {
		logCells(t, out)
		return
	}
	reg := &pairRegistration{}
	runComposedWith(t, func(c *config.Config) { c.EnableAuth = true }, func(*database.PebbleStore) {}, nil, nil,
		func(m module.Module) module.Module { reg.Module = m; return reg })

	want := []tasks.Kind{"books.dedup.run-all", "books.dedup.label-refinement", "books.dedup.lsh-index-build"}
	have := map[tasks.Kind]bool{}
	for _, k := range reg.kinds {
		have[k] = true
	}
	for _, k := range want {
		if !have[k] {
			t.Errorf("the cell registered %d dedup kinds and %s is not among them: the cell would judge nothing about it", len(reg.kinds), k)
		}
	}

	// Not vacuous: the pair rule only judges a child of a system-startable
	// parent, and label-refinement is startable through its schedule. If the
	// registration's schedule hook came back nil for it, the boot would pass
	// without ever asking about its children; so the cell requires the schedule
	// and requires both children to carry the flag the rule judges.
	byKind := map[tasks.Kind]tasks.Definition{}
	for _, d := range reg.defs {
		byKind[d.Kind()] = d
	}
	lr, ok := byKind["books.dedup.label-refinement"]
	if !ok {
		t.Fatal("label-refinement is not registered")
	}
	if tasks.CommonOf(lr).Schedule == nil {
		t.Error("label-refinement carries no Schedule in this registration: it is not system-startable, so P7 never judges its children and the cell proves nothing")
	}
	for _, k := range []tasks.Kind{"books.dedup.rebuild-gold-labels", "books.dedup.calibrate-composite"} {
		d, ok := byKind[k]
		if !ok {
			t.Errorf("%s is not registered", k)
			continue
		}
		if got := tasks.CommonOf(d).Perms.SystemStart; got != taskkit.EnqueuedByScheduledReason {
			t.Errorf("%s: Permissions.SystemStart is %q, want the enqueued-by-scheduled-parent reason: label-refinement's child carries no grant, which the pair rule must then refuse", k, got)
		}
	}

	var enq []string
	for _, d := range reg.defs {
		for _, k := range tasks.CommonOf(d).Enqueues {
			enq = append(enq, string(d.Kind())+" -> "+string(k))
		}
	}
	sort.Strings(enq)
	for _, p := range enq {
		t.Logf("pair cell %s", p)
	}
	if len(enq) < 4 {
		t.Errorf("the registered dedup kinds declare %d Enqueues pairs (%v); the cell exists to judge label-refinement's, run-all's and lsh-index-build's", len(enq), enq)
	}
}
