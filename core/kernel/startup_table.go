// file: core/kernel/startup_table.go
// version: 1.0.0
// guid: 8e4b2a96-3d17-4c05-b6f1-0a9d7c35e284
// last-edited: 2026-11-22

package kernel

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/falkcorp/mediacore/health"
)

// startupTable is the kernel's startup table (05-health §5H.3.2): the core rows
// of health.CoreStartupSteps() and every enabled module's rows from
// Registrar.StartupSteps, in one *health.Startup. The Startup is kept in the
// startup field, not behind a helper's return value, because
// archtest.StartupSteps only recognises a Run call whose receiver is a local or
// a struct field declared as *health.Startup (seams.d/F8-03.md, follow-up 3):
// the boot runs each step as t.startup.Run(ctx, "<literal>", fn), and the guard
// then checks every literal against this table.
//
// Built at the start of boot with the core rows and no registry (F8-04a): the
// first row, EnsureSecureStateDir, is step 0 of P0's config boot, which runs
// before the store and so before the registry. P4c attaches the registry
// (attach): from then on it reports core.kernel:starting until Run completes
// the table at readiness. P6 hands the Startup to every module as
// Deps.Startup, and P7 adds the enabled modules' rows (addModules), before
// any start hook runs one.
type startupTable struct {
	startup *health.Startup
}

// newStartupTable builds the table from CoreStartupSteps(), with no registry
// (attach binds the App's at P4c).
func newStartupTable(log *slog.Logger) (*startupTable, error) {
	st, err := health.NewStartup(nil, log, health.CoreStartupSteps()...)
	if err != nil {
		return nil, fmt.Errorf("kernel: startup table: core rows: %w", err)
	}
	return &startupTable{startup: st}, nil
}

// attach binds the table to the App's health registry (P4c). A nil table is a
// boot that built none (Describe).
func (t *startupTable) attach(ctx context.Context, reg *health.Registry) error {
	if t == nil {
		return nil
	}
	if err := t.startup.Attach(ctx, reg); err != nil {
		return fmt.Errorf("kernel: startup table: %w", err)
	}
	return nil
}

// addModules adds the rows each enabled entry recorded. A disabled module's
// rows are not in the table: a module that is off runs none of its steps, and
// a row nothing runs would fail the guard's "every row is run" half. Every
// module's problem is reported together and names the module: a row whose
// name core or another module already holds, or one Startup refuses.
// Startup.Add is all or none, so a refused module leaves the table as the
// modules before it made it; P7 then fails the boot.
func (t *startupTable) addModules(entries []*entry) error {
	if t == nil {
		return nil
	}
	var errs []error
	for _, e := range entries {
		if !e.enabled || len(e.rec.StartupSteps) == 0 {
			continue
		}
		if err := t.startup.Add(e.rec.StartupSteps...); err != nil {
			errs = append(errs, fmt.Errorf("kernel: module %s: startup steps: %w", e.man.ID, err))
		}
	}
	return errors.Join(errs...)
}

// stateDir runs fn, P0's config boot, as the EnsureSecureStateDir row: its
// step 0 resolves and creates the state directory, the secrets location every
// later row reads (HEAD's config.EnsureSecureStateDir). extend is the kernel's
// own start-time extension. A nil table runs fn bare.
func (t *startupTable) stateDir(ctx context.Context, extend func(string), fn func(context.Context) error) error {
	if t == nil {
		return fn(ctx)
	}
	return t.startup.Run(health.WithStepExtender(ctx, extend), "EnsureSecureStateDir", fn)
}

// complete marks startup finished on the registry (readiness, step 8 of Run).
func (t *startupTable) complete() {
	if t != nil {
		t.startup.Complete()
	}
}

// table is the Startup modules receive as Deps.Startup; nil for a boot that
// built none.
func (t *startupTable) table() *health.Startup {
	if t == nil {
		return nil
	}
	return t.startup
}
