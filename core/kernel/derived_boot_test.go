// file: core/kernel/derived_boot_test.go
// guid: 2e7c9a41-5b06-4d8f-a3e1-9f4b6c0d2a75

package kernel

import (
	"context"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/falkcorp/mediacore/httpapi"
	"github.com/falkcorp/mediacore/internal/bleveindex"
	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/datamigrate"
	"github.com/falkcorp/mediacore/tasks"
)

// derivedHost is integrationsHost with the module declaring the derived
// indexes decl and register registering what it likes; loads counts every
// Load hook call and builds every build run.
type derivedProbe struct {
	loads  atomic.Int32
	builds atomic.Int32
}

func (p *derivedProbe) hooks() storage.DerivedHooks {
	return storage.DerivedHooks{Load: func(context.Context, string, storage.Generation) (bool, error) {
		p.loads.Add(1)
		return false, nil // never warm: every boot owes the build
	}}
}

func (p *derivedProbe) build(module, name string) tasks.Definition {
	return datamigrate.DerivedBuildTask(module, name, datamigrate.DerivedBuildSpec{
		Title:     "Rebuild the " + name,
		PermStart: "core:system.manage",
		Manage:    rbac.Need("core:tasks.manage"),
		Run: func(*tasks.RC) error {
			p.builds.Add(1)
			return nil
		},
	})
}

func derivedHost(t *testing.T, decl []storage.DerivedIndex, ledger []tasks.Kind, register func(r *module.Registrar)) (*swapHost, Config) {
	t.Helper()
	h, c, _ := integrationsHost(t, func(m *module.Manifest) {
		m.Storage.Derived = decl
		m.TaskLedger = append(m.TaskLedger, ledger...)
	})
	m := c.Modules[0].(testModule)
	m.register = func(r *module.Registrar) error {
		register(r)
		return r.Err()
	}
	c.Modules = []module.Module{m}
	c.TaskStartCoRequirements = noneRows(c.Modules)
	return h, c
}

// TestDerivedIndexRebuildTriggers_Boot (I8, F7-09): on a real boot, P7 refuses
// a declared derived index with no hooks, hooks for an index the module did not
// declare, and a build task of the wrong kind, each as ProblemDerivedIndex; a
// correct registration boots, and its Load runs neither in New (P0-P7) nor in
// Describe, only at Run step (3a), which then queues the owed build through the
// executor and marks the index ready when the build succeeds.
func TestDerivedIndexRebuildTriggers_Boot(t *testing.T) {
	signal := []storage.DerivedIndex{{Name: "signal", Version: "1"}}
	ledger := []tasks.Kind{"alfred.derived.signal.build"}
	for _, c := range []struct {
		name     string
		decl     []storage.DerivedIndex
		register func(p *derivedProbe) func(r *module.Registrar)
		want     string
	}{
		{"declared with no hooks", signal, func(p *derivedProbe) func(r *module.Registrar) {
			return func(r *module.Registrar) {}
		}, `"signal" is declared in Manifest.Storage.Derived and was never registered`},
		{"hooks for an undeclared index", nil, func(p *derivedProbe) func(r *module.Registrar) {
			return func(r *module.Registrar) { r.DerivedIndex("signal", p.hooks(), p.build("alfred", "signal")) }
		}, `registers an index that Manifest.Storage.Derived does not declare`},
		{"a wrongly named build kind", append(signal, storage.DerivedIndex{Name: "cave", Version: "1"}), func(p *derivedProbe) func(r *module.Registrar) {
			return func(r *module.Registrar) {
				r.DerivedIndex("signal", p.hooks(), p.build("alfred", "signal"))
				r.DerivedIndex("cave", p.hooks(), p.build("alfred", "batcave"))
			}
		}, `want exactly "alfred.derived.cave.build"`},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := &derivedProbe{}
			h, cfg := derivedHost(t, c.decl, append(ledger, "alfred.derived.batcave.build"), c.register(p))
			_, err := h.boot(cfg)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("boot = %v, want a derived-index problem with %q", err, c.want)
			}
			if n := p.loads.Load(); n != 0 {
				t.Errorf("Load ran %d times in a refused boot", n)
			}
		})
	}

	t.Run("Load runs at step (3a) only", func(t *testing.T) {
		p := &derivedProbe{}
		reg := func(r *module.Registrar) { r.DerivedIndex("signal", p.hooks(), p.build("alfred", "signal")) }
		h, cfg := derivedHost(t, signal, ledger, reg)
		if _, err := Describe(t.Context(), cfg); err != nil {
			t.Fatalf("Describe: %v", err)
		}
		if n := p.loads.Load(); n != 0 {
			t.Fatalf("Describe ran Load %d times", n)
		}
		rec := &recorder{}
		cfg.Notifier = notifier{rec}
		cfg.Listen = func(httpapi.ListenOptions, http.Handler, *slog.Logger) (Server, error) {
			return &fakeServer{rec: rec, stopped: make(chan struct{})}, nil
		}
		cfg.Exit = func(int) {}
		withCore(&cfg, "core.http.listen", "127.0.0.1:0")
		k := h.mustBoot(cfg)
		if n := p.loads.Load(); n != 0 {
			t.Fatalf("New ran Load %d times", n)
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- k.Run(ctx) }()
		pollFor(t, func() bool { return p.builds.Load() > 0 }, "step (3a) never queued the owed build, or the executor never ran it")
		if n := p.loads.Load(); n != 1 {
			t.Errorf("Load ran %d times in one Run, want once at step (3a)", n)
		}
		pollFor(t, func() bool {
			r, found, err := k.store.db.DerivedRecord(context.Background(), "alfred", "signal")
			return err == nil && found && r.State == storage.DerivedReady
		}, "the build succeeded and the index record never became ready")
		cancel()
		if err := <-done; err != nil {
			t.Fatalf("Run: %v", err)
		}
	})
}

// TestDerivedBuildRunsOnAPausedExecutor (F7-09 ruling R24): a pause marker
// left in the store (the R0 corpus carries one) does not hold step (3a)'s owed
// derived build, which readiness waits on. The executor's RunWhilePaused is
// the registered build kinds plus core.index.rebuild when the index engine is
// built, read from the registrations.
func TestDerivedBuildRunsOnAPausedExecutor(t *testing.T) {
	signal := []storage.DerivedIndex{{Name: "signal", Version: "1"}}
	ledger := []tasks.Kind{"alfred.derived.signal.build"}
	p := &derivedProbe{}
	reg := func(r *module.Registrar) { r.DerivedIndex("signal", p.hooks(), p.build("alfred", "signal")) }
	h, cfg := derivedHost(t, signal, ledger, reg)
	rec := &recorder{}
	cfg.Notifier = notifier{rec}
	cfg.Listen = func(httpapi.ListenOptions, http.Handler, *slog.Logger) (Server, error) {
		return &fakeServer{rec: rec, stopped: make(chan struct{})}, nil
	}
	cfg.Exit = func(int) {}
	withCore(&cfg, "core.http.listen", "127.0.0.1:0")
	k := h.mustBoot(cfg)

	got := k.derivedRunWhilePaused()
	if k.index == nil {
		t.Fatal("the integrations host built no index engine; core.index.rebuild is not registered")
	}
	want := []tasks.Kind{"alfred.derived.signal.build", bleveindex.RebuildKind}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("derivedRunWhilePaused = %v, want %v", got, want)
	}

	if err := k.tasks.exec.PauseAs("r2corpus: paused executor", tasks.Actor{System: "test"}); err != nil {
		t.Fatalf("PauseAs: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- k.Run(ctx) }()
	pollFor(t, func() bool {
		r, found, err := k.store.db.DerivedRecord(context.Background(), "alfred", "signal")
		return err == nil && found && r.State == storage.DerivedReady
	}, "the paused executor never ran the owed derived build")
	if _, paused, err := k.tasks.exec.PauseState(context.Background()); err != nil || !paused {
		t.Errorf("PauseState = %v, %v; want still paused (the build ran under the pause)", paused, err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
}
