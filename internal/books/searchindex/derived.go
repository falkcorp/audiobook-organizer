// file: internal/books/searchindex/derived.go
// guid: c633544f-c659-4b7e-a73f-c5c4bf192078

package searchindex

import (
	"context"
	"errors"
	"slices"

	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/datamigrate"
	"github.com/falkcorp/mediacore/storage/index"
	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/books/taskmanage"
)

// Derived index names under the books module (each satisfies keys.ValidName).
// "books" is the full-text index the engine builds from NewSpec; the other three
// are app-level indexes books keeps itself (spec 05-storage 5S.3.8).
const (
	DerivedBooks   = "books"
	DerivedMemDB   = "memdb"
	DerivedHNSW    = "hnsw"
	DerivedChromem = "chromem"
)

// Derived is one declared derived index with the hooks that warm-start it.
//
// RebuiltBy is set on the full-text index alone: core's index engine rebuilds
// it (index.RebuildTaskKind, "core.index.rebuild"), checks it at its own open
// and queues the rebuild itself, so books registers it with no hooks and no
// build task (F7-09 ruling R17; the kernel's derivedProblems accepts exactly
// that shape). Every other index has a Load hook and a build task of kind
// books.derived.<name>.build (BuildTasks).
type Derived struct {
	Index     storage.DerivedIndex
	Hooks     storage.DerivedHooks
	RebuiltBy tasks.Kind
}

// BuildRuns are the bodies of the three build tasks books owns: the memdb
// warmup, and VectorBuild for hnsw and chromem (dedup's HydrateChromem behind
// Vector.Build). A nil body yields a definition tasks.Problems refuses, so a
// forgotten one fails registration.
type BuildRuns struct {
	MemDB   func(rc *tasks.RC) error
	HNSW    func(rc *tasks.RC) error
	Chromem func(rc *tasks.RC) error
}

// BuildTasks are the build tasks of the derived indexes books rebuilds itself,
// by index name, each of kind books.derived.<name>.build
// (datamigrate.DerivedBuildTask). The full-text index has none: core rebuilds
// it (Derived.RebuiltBy). Starting one by hand needs books:settings.manage;
// managing a run needs what every books kind needs (taskmanage).
func BuildTasks(r BuildRuns) map[string]tasks.Definition {
	def := func(name, title string, run func(*tasks.RC) error) tasks.Definition {
		build := datamigrate.DerivedBuildTask(Module, name, datamigrate.DerivedBuildSpec{
			Title:     title,
			PermStart: "books:settings.manage",
			Manage:    taskmanage.Requirement(),
			Run:       run,
		})
		// Derived registrations bypass the ordinary books notification defaults.
		return tasks.WithNotify(build, tasks.NotifyAlert)
	}
	return map[string]tasks.Definition{
		DerivedMemDB:   def(DerivedMemDB, "Rebuild the in-memory book tables", r.MemDB),
		DerivedHNSW:    def(DerivedHNSW, "Rebuild the embedding similarity graph", r.HNSW),
		DerivedChromem: def(DerivedChromem, "Rebuild the brute-force embedding store", r.Chromem),
	}
}

// rebuiltEveryBoot is the Load of an index with no warm-start artifact: it
// always refuses, so step (3a) queues its build on every boot, which is what
// HEAD does (the memdb warmup).
func rebuiltEveryBoot() storage.DerivedHooks {
	return storage.DerivedHooks{Load: func(ctx context.Context, _ string, _ storage.Generation) (bool, error) {
		return false, ctx.Err()
	}}
}

// The vector backends a Vector reports, each the name of the derived index
// that stands for it.
const (
	BackendHNSW    = DerivedHNSW
	BackendChromem = DerivedChromem
)

// Vector is books' embedding vector store as the hnsw and chromem hooks and
// builds see it. Only one backend is active in a process (the store HEAD's
// container resolves as "chromemstore"); the index of the other one has
// nothing to load or build.
//
// The HNSW snapshot is imported by the hnsw index's Load (Vector.Load), at
// step (3a), once the integration instances are loaded (F7-09 ruling R27): its
// clean-stop marker records the embedding model the rows were classified
// against, and that model is the router's, which resolves only then. The
// marker and the row counts decide whether the snapshot is trusted; a stale
// import is reconciled against the emb: rows in the background. The derived
// build replaces the hydrate from the emb: rows that the dedup engine's
// PostInit used to start when nothing was loaded. The import runs once (a
// second import over the graph is the HNSW-CRASH-2026-06-18 re-insert), and
// the build waits for the load before it hydrates, never beside it.
type Vector interface {
	// Backend is the active backend (BackendHNSW, BackendChromem), or "" when
	// no vector store is active (no embedding client, the lazy mode).
	Backend() string
	// Load imports the active store's on-disk artifact (the HNSW snapshot),
	// starts what a stale one needs (its reconcile), and reports whether
	// the import left the store a complete projection (a snapshot trusted
	// as current). It imports once; a later call reports the first one's
	// outcome.
	Load(ctx context.Context) bool
	// Ready reports that the active store is a complete projection of the
	// emb: rows now: HEAD's snapshot import was trusted, or a reconcile or a
	// hydrate ran to the end. It does not block.
	Ready() bool
	// Build waits for HEAD's own load to finish (a reconcile in flight), then
	// hydrates the store from the emb: rows unless it is Ready. It fails when
	// the hydrate does not leave a complete projection.
	Build(ctx context.Context) error
}

// VectorSource resolves the Vector when a hook or build runs: the server that
// owns it is built after books registers its indexes. A nil Vector is a boot
// with no server (an offline open), where nothing runs.
type VectorSource func() Vector

func (v VectorSource) resolve() Vector {
	if v == nil {
		return nil
	}
	return v()
}

// errNoVector is a hook or build that ran with no server behind it.
var errNoVector = errors.New("searchindex: no vector store is wired (the books server was not built)")

// vectorHooks is the Load of the hnsw or chromem index: accept when that
// backend is not the active one (there is nothing to load), else load it
// (Vector.Load) and accept only when the load trusted the snapshot as
// current. A snapshot whose marker is missing, records another embedding
// model, or was outrun by Pebble writes is not trusted (it is reconciled in
// the background), so the index's build is owed, whether or not the reconcile
// ends before the build runs (the build then finds the store Ready). dir and
// the generation are not consulted: the snapshot carries its own staleness
// checks (the clean-stop marker and the row counts), and the store is touched
// on every emb: write (Stager), so a generation stamp would refuse every
// snapshot those checks accept.
func vectorHooks(name string, v VectorSource) storage.DerivedHooks {
	return storage.DerivedHooks{Load: func(ctx context.Context, _ string, _ storage.Generation) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		vs := v.resolve()
		if vs == nil {
			return false, errNoVector
		}
		if vs.Backend() != name {
			return true, nil
		}
		return vs.Load(ctx), nil
	}}
}

// VectorBuild is the build body of the hnsw or chromem index over v: nothing
// when that backend is not the active one, else Vector.Build.
func VectorBuild(name string, v VectorSource) func(rc *tasks.RC) error {
	return func(rc *tasks.RC) error {
		vs := v.resolve()
		if vs == nil {
			return errNoVector
		}
		if vs.Backend() != name {
			return nil
		}
		return vs.Build(rc.Context())
	}
}

// Catalog is books' Spec.Derived declarations and their hooks, in the order
// Register registers them.
//
// The full-text index is the engine's (RebuiltBy, no hooks). The memdb is
// rebuilt from the store's rows at every boot (its warmup), so its Load always
// refuses and step (3a) queues its build every boot, as HEAD warms it every
// boot. hnsw and chromem accept what HEAD's start loaded (vectorHooks), and
// their builds hydrate what it did not.
//
// Blocking: memdb answers every list read, so readiness waits for it; the
// three searches degrade to their fallbacks meanwhile and do not.
func Catalog(v VectorSource) []Derived {
	return []Derived{
		{Index: storage.DerivedIndex{Name: DerivedBooks, Version: MappingVersion}, RebuiltBy: index.RebuildTaskKind},
		{Index: storage.DerivedIndex{Name: DerivedMemDB, Version: "1", Blocking: true}, Hooks: rebuiltEveryBoot()},
		{Index: storage.DerivedIndex{Name: DerivedHNSW, Version: "1"}, Hooks: vectorHooks(BackendHNSW, v)},
		{Index: storage.DerivedIndex{Name: DerivedChromem, Version: "1"}, Hooks: vectorHooks(BackendChromem, v)},
	}
}

// DerivedIndexes is Catalog's declarations alone: the value of the books
// manifest's Spec.Derived.
func DerivedIndexes() []storage.DerivedIndex {
	cat := Catalog(nil)
	out := make([]storage.DerivedIndex, len(cat))
	for i, d := range cat {
		out[i] = d.Index
	}
	return out
}

// BuildKinds are the kinds of BuildTasks, sorted: the rows Manifest.TaskLedger
// carries for them.
func BuildKinds() []tasks.Kind {
	var out []tasks.Kind
	for _, d := range BuildTasks(BuildRuns{}) {
		out = append(out, d.Kind())
	}
	slices.Sort(out)
	return out
}
