// file: core/kernel/cutover_importers_owner_test.go
// version: 1.0.0
// guid: 5a1c8e47-9d36-4b02-8f6a-e3d70b2c5914
// last-edited: 2026-11-28

package kernel

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/internal/taskstore"
	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/datamigrate"
	"github.com/falkcorp/mediacore/tasks"
)

// ownerCapture is what each module's Cutover func was handed: the Importers of
// the migration list a call site built for it.
type ownerCapture struct {
	mu  sync.Mutex
	imp map[module.ID]module.Importers
}

func (c *ownerCapture) reset() { c.mu.Lock(); c.imp = map[module.ID]module.Importers{}; c.mu.Unlock() }

func (c *ownerCapture) get(t *testing.T, id module.ID) module.Importers {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	imp, ok := c.imp[id]
	if !ok {
		t.Fatalf("no Cutover func of module %s ran", id)
	}
	return imp
}

// cutoverModule is a module whose Cutover func records the importers it is handed.
func cutoverModule(id string, enabled bool, c *ownerCapture) testModule {
	return mod(id, func(r *module.Registrar) error { return r.Err() }).with(func(m *module.Manifest) {
		m.DefaultEnabled = enabled
		m.Cutover = func(imp module.Importers) []datamigrate.DataMigration {
			c.mu.Lock()
			c.imp[module.ID(id)] = imp
			c.mu.Unlock()
			return nil
		}
	})
}

// stampIn stamps kind through imp.Tasks into a fresh indexed batch of k's task
// keyspace and reports the error and whether the batch then holds the kind's
// snapshot (read back through the batch, which sees its own writes).
func stampIn(t *testing.T, k *Kernel, imp module.Importers, kind tasks.Kind) (err error, staged bool) {
	t.Helper()
	st, ok := imp.Tasks.(tasks.ViewStamper)
	if !ok {
		t.Fatal("Importers.Tasks cannot stamp a View")
	}
	b := k.tasks.ks.NewIndexedBatch()
	defer func() { _ = b.Close() }()
	err = st.StampView(t.Context(), b, kind, tasks.KindView{})
	raw, gerr := b.Get(t.Context(), taskstore.DefKey(string(kind)))
	if gerr != nil && !errors.Is(gerr, storage.ErrNotFound) {
		t.Fatalf("read back %s: %v", kind, gerr)
	}
	return err, len(raw) > 0
}

// TestImporters_StampViewIsScopedToTheStampingModule (F5-18 reach N1): the
// Importers a module's Cutover func gets stamp only that module's kinds. A
// disabled module's cutover still runs, so its entry's importers stamp its own
// kinds too; a kind of another module, and a core kind (no manifest is "core"),
// are refused before anything is staged. Every call site that builds a migration
// list is checked: the boot's data steps, WireDryRun's list and P1's ownership
// check all build it through manifestMigrations.
//
// Killed by: dropping the owner check in lateTasks.StampView (the foreign and
// core cells stamp); an owner check that compares against "" or always admits
// "core" (the core cell, and every cell under valuesFor("")); a scoped
// importer that hands every entry the first entry's ID (oswald's own-kind cell).
func TestImporters_StampViewIsScopedToTheStampingModule(t *testing.T) {
	oc := &ownerCapture{}
	build := func() Config {
		c, _ := taskConfig(t, cutoverModule("gotham", true, oc), cutoverModule("oswald", false, oc))
		return c
	}
	oc.reset()
	k, err := newK(t, build())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = k.closeCore(context.Background(), time.Now().Add(defaultShutdownBudget)) }()
	sites := map[string]func() *ownerCapture{
		"the boot's data steps": func() *ownerCapture { return oc },
		"WireDryRun's list": func() *ownerCapture {
			oc.reset()
			if _, err := WireDryRun(t.Context(), build(), DryRunOptions{}); err != nil {
				t.Fatalf("WireDryRun: %v", err)
			}
			return oc
		},
		"P1's ownership check": func() *ownerCapture {
			oc.reset()
			_ = dataMigrationProblems(k.entries, k.importers())
			return oc
		},
	}
	for site, run := range sites {
		t.Run(site, func(t *testing.T) {
			c := run()
			// WireDryRun's importers belong to a kernel that has bound nothing until
			// DryRun's Bind: an own-kind stamp passes the ownership check and then
			// refuses as unbound, which is not the ownership refusal.
			unbound := site == "WireDryRun's list"
			for _, tc := range []struct {
				name   string
				by     module.ID
				kind   tasks.Kind
				refuse bool
			}{
				{"own kind", "gotham", "gotham.retired.batcave", false},
				{"own kind of a disabled module", "oswald", "oswald.retired.umbrella", false},
				{"a foreign module's kind", "gotham", "oswald.retired.umbrella", true},
				{"the other module's foreign kind", "oswald", "gotham.retired.batcave", true},
				{"a core kind", "gotham", "core.diagnostics.export", true},
				{"a core kind by a disabled module", "oswald", "core.window.nightly", true},
			} {
				err, staged := stampIn(t, k, c.get(t, tc.by), tc.kind)
				if unbound && !tc.refuse {
					if errors.Is(err, ErrStampNotOwned) || !errors.Is(err, module.ErrImporterNotBound) {
						t.Errorf("%s: module %s stamping %s before Bind = %v, want ErrImporterNotBound (past the ownership check)", tc.name, tc.by, tc.kind, err)
					}
					continue
				}
				switch {
				case tc.refuse && !errors.Is(err, ErrStampNotOwned):
					t.Errorf("%s: module %s stamping %s = %v, want ErrStampNotOwned", tc.name, tc.by, tc.kind, err)
				case tc.refuse && staged:
					t.Errorf("%s: the refused stamp of %s left a snapshot in the batch", tc.name, tc.kind)
				case !tc.refuse && err != nil:
					t.Errorf("%s: module %s stamping %s = %v, want no error", tc.name, tc.by, tc.kind, err)
				case !tc.refuse && !staged:
					t.Errorf("%s: the stamp of %s staged nothing", tc.name, tc.kind)
				}
			}
		})
	}
}

// commitStamp stamps kind through imp.Tasks and commits it, so the kind has a
// definition snapshot in the store for a later rename to move.
func commitStamp(t *testing.T, k *Kernel, imp module.Importers, kind tasks.Kind) {
	t.Helper()
	b := k.tasks.ks.NewIndexedBatch()
	defer func() { _ = b.Close() }()
	if err := imp.Tasks.(tasks.ViewStamper).StampView(t.Context(), b, kind, tasks.KindView{}); err != nil {
		t.Fatalf("stamp %s: %v", kind, err)
	}
	if err := b.Commit(t.Context(), storage.Sync); err != nil {
		t.Fatalf("commit %s: %v", kind, err)
	}
}

// snapshotIn reports whether b holds kind's definition snapshot.
func snapshotIn(t *testing.T, b *storage.Batch, kind tasks.Kind) bool {
	t.Helper()
	raw, err := b.Get(t.Context(), taskstore.DefKey(string(kind)))
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("read back %s: %v", kind, err)
	}
	return len(raw) > 0
}

// TestImporters_RenameKindIsScopedToTheRenamingModule (F5-18 reach S1): a
// rename moves from's definition snapshot, and so its View rule, onto to, so the
// Importers a module's Cutover func gets rename only between that module's own
// kinds. BOTH names must be the module's: an own kind moved under a foreign or
// core name, and a foreign or core kind taken as an own name, are each refused
// before anything is staged. The snapshots are committed first (the rename reads
// committed state), then each refusal's batch is read back: no copy on to, and
// from still there.
//
// Killed by: dropping the from half of the check (the foreign-to-own and
// core-to-own cells rename), dropping the to half (the own-to-foreign and
// own-to-core cells), and dropping the whole check.
func TestImporters_RenameKindIsScopedToTheRenamingModule(t *testing.T) {
	oc := &ownerCapture{}
	c, _ := taskConfig(t, cutoverModule("gotham", true, oc), cutoverModule("oswald", false, oc))
	oc.reset()
	k, err := newK(t, c)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = k.closeCore(context.Background(), time.Now().Add(defaultShutdownBudget)) }()
	gotham, oswald := oc.get(t, "gotham"), oc.get(t, "oswald")
	commitStamp(t, k, gotham, "gotham.retired.batcave")
	commitStamp(t, k, oswald, "oswald.retired.umbrella")

	for _, tc := range []struct {
		name     string
		by       module.Importers
		from, to tasks.Kind
		refuse   bool
	}{
		{"own to own", gotham, "gotham.retired.batcave", "gotham.renamed.batcave", false},
		{"own to a foreign name", gotham, "gotham.retired.batcave", "oswald.renamed.batcave", true},
		{"a foreign kind to an own name", gotham, "oswald.retired.umbrella", "gotham.renamed.umbrella", true},
		{"own to a core name", gotham, "gotham.retired.batcave", "core.diagnostics.export", true},
		{"a core kind to an own name", gotham, "core.diagnostics.export", "gotham.renamed.export", true},
		{"the other module's own to own", oswald, "oswald.retired.umbrella", "oswald.renamed.umbrella", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := k.tasks.ks.NewIndexedBatch()
			defer func() { _ = b.Close() }()
			_, err := tc.by.Tasks.RenameKind(t.Context(), b, tc.from, tc.to, "", 100)
			switch {
			case tc.refuse && !errors.Is(err, ErrRenameNotOwned):
				t.Fatalf("RenameKind %s -> %s = %v, want ErrRenameNotOwned", tc.from, tc.to, err)
			case tc.refuse && snapshotIn(t, b, tc.to):
				t.Errorf("the refused rename left a snapshot on %s in the batch", tc.to)
			case tc.refuse && tc.from.Module() != "core" && !snapshotIn(t, b, tc.from):
				t.Errorf("the refused rename took %s's snapshot out of the batch", tc.from)
			case !tc.refuse && err != nil:
				t.Fatalf("RenameKind %s -> %s = %v, want no error", tc.from, tc.to, err)
			case !tc.refuse && !snapshotIn(t, b, tc.to):
				t.Errorf("the own rename staged no snapshot on %s", tc.to)
			}
		})
	}
}

// TestImporters_UnscopedValuesRefuseEveryRename: the importers with no module
// behind them rename nothing, whatever the kinds' namespaces, and the refusal
// precedes the unbound check. Killed by an owner check that lets an empty owner
// through (the dot-led names, whose module is the empty owner).
func TestImporters_UnscopedValuesRefuseEveryRename(t *testing.T) {
	l := &lateImporters{}
	for _, tc := range []struct{ from, to tasks.Kind }{
		{"gotham.retired.batcave", "gotham.renamed.batcave"},
		{"core.diagnostics.export", "core.diagnostics.dump"},
		// A name with no module part has the empty module, which an empty owner
		// would equal: the empty owner is refused outright.
		{".batcave", ".batcave-renamed"},
	} {
		if _, err := l.valuesFor("").Tasks.RenameKind(t.Context(), nil, tc.from, tc.to, "", 100); !errors.Is(err, ErrRenameNotOwned) {
			t.Errorf("unscoped RenameKind %s -> %s = %v, want ErrRenameNotOwned", tc.from, tc.to, err)
		}
	}
}

// TestImporters_UnscopedValuesRefuseEveryStamp: the importers with no module
// behind them (valuesFor("")) stamp nothing, a kind of any namespace, so a path that
// built them for a Cutover func would fail closed rather than stamp as anyone.
// Killed by an owner check that lets an empty owner through.
func TestImporters_UnscopedValuesRefuseEveryStamp(t *testing.T) {
	l := &lateImporters{}
	l.bindNative(&stampRecorder{}, nil, nil)
	st := l.valuesFor("").Tasks.(tasks.ViewStamper)
	for _, kind := range []tasks.Kind{"gotham.retired.batcave", "core.diagnostics.export"} {
		if err := st.StampView(t.Context(), nil, kind, tasks.KindView{}); !errors.Is(err, ErrStampNotOwned) {
			t.Errorf("unscoped StampView of %s = %v, want ErrStampNotOwned", kind, err)
		}
	}
}
