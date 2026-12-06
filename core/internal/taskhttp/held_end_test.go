// file: core/internal/taskhttp/held_end_test.go
// version: 0.1.1
// guid: 7e2d9a40-15bc-4f83-a6e7-0b4c8d1f3925
// last-edited: 2026-12-06

package taskhttp

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"syscall"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/internal/executor"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// refusingRuns refuses every terminal transition of its kind: a disk that
// fails under the executor's last write of a run.
type refusingRuns struct {
	tasks.RunStore
	kind tasks.Kind
}

func (r refusingRuns) Transition(ctx context.Context, b *storage.Batch, id tasks.RunID, want tasks.Expect, next tasks.RunRecord) error {
	if next.Kind == r.kind && next.State.Terminal() {
		return fmt.Errorf("wal: %w", syscall.EIO)
	}
	return r.RunStore.Transition(ctx, b, id, want, next)
}

// TestExecutor_HeldEndIsNamedInTheRunsListing: a run whose end the store
// refuses at every rung reads running in the stored row, and GET /runs and GET
// /runs/{id} name the fault class under end_held, so a stalled run is told from
// one still working (F5-18 D-c, ruling V1). A caller who may not view the run's
// definition gets 404 for it and does not see it listed: the key widens no
// access.
func TestExecutor_HeldEndIsNamedInTheRunsListing(t *testing.T) {
	const kind tasks.Kind = "batcave.vigil"
	vigil := tasks.Task(kind, tasks.TaskSpec[struct{}, struct{}]{
		Title: "Batcave vigil", Effects: tasks.Writes(tasks.Res("batcave", "vigil")),
		Perms:  tasks.Permissions{Start: rbac.Need(scopeRun), View: rbac.Need(scopeSee), Manage: rbac.Need(scopeRun)},
		Resume: tasks.ResumeContinue, Run: func(*tasks.RC, struct{}) (struct{}, error) { return struct{}{}, nil }})
	stores, ks := bootStores(t)
	specs := rbac.CoreScopes()
	for _, p := range []rbac.Permission{scopeRun, scopeSee} {
		specs = append(specs, rbac.PermissionSpec{Name: p, Title: string(p), Description: "Fixture scope " + string(p)})
	}
	cat, err := rbac.NewCatalog(specs...)
	if err != nil {
		t.Fatal(err)
	}
	all := []tasks.Definition{vigil}
	newBatch := stores.Runs.(interface{ NewBatch() *storage.Batch }).NewBatch
	runs := refusingRuns{RunStore: stores.Runs, kind: kind}
	stores.Runs = runs
	x, err := executor.New(executor.Options{
		Stores: stores, Keyspace: &ks, NewBatch: newBatch, Definitions: all, Catalog: cat, InstrumentsOff: true, Principal: Principal,
		Config: executor.Config{DispatchTick: 20 * time.Millisecond, WatchdogInterval: time.Hour},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("executor.New: %v", err)
	}
	t.Cleanup(func() { _ = x.Shutdown(context.Background()) })
	if err := x.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	g := newRig(t, func(d *Deps) { d.Client, d.Approver, d.Runs, d.Definitions = x, x, stores.Runs, all })

	viewer := session("lucius", scopeRun, scopeSee)
	rec := g.do(req{method: "POST", path: "/definitions/" + string(kind) + "/runs", as: viewer})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("start = %d\n%s", rec.Code, rec.Body.String())
	}
	var started runDTO
	decode(t, rec, &started)

	var listed runDTO
	deadline := time.Now().Add(10 * time.Second)
	for {
		rec = g.do(req{method: "GET", path: "/runs", as: viewer})
		var body struct {
			Runs []runDTO `json:"runs"`
		}
		decode(t, rec, &body)
		for _, r := range body.Runs {
			if r.ID == started.ID && r.EndHeld != "" {
				listed = r
			}
		}
		if listed.ID != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the run is never named as held in the listing: %s", rec.Body.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if listed.State != string(tasks.StateRunning) || listed.EndHeld != "io" {
		t.Fatalf("listing = state %q, end_held %q, want running, io", listed.State, listed.EndHeld)
	}
	rec = g.do(req{method: "GET", path: "/runs/" + started.ID, as: viewer})
	var one runDTO
	decode(t, rec, &one)
	if one.EndHeld != "io" {
		t.Fatalf("GET /runs/{id} end_held = %q, want io", one.EndHeld)
	}

	blind := session("barbara", scopeRun)
	if rec = g.do(req{method: "GET", path: "/runs/" + started.ID, as: blind}); rec.Code != http.StatusNotFound {
		t.Fatalf("a caller who may not view the run got %d, want 404\n%s", rec.Code, rec.Body.String())
	}
	rec = g.do(req{method: "GET", path: "/runs", as: blind})
	var body struct {
		Runs []runDTO `json:"runs"`
	}
	decode(t, rec, &body)
	for _, r := range body.Runs {
		if r.ID == started.ID {
			t.Fatalf("a caller who may not view the run lists it (end_held %q)", r.EndHeld)
		}
	}
}
