// file: core/internal/executor/background_test.go
// guid: 5e4f9d45-097e-4add-bef2-6e8707a03c3c

package executor

import (
	"context"
	"errors"
	"testing"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
)

// A Background kind (the outbox relay) is core plumbing: hidden from a
// person's run list, timeline and counts, and cancellable only with
// core:system.manage. The kernel's own reads and CancelAs are not limited.

func backgroundKind(c *tasks.Common) {
	c.Background = true
	c.Perms = tasks.Permissions{Start: rbac.Need(scopeTasksManage), Manage: rbac.Need(scopeTasksManage)}
}

func backgroundHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, []tasks.Definition{
		taskDef("gotham.patrol", okBody),
		taskDef("core.loop", okBody, backgroundKind),
	}, withPrincipal)
	importRuns(t, h, []tasks.RunRecord{
		doneRun("patrol-1", "gotham.patrol", tasks.StateSucceeded),
		doneRun("loop-1", "core.loop", tasks.StateSucceeded),
	})
	return h
}

func viewKinds(t *testing.T, vs []tasks.RunView) map[tasks.Kind]int {
	t.Helper()
	out := map[tasks.Kind]int{}
	for _, v := range vs {
		out[v.Kind]++
	}
	return out
}

func TestBackground_HiddenFromAPersonsListings(t *testing.T) {
	h := backgroundHarness(t)
	admin := asUser("alfred", scopeTasksView, scopeTasksManage, scopeSystemManage)

	tl, err := h.x.Timeline(admin, tasks.TimelineQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if got := viewKinds(t, tl); got["core.loop"] != 0 || got["gotham.patrol"] != 1 {
		t.Fatalf("timeline kinds = %v, want the patrol run and no background run", got)
	}
	tl, err = h.x.Timeline(admin, tasks.TimelineQuery{Kinds: []tasks.Kind{"core.loop"}})
	if err != nil || viewKinds(t, tl)["core.loop"] != 1 {
		t.Fatalf("timeline naming the background kind = %v, %v; want its run", viewKinds(t, tl), err)
	}
	c, err := VisibleCounts(h.x)(admin)
	if err != nil || total(c) != 1 {
		t.Fatalf("admin's counts = %v, %v; want the patrol run only", c, err)
	}
	if _, err := h.x.Get(admin, "loop-1"); err != nil {
		t.Fatalf("a background run is not gettable by id: %v", err)
	}
	tl, err = h.x.Timeline(context.Background(), tasks.TimelineQuery{})
	if err != nil || viewKinds(t, tl)["core.loop"] != 1 {
		t.Fatalf("kernel-internal timeline = %v, %v; want the background run", viewKinds(t, tl), err)
	}
}

func TestBackground_CancelNeedsSystemManage(t *testing.T) {
	h := backgroundHarness(t)
	manager := asUser("lucius", scopeTasksView, scopeTasksManage, "gotham:run", "gotham:manage")
	ref, err := h.x.Start(manager, "core.loop", tasks.StartRequest{Mode: tasks.ModeRequestLive})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.x.Cancel(manager, ref.ID); !errors.Is(err, tasks.ErrNotPermitted) {
		t.Fatalf("cancel by core:tasks.manage alone: %v, want ErrNotPermitted", err)
	}
	if err := h.x.Cancel(manager, "patrol-1"); errors.Is(err, tasks.ErrNotPermitted) {
		t.Fatalf("the rule leaked onto a module kind: %v", err)
	}
	admin := asUser("alfred", scopeTasksView, scopeTasksManage, scopeSystemManage)
	if err := h.x.Cancel(admin, ref.ID); errors.Is(err, tasks.ErrNotPermitted) {
		t.Fatalf("cancel by core:system.manage refused: %v", err)
	}
}

func TestBackground_ModuleKindRefused(t *testing.T) {
	stores, ks := bootStores(t, vfs.NewCrashableMem())
	x, err := New(Options{Stores: stores, Keyspace: &ks, Definitions: []tasks.Definition{taskDef("gotham.loop", okBody, backgroundKind)},
		InstrumentsOff: true, Config: testConfig(), Logger: quietLogger()})
	if err == nil {
		_ = x.Shutdown(context.Background())
		t.Fatal("a module kind registered as Background")
	}
}
