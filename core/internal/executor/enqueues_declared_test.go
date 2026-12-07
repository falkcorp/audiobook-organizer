// file: core/internal/executor/enqueues_declared_test.go
// version: 0.1.1
// guid: 2e8b5f13-9c47-4a60-b1d2-7f04a6c93e58
// last-edited: 2026-12-07

package executor

import (
	"context"
	"strings"
	"testing"

	"github.com/cockroachdb/pebble/v2/vfs"

	"github.com/falkcorp/mediacore/tasks"
)

// TestEnqueues_SystemStartedRunEnqueuesOnlyWhatItDeclares: a child of a run the
// system started takes the system's authority, so which kinds that run may
// enqueue is its definition's to say (Common.Enqueues). A declared kind is
// admitted; any other kind of the module is refused with a message that names the
// declaration, even one the module's system actor could start; the limit follows
// the chain (a child of such a run enqueues only what the child declares); and a
// run a person started is not limited by it.
func TestEnqueues_SystemStartedRunEnqueuesOnlyWhatItDeclares(t *testing.T) {
	enqueue := func(r *systemStartRig, kind tasks.Kind) {
		r.enqueueFrom(func(rc *tasks.RC) (tasks.RunRef, error) { return rc.Enqueue(kind, noParams{}) })
	}
	scheduledParent := func(t *testing.T, r *systemStartRig) tasks.RunRecord {
		t.Helper()
		ref, err := r.stageVia(r.scheduleHandle(t), "gotham.parent", tasks.TriggerSchedule)
		if err != nil {
			t.Fatalf("the scheduler's start of the parent: %v", err)
		}
		return r.waitState(ref.ID, tasks.StateSucceeded)
	}

	t.Run("a declared kind is admitted", func(t *testing.T) {
		r := newSystemStartRig(t, false)
		enqueue(r, "gotham.child")
		scheduledParent(t, r)
		if res := r.results(); len(res) != 1 || res[0].err != nil {
			t.Fatalf("a system-started parent's enqueue of a declared kind: %+v, want started", res)
		}
	})

	t.Run("an undeclared kind is refused, naming the declaration", func(t *testing.T) {
		r := newSystemStartRig(t, false)
		enqueue(r, "gotham.sibling")
		scheduledParent(t, r)
		res := r.results()
		if len(res) != 1 || !isErr(res[0].err, tasks.ErrNotPermitted) {
			t.Fatalf("a system-started parent's enqueue of an undeclared kind: %+v, want tasks.ErrNotPermitted", res)
		}
		if msg := res[0].err.Error(); !strings.Contains(msg, "Enqueues") || !strings.Contains(msg, "gotham.sibling") {
			t.Errorf("the refusal reads %q, want it to name Enqueues and gotham.sibling", msg)
		}
	})

	t.Run("a person's run is not limited by the declaration", func(t *testing.T) {
		r := newSystemStartRig(t, false)
		enqueue(r, "gotham.sibling")
		ref, err := r.x.Start(asUser("barbara", "gotham:run"), "gotham.parent", tasks.StartRequest{Mode: tasks.ModeRequestLive})
		if err != nil {
			t.Fatal(err)
		}
		r.waitState(ref.ID, tasks.StateSucceeded)
		if res := r.results(); len(res) != 1 || res[0].err != nil {
			t.Fatalf("a person-started parent's enqueue of a kind it does not declare: %+v, want started", res)
		}
	})

	t.Run("the limit follows the chain", func(t *testing.T) {
		// gotham.parent declares gotham.chain; gotham.chain (started as
		// child:<parent>, so still under the system's authority) declares nothing,
		// so its own enqueue is refused.
		r := newSystemStartRig(t, false)
		enqueue(r, "gotham.chain")
		scheduledParent(t, r)
		res := r.results()
		if len(res) != 1 || res[0].err != nil {
			t.Fatalf("the parent's enqueue of its declared chain kind: %+v, want started", res)
		}
		r.waitState(res[0].ref.ID, tasks.StateSucceeded)
		r.mu.Lock()
		got := r.chainErr
		r.mu.Unlock()
		if !isErr(got, tasks.ErrNotPermitted) || !strings.Contains(got.Error(), "Enqueues") {
			t.Fatalf("a child of a system-started run enqueuing an undeclared kind: %v, want tasks.ErrNotPermitted naming Enqueues", got)
		}
	})
}

// TestEnqueues_RegistrationRefusesWhatItCouldNotHonour: a declared target must be
// registered (or held with its module disabled) and be a kind of the declaring
// module or one its manifest lists in TaskStarts.
func TestEnqueues_RegistrationRefusesWhatItCouldNotHonour(t *testing.T) {
	declaring := func(targets ...tasks.Kind) tasks.Definition {
		return taskDef("gotham.parent", okBody, func(c *tasks.Common) { c.Enqueues = targets })
	}
	build := func(edit func(*Options), defs ...tasks.Definition) error {
		stores, ks := bootStores(t, vfs.NewCrashableMem())
		o := Options{Stores: stores, Keyspace: &ks, Definitions: defs, InstrumentsOff: true, Config: testConfig(), Logger: quietLogger()}
		withPrincipal(&o)
		if edit != nil {
			edit(&o)
		}
		x, err := New(o)
		if err == nil {
			_ = x.Shutdown(context.Background())
		}
		return err
	}
	own := taskDef("gotham.child", okBody)
	foreign := taskDef("arkham.child", okBody)
	listed := func(o *Options) {
		o.Manifests = []Manifest{{Module: "gotham", Enabled: true, TaskStarts: []tasks.Kind{"arkham.child"}}, {Module: "arkham", Enabled: true}}
	}
	unlisted := func(o *Options) {
		o.Manifests = []Manifest{{Module: "gotham", Enabled: true}, {Module: "arkham", Enabled: true}}
	}
	heldListed := func(o *Options) {
		o.Manifests = []Manifest{{Module: "gotham", Enabled: true, TaskStarts: []tasks.Kind{"blackgate.child"}}, {Module: "blackgate", Enabled: false}}
	}
	heldUnlisted := func(o *Options) {
		o.Manifests = []Manifest{{Module: "gotham", Enabled: true}, {Module: "blackgate", Enabled: false}}
	}
	cases := []struct {
		name    string
		edit    func(*Options)
		defs    []tasks.Definition
		wantErr string
	}{
		{"an own registered kind", nil, []tasks.Definition{declaring("gotham.child"), own}, ""},
		{"a listed foreign kind", listed, []tasks.Definition{declaring("arkham.child"), foreign}, ""},
		{"an unregistered kind", nil, []tasks.Definition{declaring("gotham.missing")}, "gotham.missing, which is not registered"},
		{"a foreign kind the module does not list", unlisted, []tasks.Definition{declaring("arkham.child"), foreign}, "does not list in TaskStarts"},
		{"a held kind of a disabled module the declarer lists", heldListed, []tasks.Definition{declaring("blackgate.child")}, ""},
		{"a held kind of a disabled module the declarer does not list", heldUnlisted, []tasks.Definition{declaring("blackgate.child")}, "does not list in TaskStarts"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := build(c.edit, c.defs...)
			switch {
			case c.wantErr == "" && err != nil:
				t.Fatalf("New: %v, want it to register", err)
			case c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr)):
				t.Fatalf("New: %v, want a refusal containing %q", err, c.wantErr)
			}
		})
	}
}

// TestEnqueues_EnablingAHeldModuleRechecksItsDeclarations: a declaration of a
// kind of a disabled module is accepted because the kind is held (its definition
// is absent this boot), and enabling the module is a new boot that checks it
// again against what is then registered. A target that has since become
// unreachable (the enabled module no longer registers it) fails at that boot,
// naming the declaration, instead of surviving on the earlier boot's answer.
func TestEnqueues_EnablingAHeldModuleRechecksItsDeclarations(t *testing.T) {
	parent := taskDef("gotham.parent", okBody, func(c *tasks.Common) { c.Enqueues = []tasks.Kind{"blackgate.child"} })
	boot := func(blackgateEnabled bool, defs ...tasks.Definition) error {
		stores, ks := bootStores(t, vfs.NewCrashableMem())
		o := Options{
			Stores: stores, Keyspace: &ks, Definitions: append([]tasks.Definition{parent}, defs...),
			Manifests: []Manifest{
				{Module: "gotham", Enabled: true, TaskStarts: []tasks.Kind{"blackgate.child"}},
				{Module: "blackgate", Enabled: blackgateEnabled, TaskLedger: []tasks.Kind{"blackgate.child"}},
			},
			InstrumentsOff: true, Config: testConfig(), Logger: quietLogger(),
		}
		withPrincipal(&o)
		x, err := New(o)
		if err == nil {
			_ = x.Shutdown(context.Background())
		}
		return err
	}
	if err := boot(false); err != nil {
		t.Fatalf("blackgate disabled, its child held: %v, want it to register", err)
	}
	if err := boot(true, taskDef("blackgate.child", okBody)); err != nil {
		t.Fatalf("blackgate enabled and registering the child: %v, want it to register", err)
	}
	err := boot(true, taskDef("blackgate.renamed", okBody))
	if err == nil || !strings.Contains(err.Error(), "gotham.parent declares Enqueues blackgate.child, which is not registered") {
		t.Fatalf("blackgate enabled without the child: %v, want a refusal naming the declaration", err)
	}
}
