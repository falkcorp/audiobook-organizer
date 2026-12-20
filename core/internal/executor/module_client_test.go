// file: core/internal/executor/module_client_test.go
// guid: 3f8a2d61-95b7-4e0c-a4d3-6c1e7b905a28

package executor

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// moduleHarness boots gotham (a module with arkham.cleanup in TaskStarts)
// over fixture kinds and returns gotham's ModuleClient.
func moduleHarness(t *testing.T, starts []tasks.Kind) (*harness, tasks.Client) {
	t.Helper()
	purge := func(c *tasks.Common) { c.Perms.Start = rbac.Need("core:system.manage") } // AuthRequired
	defs := []tasks.Definition{
		taskDef("gotham.dispatch", blockUntilCtx(nil)),
		taskDef("gotham.signal", okBody),
		taskDef("arkham.cleanup", okBody),
		taskDef("arkham.transfer", okBody),
		taskDef("arkham.purge", okBody, purge),
	}
	h := newHarness(t, defs, func(o *Options) {
		withPrincipal(o)
		o.Catalog = catalogWith(t, "gotham:run", "arkham:run", "gotham:manage", "arkham:manage")
		o.Manifests = []Manifest{{Module: "gotham", Enabled: true, TaskStarts: starts}}
	})
	c, err := ModuleClient(h.x, "gotham")
	if err != nil {
		t.Fatalf("ModuleClient: %v", err)
	}
	return h, c
}

// TestModuleClient_StartsAsTheModulesSystemActor (COR-21, SEC2-15): outside a
// request the run's actor is the module's system actor whatever req.Actor the
// caller set, and the reach is the module's own kinds plus its TaskStarts.
func TestModuleClient_StartsAsTheModulesSystemActor(t *testing.T) {
	arkhamSystem := tasks.Actor{AuthMethod: systemMethod, System: "arkham"}
	cells := []struct {
		kind    tasks.Kind
		starts  []tasks.Kind
		allowed bool
	}{
		{kind: "gotham.signal", allowed: true},
		{kind: "arkham.cleanup"},
		{kind: "arkham.cleanup", starts: []tasks.Kind{"arkham.cleanup"}, allowed: true},
		{kind: "arkham.transfer", starts: []tasks.Kind{"arkham.cleanup"}},
		{kind: "arkham.purge", starts: []tasks.Kind{"arkham.purge"}},
	}
	for _, c := range cells {
		t.Run(string(c.kind)+"/"+strings.Join(kindStrings(c.starts), ","), func(t *testing.T) {
			h, mc := moduleHarness(t, c.starts)
			// A spoofed actor changes nothing: arkham's own system actor may
			// start arkham.transfer, gotham's may not.
			ref, err := mc.Start(context.Background(), c.kind, tasks.StartRequest{Mode: tasks.ModeRequestLive, Actor: arkhamSystem})
			switch {
			case c.allowed && err != nil:
				t.Fatalf("start %s: %v, want allowed", c.kind, err)
			case !c.allowed && !errors.Is(err, tasks.ErrNotPermitted):
				t.Fatalf("start %s: %v, want tasks.ErrNotPermitted", c.kind, err)
			case c.allowed:
				if got := h.get(ref.ID).Actor; got != (tasks.Actor{AuthMethod: systemMethod, System: "gotham"}) {
					t.Fatalf("the run's actor = %+v, want gotham's system actor", got)
				}
			}
		})
	}
}

// TestModuleClient_RequestPrincipalWins: a call inside a request acts as the
// request's user, checked against what that user holds, not the module's reach.
func TestModuleClient_RequestPrincipalWins(t *testing.T) {
	h, mc := moduleHarness(t, nil)
	// Gordon holds arkham:run, so he may start arkham.cleanup through gotham's
	// client although gotham's own reach does not include it.
	ref, err := mc.Start(asUser("gordon", "arkham:run"), "arkham.cleanup", tasks.StartRequest{Mode: tasks.ModeRequestLive})
	if err != nil {
		t.Fatalf("a user holding arkham:run starting arkham.cleanup: %v", err)
	}
	if got := h.get(ref.ID).Actor.UserID; got != "gordon" {
		t.Fatalf("the run's actor = %q, want gordon", got)
	}
	// And without the scope the user is refused, whatever gotham's reach.
	if _, err := mc.Start(asUser("robin", "gotham:run"), "arkham.cleanup", tasks.StartRequest{Mode: tasks.ModeRequestLive}); !errors.Is(err, tasks.ErrNotPermitted) {
		t.Fatalf("a user without arkham:run: %v, want tasks.ErrNotPermitted", err)
	}
}

// TestModuleClient_ControlAsTheSystemActor: outside a request Cancel applies
// the route's rule to the module's system actor (its own runs and kinds it may
// start), Pause needs core:tasks.manage, which that actor does not hold, and
// the module reads the runs of its own kinds but no other module's.
func TestModuleClient_ControlAsTheSystemActor(t *testing.T) {
	h, mc := moduleHarness(t, nil)
	ctx := context.Background()
	own, err := mc.Start(ctx, "gotham.dispatch", tasks.StartRequest{Mode: tasks.ModeRequestLive})
	if err != nil {
		t.Fatalf("start gotham.dispatch: %v", err)
	}
	h.waitState(own.ID, tasks.StateRunning)
	if _, err := mc.Get(ctx, own.ID); err != nil {
		t.Fatalf("the module reading its own run: %v", err)
	}
	if err := mc.Pause(ctx, "the module may not"); !errors.Is(err, tasks.ErrNotPermitted) {
		t.Fatalf("Pause as a module system actor: %v, want tasks.ErrNotPermitted", err)
	}
	// A run of another module's kind, started by a user, is neither readable
	// nor cancellable by gotham: its system actor holds neither core:tasks.view
	// nor arkham's start scope.
	foreign, err := h.x.Start(asUser("gordon", "arkham:run"), "arkham.cleanup", tasks.StartRequest{Mode: tasks.ModeRequestLive})
	if err != nil {
		t.Fatalf("start arkham.cleanup: %v", err)
	}
	h.waitState(foreign.ID, tasks.StateSucceeded)
	if _, err := mc.Get(ctx, foreign.ID); !errors.Is(err, tasks.ErrRunNotFound) {
		t.Fatalf("a module reading another module's run: %v, want ErrRunNotFound", err)
	}
	if err := mc.Cancel(ctx, own.ID); err != nil {
		t.Fatalf("the module canceling its own run: %v", err)
	}
	h.waitState(own.ID, tasks.StateCanceled)
}

// TestModuleClient_NotAnExecutor: ModuleClient refuses what is not this
// package's executor and an empty module, instead of returning a client that
// would act as nobody.
func TestModuleClient_NotAnExecutor(t *testing.T) {
	h, _ := moduleHarness(t, nil)
	if _, err := ModuleClient(h.x, ""); err == nil {
		t.Fatal("ModuleClient accepted an empty module")
	}
	if _, err := ModuleClient(nil, "gotham"); err == nil {
		t.Fatal("ModuleClient accepted a nil executor")
	}
}

// opsHarness is moduleHarness plus the kinds the operation-gate cells need:
// arkham.shared, a foreign kind that (as no kernel-registered kind may) starts
// under gotham's own scope, so that gotham's permissions alone would let it act
// on a run and only the kind gate refuses; and arkham.manage, a listed kind
// that starts under core:tasks.manage.
func opsHarness(t *testing.T, starts []tasks.Kind) (*harness, tasks.Client) {
	t.Helper()
	gothamScope := func(c *tasks.Common) { c.Perms.Start = rbac.Need("gotham:run") }
	manage := func(c *tasks.Common) { c.Perms.Start = rbac.Need("core:tasks.manage") }
	defs := []tasks.Definition{
		taskDef("gotham.dispatch", blockUntilCtx(nil)),
		taskDef("gotham.signal", okBody),
		taskDef("arkham.cleanup", okBody),
		taskDef("arkham.shared", blockUntilCtx(nil), gothamScope),
		taskDef("arkham.shared-done", okBody, gothamScope),
		taskDef("arkham.manage", okBody, manage),
	}
	h := newHarness(t, defs, func(o *Options) {
		withPrincipal(o)
		o.Catalog = catalogWith(t, "gotham:run", "arkham:run", "gotham:manage", "arkham:manage")
		o.Manifests = []Manifest{{Module: "gotham", Enabled: true, TaskStarts: starts}}
	})
	c, err := ModuleClient(h.x, "gotham")
	if err != nil {
		t.Fatalf("ModuleClient: %v", err)
	}
	return h, c
}

// TestModuleClient_OperationsGatedByKind (SEC2-15): Cancel, Discard and Decide
// of a module's system actor apply the kind gate Start applies. The module may
// act on a run of a kind it owns, a kind it lists in TaskStarts, or a run it
// started itself; a run of any other module's kind is refused even where the
// module's own scope would satisfy the kind's permission.
func TestModuleClient_OperationsGatedByKind(t *testing.T) {
	ctx := context.Background()
	gordon := asUser("gordon", "gotham:run", "arkham:run", "gotham:manage", "arkham:manage")

	t.Run("cancel", func(t *testing.T) {
		h, mc := opsHarness(t, nil)
		foreign, err := h.x.Start(gordon, "arkham.shared", tasks.StartRequest{Mode: tasks.ModeRequestLive})
		if err != nil {
			t.Fatalf("start arkham.shared: %v", err)
		}
		h.waitState(foreign.ID, tasks.StateRunning)
		if err := mc.Cancel(ctx, foreign.ID); !errors.Is(err, tasks.ErrNotPermitted) {
			t.Fatalf("gotham canceling arkham's run of a kind it neither owns nor lists: %v, want tasks.ErrNotPermitted", err)
		}
		own, err := mc.Start(ctx, "gotham.dispatch", tasks.StartRequest{Mode: tasks.ModeRequestLive})
		if err != nil {
			t.Fatalf("start gotham.dispatch: %v", err)
		}
		h.waitState(own.ID, tasks.StateRunning)
		if err := mc.Cancel(ctx, own.ID); err != nil {
			t.Fatalf("gotham canceling its own kind's run: %v", err)
		}
		h.waitState(own.ID, tasks.StateCanceled)
		if err := h.x.Cancel(gordon, foreign.ID); err != nil {
			t.Fatalf("cleanup cancel: %v", err)
		}
	})

	t.Run("cancel of a listed kind the module started", func(t *testing.T) {
		// Starting a listed kind gives the module no control of its runs: run
		// control needs the kind's Perms.Manage AND the operation's own scope,
		// and there is no own-run arm (F5-18 M1, owner ruling 2026-11-22). The
		// ops checker keeps gotham's own namespace only, so arkham's manage
		// scope is never gotham's.
		h, mc := opsHarness(t, []tasks.Kind{"arkham.shared"})
		own, err := mc.Start(ctx, "arkham.shared", tasks.StartRequest{Mode: tasks.ModeRequestLive})
		if err != nil {
			t.Fatalf("start listed arkham.shared: %v", err)
		}
		h.waitState(own.ID, tasks.StateRunning)
		if err := mc.Cancel(ctx, own.ID); !errors.Is(err, tasks.ErrNotPermitted) {
			t.Fatalf("gotham canceling the listed-kind run it started: %v, want tasks.ErrNotPermitted", err)
		}
		if err := h.x.Cancel(gordon, own.ID); err != nil {
			t.Fatalf("cleanup cancel: %v", err)
		}
		h.waitState(own.ID, tasks.StateCanceled)
	})

	t.Run("a listed kind another actor started is still refused by permission", func(t *testing.T) {
		// arkham.cleanup is listed, so the kind gate passes; the narrower
		// checker holds no arkham:run, so the permission rule refuses.
		h, mc := opsHarness(t, []tasks.Kind{"arkham.cleanup"})
		foreign, err := h.x.Start(gordon, "arkham.cleanup", tasks.StartRequest{Mode: tasks.ModeRequestLive})
		if err != nil {
			t.Fatalf("start arkham.cleanup: %v", err)
		}
		h.waitState(foreign.ID, tasks.StateSucceeded)
		if err := mc.Discard(ctx, foreign.ID); !errors.Is(err, tasks.ErrNotPermitted) {
			t.Fatalf("gotham discarding a listed kind's run it did not start: %v, want tasks.ErrNotPermitted", err)
		}
	})

	t.Run("discard", func(t *testing.T) {
		h, mc := opsHarness(t, nil)
		foreign, err := h.x.Start(gordon, "arkham.shared-done", tasks.StartRequest{Mode: tasks.ModeRequestLive})
		if err != nil {
			t.Fatalf("start arkham.shared-done: %v", err)
		}
		h.waitState(foreign.ID, tasks.StateSucceeded)
		if err := mc.Discard(ctx, foreign.ID); !errors.Is(err, tasks.ErrNotPermitted) {
			t.Fatalf("gotham discarding arkham's run: %v, want tasks.ErrNotPermitted", err)
		}
		own, err := mc.Start(ctx, "gotham.signal", tasks.StartRequest{Mode: tasks.ModeRequestLive})
		if err != nil {
			t.Fatalf("start gotham.signal: %v", err)
		}
		h.waitState(own.ID, tasks.StateSucceeded)
		if err := mc.Discard(ctx, own.ID); errors.Is(err, tasks.ErrNotPermitted) {
			t.Fatalf("gotham discarding its own kind's run: %v, want it past the permission gate", err)
		}
	})

	t.Run("decide", func(t *testing.T) {
		h, mc := opsHarness(t, nil)
		foreign, err := h.x.Start(gordon, "arkham.shared-done", tasks.StartRequest{Mode: tasks.ModeRequestLive})
		if err != nil {
			t.Fatalf("start arkham.shared-done: %v", err)
		}
		h.waitState(foreign.ID, tasks.StateSucceeded)
		// The gate answers before the state is read: a foreign run is refused
		// whatever its state, and the module's own run reaches the state check.
		if err := mc.Decide(ctx, foreign.ID, tasks.DecideResume); !errors.Is(err, tasks.ErrNotPermitted) {
			t.Fatalf("gotham deciding arkham's run: %v, want tasks.ErrNotPermitted", err)
		}
		own, err := mc.Start(ctx, "gotham.signal", tasks.StartRequest{Mode: tasks.ModeRequestLive})
		if err != nil {
			t.Fatalf("start gotham.signal: %v", err)
		}
		h.waitState(own.ID, tasks.StateSucceeded)
		// A system actor's decision is not a person's (Decide's own rule for an
		// actor it cannot identify is for requests with no principal; here the
		// module is one), so the own-run call must not be the kind gate's refusal
		// of a foreign run: it is judged by the run's state.
		if err := mc.Decide(ctx, own.ID, tasks.DecideResume); !errors.Is(err, ErrNotAwaitingDecision) {
			t.Fatalf("gotham deciding its own succeeded run: %v, want ErrNotAwaitingDecision", err)
		}
	})
}

// TestModuleClient_NoManagementThroughTaskStarts (SEC2-15): a module that lists a
// kind starting under core:tasks.manage may start it (the kernel refuses such a
// listing at boot; this is the executor's own defense), and still cannot view or
// manage other runs, nor pause the executor, because every operation but a start
// is judged by a checker that never carries a core:* scope.
func TestModuleClient_NoManagementThroughTaskStarts(t *testing.T) {
	ctx := context.Background()
	h, mc := opsHarness(t, []tasks.Kind{"arkham.manage"})
	if _, err := mc.Start(ctx, "arkham.manage", tasks.StartRequest{Mode: tasks.ModeRequestLive}); err != nil {
		t.Fatalf("starting the listed core:tasks.manage kind: %v", err)
	}
	foreign, err := h.x.Start(asUser("gordon", "arkham:run"), "arkham.cleanup", tasks.StartRequest{Mode: tasks.ModeRequestLive})
	if err != nil {
		t.Fatalf("start arkham.cleanup: %v", err)
	}
	h.waitState(foreign.ID, tasks.StateSucceeded)
	if err := mc.Pause(ctx, "gotham may not"); !errors.Is(err, tasks.ErrNotPermitted) {
		t.Fatalf("Pause through a core:tasks.manage TaskStart: %v, want tasks.ErrNotPermitted", err)
	}
	if err := mc.Unpause(ctx); !errors.Is(err, tasks.ErrNotPermitted) {
		t.Fatalf("Unpause through a core:tasks.manage TaskStart: %v, want tasks.ErrNotPermitted", err)
	}
	if _, err := mc.Get(ctx, foreign.ID); !errors.Is(err, tasks.ErrRunNotFound) {
		t.Fatalf("viewing another module's run through a core:tasks.manage TaskStart: %v, want ErrRunNotFound", err)
	}
	if err := mc.Cancel(ctx, foreign.ID); !errors.Is(err, tasks.ErrNotPermitted) {
		t.Fatalf("canceling another module's run through a core:tasks.manage TaskStart: %v, want tasks.ErrNotPermitted", err)
	}
}

// TestModuleClient_ApprovesOnlyForARequest: a module's client approves a plan
// only for the person whose request it serves. Outside a request the module's
// system actor is refused before the run is read; inside one the executor's
// own rule decides (here: the run does not exist).
func TestModuleClient_ApprovesOnlyForARequest(t *testing.T) {
	_, mc := moduleHarness(t, nil)
	ap, ok := mc.(tasks.PlanApprover)
	if !ok {
		t.Fatal("a module's client is not a tasks.PlanApprover")
	}
	if _, err := ap.ApprovePlan(context.Background(), "run-none", tasks.ApproveRequest{Rows: []string{"r1"}}); !errors.Is(err, tasks.ErrNotPermitted) {
		t.Fatalf("the system actor's approve: %v, want tasks.ErrNotPermitted", err)
	}
	_, err := ap.ApprovePlan(asUser("gordon", "gotham:run"), "run-none", tasks.ApproveRequest{Rows: []string{"r1"}})
	if errors.Is(err, tasks.ErrNotPermitted) || !errors.Is(err, tasks.ErrRunNotFound) {
		t.Fatalf("a person's approve of a missing run: %v, want ErrRunNotFound", err)
	}
}

// TestModuleClient_RunRecords checks request precedence over the module's
// own access, including the hidden-run response even for missing records.
func TestModuleClient_RunRecords(t *testing.T) {
	const kind = "gotham.cowl"
	const name = "gotham.state"
	def := taskDef(kind, func(rc *tasks.RC, _ noParams) (string, error) {
		for _, reserved := range []string{"", "core.rc", "core.zero", "core.approved", "core.future"} {
			if err := rc.CheckpointAs(reserved, 99); !errors.Is(err, ErrReservedCheckpoint) {
				return "", errors.New("reserved checkpoint write allowed")
			}
			var n int
			if ok, err := rc.RestoreAs(reserved, &n); ok || !errors.Is(err, ErrReservedCheckpoint) {
				return "", errors.New("reserved checkpoint read allowed")
			}
		}
		for _, id := range []string{"joker", "bane"} {
			if err := rc.PutRow(tasks.Row{ID: id, Data: []byte(`{"seen":true}`)}); err != nil {
				return "", err
			}
		}
		return "", rc.CheckpointAs(name, 42)
	}, withView(rbac.Need(scopeSettings)))
	h := newHarness(t, []tasks.Definition{def}, func(o *Options) {
		o.Catalog = catalogWith(t, "gotham:run", scopeSettings)
	})
	id := h.start(kind, tasks.StartRequest{})
	if r := h.waitState(id, tasks.StateSucceeded, tasks.StateFailed); r.State != tasks.StateSucceeded {
		t.Fatalf("run failed: %s", r.Error)
	}
	client, err := ModuleClient(h.x, "gotham")
	if err != nil {
		t.Fatal(err)
	}
	records := client.(tasks.RunRecords)
	scans := client.(tasks.CheckpointReader)
	var values []string
	for data, err := range scans.Checkpoints(t.Context(), id, "gotham.") {
		if err != nil {
			t.Fatal(err)
		}
		values = append(values, string(data))
	}
	if strings.Join(values, ",") != "42" {
		t.Fatalf("checkpoint values %v", values)
	}
	for data, err := range scans.Checkpoints(viewerCtx(), id, "gotham.") {
		if data != nil || !errors.Is(err, tasks.ErrRunNotFound) {
			t.Fatalf("hidden checkpoints %q %v", data, err)
		}
	}
	for _, ctx := range []context.Context{t.Context(), adminCtx()} {
		var ids []string
		for row, err := range records.Rows(ctx, id) {
			if err != nil {
				t.Fatal(err)
			}
			ids = append(ids, row.ID)
		}
		if strings.Join(ids, ",") != "bane,joker" {
			t.Errorf("Rows = %v", ids)
		}
		if row, ok, err := records.Row(ctx, id, "joker"); err != nil || !ok || string(row.Data) != `{"seen":true}` {
			t.Errorf("Row = %+v, %v, %v", row, ok, err)
		}
		if _, ok, err := records.Row(ctx, id, "absent"); err != nil || ok {
			t.Errorf("absent row = %v, %v", ok, err)
		}
		if v, ok, err := records.Checkpoint(ctx, id, name); err != nil || !ok || string(v) != "42" {
			t.Errorf("Checkpoint = %q, %v, %v", v, ok, err)
		}
		if _, ok, err := records.Checkpoint(ctx, id, "absent"); err != nil || ok {
			t.Errorf("absent checkpoint = %v, %v", ok, err)
		}
		if _, ok, err := records.Checkpoint(ctx, id, ckptApproved); ok || !errors.Is(err, ErrReservedCheckpoint) {
			t.Errorf("reserved checkpoint = %v, %v", ok, err)
		}
	}
	ctx := viewerCtx() // core:tasks.view alone does not satisfy this kind's View
	count := 0
	for row, err := range records.Rows(ctx, id) {
		count++
		if !errors.Is(err, tasks.ErrRunNotFound) || row.ID != "" {
			t.Errorf("hidden rows = %+v, %v", row, err)
		}
	}
	if count != 1 {
		t.Errorf("hidden Rows yielded %d results, want one error", count)
	}
	if row, ok, err := records.Row(ctx, id, "joker"); ok || row.ID != "" || !errors.Is(err, tasks.ErrRunNotFound) {
		t.Errorf("hidden row = %+v, %v, %v", row, ok, err)
	}
	if data, ok, err := records.Checkpoint(ctx, id, name); ok || data != nil || !errors.Is(err, tasks.ErrRunNotFound) {
		t.Errorf("hidden checkpoint = %q, %v, %v", data, ok, err)
	}
}

// An older store exposes only RunStore. Point reads must still work and a
// from-zero restart must hide checkpoints written before the restart.
func TestRunRecords_ImportedAndReset(t *testing.T) {
	h := reachHarness(t, func(o *Options) {
		o.NewBatch = o.Keyspace.NewIndexedBatch
		o.Stores.Runs = struct{ tasks.RunStore }{o.Stores.Runs}
	})
	r := doneRun("case-import", "gotham.patrol", tasks.StateSucceeded)
	importRuns(t, h, []tasks.RunRecord{r})
	imp := tasks.NativeImporter(h.ks)
	save := func(data tasks.RunData) {
		t.Helper()
		if err := h.e.write(t.Context(), func(ctx context.Context, b *storage.Batch) error {
			return imp.RunData(ctx, b, r.ID, data)
		}); err != nil {
			t.Fatal(err)
		}
	}
	const name = "legacy:case/1"
	save(tasks.RunData{
		Rows:        []tasks.Row{{ID: "a"}, {ID: "b"}},
		Checkpoints: map[string][]byte{name: []byte("raw")},
	})
	reader := h.x.(tasks.RunRecords)
	if row, ok, err := reader.Row(viewerCtx(), r.ID, "b"); err != nil || !ok || row.ID != "b" {
		t.Errorf("fallback row = %+v, %v, %v", row, ok, err)
	}
	if v, ok, err := reader.Checkpoint(viewerCtx(), r.ID, name); err != nil || !ok || string(v) != "raw" {
		t.Errorf("imported checkpoint = %q, %v, %v", v, ok, err)
	}
	save(tasks.RunData{Checkpoints: map[string][]byte{ckptZero: []byte("2")}})
	if v, ok, err := reader.Checkpoint(viewerCtx(), r.ID, name); err != nil || ok || v != nil {
		t.Errorf("void checkpoint = %q, %v, %v", v, ok, err)
	}
}
