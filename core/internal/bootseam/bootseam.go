// file: core/internal/bootseam/bootseam.go
// version: 1.0.7
// guid: 9d064296-a488-463e-93e9-38d3b21c9167
// last-edited: 2026-11-12

// Package bootseam is the per-boot seam of the crash-matrix kit
// (coretest/crashmatrix, 05-storage §5S.3.16; 06 §6.4.8): a context value
// that carries, for one in-process boot, the filesystem every boot writer
// uses (the store, its sidecars and checkpoints, the swap's journal and
// renames), the binary ID, clock and device probe the swap's rejection rule
// reads, and the labeller that names each durable operation for the writer
// table of 06 §6.5.1. Production boots carry no Seams: every accessor then returns the
// real filesystem, no label and no override.
//
// It holds no package state (03 R5): the value travels in the context that
// app.New hands the kernel, so parallel boots in one test binary never share
// a seam.
package bootseam

import (
	"context"
	"io"
	"os"
	"sync"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"

	"github.com/falkcorp/mediacore/storage/restorejournal"
)

// Seams is one boot's overrides; a nil field takes the production value.
type Seams struct {
	// FS is the filesystem of every boot writer; nil = vfs.Default.
	FS vfs.FS
	// BuildID replaces the binary ID (buildid.Binary) for the swap's
	// staged_by_build check and the store's build fields; "" = the real one.
	BuildID string
	// Clock replaces time.Now for the swap's expires_at check and the
	// store's timestamps; nil = time.Now.
	Clock func() time.Time
	// Probe replaces the swap's device probe, which its rename pre-check
	// and a reset's delete rule read at step a: a test on one filesystem
	// models a delete entry on another. nil = restorejournal.OSProbe on the
	// real filesystem, none in memory, and one that refuses every query on
	// any other filesystem.
	Probe restorejournal.Probe
	// Labels names each durable operation; nil = no labels (production).
	Labels Labeler
	// Euid replaces os.Geteuid for the offline commands' owner check
	// (storage.ErrNotStateDirOwner), so a test runs a non-owner's refusal
	// unprivileged; nil = os.Geteuid.
	Euid func() int
	// SwapLock wraps the hold a serve boot's P0a takes on the swap lock, so
	// a test can make its Downgrade fail; nil = the hold as taken.
	SwapLock func(SwapLock) SwapLock
	// TaskRuns are queued runs the kernel inserts into c/tasks/ at P4c, before
	// the tasks start rule runs: coretest's WithRuns, the way a test boots an
	// app over stored runs of a kind (a disabled module's held runs, 05-tasks
	// 5T.3.11). Plain strings, because bootseam sits below the tasks package;
	// nil = none, as in every production boot.
	TaskRuns []TaskRunSeed
	// Built is called by app.New with the *kernel.Kernel it built, once
	// kernel.New succeeded: coretest's way to the kernel-internal task seams
	// (the executor's Client, a run's stored record, the start without Run)
	// without any member on app.App, which a module is handed. Typed any
	// because bootseam sits below kernel; nil, and so never called, in every
	// production boot.
	Built func(kernel any)
	// SectionCache is the *config.SectionCache the kernel's core config store
	// builds its sections through, so a test that boots the kernel many times
	// in one process (the crash matrix) builds the core sections once instead
	// of once per boot. Typed any because bootseam sits below config; a value
	// of any other type fails the boot. nil, and so no sharing, in every
	// production boot.
	SectionCache any
	// ConfigStore, when set, is called with the section cache each config
	// store a boot builds was given (its config.Options.SectionCache, so a
	// *config.SectionCache, nil when none), before the store is built: a test
	// asserts that a boot over a section cache builds every store over it.
	// Typed any for the same reason as SectionCache. nil, and so never called,
	// in every production boot.
	ConfigStore func(sectionCache any)
	// StageServices are core services that stage module runs through a service
	// stager, for the boot's P7 start-rule check: a test boots with a service
	// declared (the AI router's, on a branch that has none wired). Plain
	// strings, because bootseam sits below the tasks package. nil, and so no
	// service, in every production boot on a branch that wires none.
	StageServices []StageServiceSeed
	// Shared is the state the adapters a boot builds over FS share between
	// them, so two adapters made from two Seams values over one boot (a
	// recorder builds a new Seams on every call) still see one lock set:
	// journalfs keeps its per-filesystem lock set and unsynced-entry record
	// here, in place of a package variable. nil in every production boot (which
	// has no Seams); journalfs.From refuses a Seams with an in-memory FS and no
	// Shared, so a test that builds one by hand sets it (&bootseam.Shared{}).
	Shared *Shared
	// OfflineResolve is called by each of core's offline commands (core/app)
	// as it resolves the store path and state directory, with the owner it
	// passes kernel.ResolveStorage: "" for a read-only open, the command's
	// name for one that writes the store or the state directory. A test
	// tabulates every command's open mode through it (app.Command.ReadOnly's
	// pin). nil, and so never called, in every production run.
	OfflineResolve func(owner string)
}

// Shared is a boot's store of per-boot state its adapters share, keyed by a
// package-private type of the adapter's own. The zero value is ready to use.
type Shared struct{ m sync.Map }

// LoadOrStore returns the value stored under key, or stores and returns val.
// loaded reports whether the value was already there.
func (s *Shared) LoadOrStore(key, val any) (actual any, loaded bool) {
	return s.m.LoadOrStore(key, val)
}

// TaskRunSeed asks for N queued runs of Kind (Seams.TaskRuns).
type TaskRunSeed struct {
	Kind string
	N    int
}

// StageServiceSeed is one service of Seams.StageServices: its name, and its
// answer to whether the owner of a kind declared it for the service.
type StageServiceSeed struct {
	Name     string
	Declares func(kind string) bool
}

// SwapLock is the swap lock held exclusively, as storage.ExclusiveSwapLock
// (bootseam cannot import storage, which imports it).
type SwapLock interface {
	io.Closer
	Downgrade() error
}

// Euid is the effective uid the owner checks compare: Seams.Euid, else
// os.Geteuid().
func Euid(ctx context.Context) int {
	if s := From(ctx); s != nil && s.Euid != nil {
		return s.Euid()
	}
	return os.Geteuid()
}

// OfflineResolved reports owner to Seams.OfflineResolve, when ctx carries
// one; production does nothing.
func OfflineResolved(ctx context.Context, owner string) {
	if s := From(ctx); s != nil && s.OfflineResolve != nil {
		s.OfflineResolve(owner)
	}
}

// Labeler is the crash-matrix kit's view of a boot: Enter opens a region
// whose durable operations carry label until the returned exit is called.
// A region opened inside another is the outer one's: the outer label wins,
// so a caller that labels a call (restoreswap's "swap.sidecars" around
// storage.RewriteSidecars) labels every operation beneath it.
type Labeler interface {
	Enter(label string) (exit func())
}

type ctxKey struct{}

// With returns ctx carrying s.
func With(ctx context.Context, s *Seams) context.Context {
	return context.WithValue(ctx, ctxKey{}, s)
}

// From is the Seams ctx carries; nil in production.
func From(ctx context.Context) *Seams {
	s, _ := ctx.Value(ctxKey{}).(*Seams)
	return s
}

type sectionCacheKey struct{}

// WithSectionCacheForTest returns ctx carrying c, a config section cache (a
// *config.SectionCache, held as any as Seams.SectionCache is), for the boots
// under ctx that carry no Seams.SectionCache. It lets a package's tests share
// one cache across every kernel they boot without handing each boot a Seams:
// a non-nil Seams changes what a boot reads (its filesystem, its journal
// locks), and most test boots carry none. Nil in production.
func WithSectionCacheForTest(ctx context.Context, c any) context.Context {
	return context.WithValue(ctx, sectionCacheKey{}, c)
}

// SectionCache is the section cache a boot under ctx builds its config
// stores through: Seams.SectionCache, else WithSectionCacheForTest's; nil in
// production.
func SectionCache(ctx context.Context) any {
	if s := From(ctx); s != nil && s.SectionCache != nil {
		return s.SectionCache
	}
	return ctx.Value(sectionCacheKey{})
}

// FS is the boot's filesystem: Seams.FS, else vfs.Default.
func FS(ctx context.Context) vfs.FS {
	if s := From(ctx); s != nil && s.FS != nil {
		return s.FS
	}
	return vfs.Default
}

// Region marks the durable operations until the returned exit as label's.
// A no-op without a Labeler.
func Region(ctx context.Context, label string) (exit func()) {
	return RegionOf(From(ctx), label)
}

// RegionOf is Region over Seams already read from a context (storage keeps
// them for the boot, so its writers need no context).
func RegionOf(s *Seams, label string) (exit func()) {
	if s == nil || s.Labels == nil {
		return func() {}
	}
	return s.Labels.Enter(label)
}

// Labelled runs fn inside label's region.
func Labelled(s *Seams, label string, fn func() error) error {
	exit := RegionOf(s, label)
	defer exit()
	return fn()
}
