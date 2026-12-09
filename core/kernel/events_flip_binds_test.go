// file: core/kernel/events_flip_binds_test.go
// version: 1.0.0
// guid: 5c2e8a17-93d4-4f60-b1a8-7e3d0c94f2b6
// last-edited: 2026-12-08

package kernel

import (
	"strings"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/events"
	"github.com/falkcorp/mediacore/internal/executor"
	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/outbox"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// Batman names only. These are the F6-03 phase 2 cells: how bindOutboxRuns sits
// next to executor.BindOutboxTargets in constructTasks.

// A boot that reaches buildTasks' early returns has no executor, and bindOutboxRuns
// is only reachable from constructTasks, so it neither errors nor binds anything
// there. Two paths return early: no task store is open, and no kind is registered
// with no run stored. Cell (i). The mutant calls bindOutboxRuns at the top of
// buildTasks, where there is no executor to mint a handle from.
func TestEventsFlip_NoExecutorSkipsTheOutboxBind(t *testing.T) {
	bare := func(c *Config) {
		c.Modules = []module.Module{storageMod("alfred", func(r *module.Registrar) error { return r.Err() }, seedStep(1, "cave"))}
	}
	t.Run("no kind registered and no run stored", func(t *testing.T) {
		k, _ := flipBoot(t, bare)
		if k.flip() == nil {
			t.Fatal("the boot built no outbox: this path would prove nothing")
		}
		if k.tasks == nil || k.tasks.exec != nil {
			t.Fatalf("tasks = %+v, want a store and no executor on this path", k.tasks)
		}
		if err := k.buildTasks(t.Context()); err != nil {
			t.Errorf("buildTasks with no executor to build = %v, want nil (skip, no error)", err)
		}
	})
	t.Run("no task store is open", func(t *testing.T) {
		k, _ := flipBoot(t, bare)
		if k.flip() == nil {
			t.Fatal("the boot built no outbox: this path would prove nothing")
		}
		k.tasks = nil
		if err := k.buildTasks(t.Context()); err != nil {
			t.Errorf("buildTasks with no store = %v, want nil (skip, no error)", err)
		}
	})
}

// The kernel binds the declared target set once, before it mints the relay's
// handle: executor.OutboxRuns refuses until the set is bound, so a bind that ran
// first would fail the boot, and a second BindOutboxTargets is refused. Cell (ii).
// The mutant runs bindOutboxRuns ahead of BindOutboxTargets in constructTasks.
func TestEventsFlip_BootBindsTheTargetSetOnceBeforeTheRunsHandle(t *testing.T) {
	k, _ := flipBoot(t)
	if k.tasks == nil || k.tasks.exec == nil {
		t.Fatal("the boot built no executor")
	}
	err := executor.BindOutboxTargets(k.tasks.exec, []tasks.Kind{alfredPatrol})
	if err == nil || !strings.Contains(err.Error(), "already bound") {
		t.Errorf("a second BindOutboxTargets = %v, want the one-shot refusal: the kernel did not bind the set at boot", err)
	}
	if _, err := executor.OutboxRuns(k.tasks.exec, outbox.RelayKind); err != nil {
		t.Errorf("OutboxRuns after the boot's bind = %v, want a handle", err)
	}
}

// patrolModule is a module with one durable topic, one ConsumeIntoTask consumer
// into its own patrol kind, and that kind, which the outbox alone may start
// (Permissions.SystemStart).
func patrolModule(id string, ran chan<- string, deps *module.Deps) testModule {
	kind := tasks.Kind(id + ".patrol")
	topic := outbox.NewTopic[alertRaised](id + ".alert.raised.v1")
	consumer := id + ".patrol-on-alert"
	perm := rbac.Permission(id + ":signal")
	return storageMod(id, func(r *module.Registrar) error {
		*deps = r.Deps()
		r.Topics(topic.Spec(events.TopicSpec{Permission: rbac.Need(perm)}, 4))
		r.Tasks(tasks.Task(kind, tasks.TaskSpec[struct{}, struct{}]{
			Title:   "Patrol " + id,
			Effects: tasks.ReadOnly(),
			Perms: tasks.Permissions{
				Start:       rbac.AllOf("core:settings.manage", "core:tasks.manage", "core:system.manage"),
				Manage:      rbac.Need("core:settings.manage"),
				View:        rbac.Need(perm),
				SystemStart: patrolOutboxReason,
			},
			Resume: tasks.ResumeFromZero,
			Run: func(*tasks.RC, struct{}) (struct{}, error) {
				ran <- id
				return struct{}{}, nil
			},
		}))
		r.OutboxHandler(outbox.ConsumeIntoTask(topic, consumer, kind,
			func(outbox.Message[alertRaised]) (any, error) { return struct{}{}, nil }, outbox.Live()))
		return r.Err()
	}, seedStep(1, "cave")).with(func(m *module.Manifest) {
		m.Permissions = []rbac.PermissionSpec{{Name: perm, Title: "Signal"}}
		m.TaskLedger = []tasks.Kind{kind}
		m.OutboxConsumers = []string{consumer}
	})
}

// The set the kernel binds is the whole frozen set, not what had registered by
// some earlier read: with two modules each consuming into its own kind, a staged
// message for each starts its task. A bind over a set read before the outbox
// froze would leave the later module's kind refused (ErrNotPermitted, retried,
// dead-lettered) and its task would never run. Cell (iii), with the mutant that
// binds the set without its last consumer.
func TestEventsFlip_EveryFrozenConsumerKindStartsThroughTheOutbox(t *testing.T) {
	ran := make(chan string, 4)
	var alfred, wayne module.Deps
	k, _ := flipBoot(t, func(c *Config) {
		c.Modules = []module.Module{
			patrolModule("alfred", ran, &alfred),
			patrolModule("wayne", ran, &wayne),
		}
	})
	if err := k.openEvents(); err != nil {
		t.Fatal(err)
	}
	if err := k.startTasks(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k.stopTasks(t.Context()) })
	for id, deps := range map[string]module.Deps{"alfred": alfred, "wayne": wayne} {
		ks, ok := k.store.db.Keyspace(storage.Owner(id))
		if !ok {
			t.Fatalf("no keyspace for %s", id)
		}
		b := ks.NewBatch()
		if err := outbox.Stage(deps.Outbox, b, outbox.NewTopic[alertRaised](id+".alert.raised.v1"), "gotham", alertRaised{Block: "Park Row"}); err != nil {
			t.Fatalf("Stage %s: %v", id, err)
		}
		if err := b.Commit(t.Context(), storage.Sync); err != nil {
			t.Fatal(err)
		}
	}
	got := map[string]bool{}
	deadline := time.After(30 * time.Second)
	for len(got) < 2 {
		select {
		case id := <-ran:
			got[id] = true
		case <-deadline:
			t.Fatalf("only %v ran: a consumer kind the frozen outbox declared was not in the set the executor's outbox origin admits", got)
		}
	}
}
