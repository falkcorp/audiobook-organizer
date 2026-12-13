// file: core/internal/bootseam/bootseamtest/recorder.go
// guid: 6473c7ec-c6f5-4957-863f-62991f66eaa2

// Package bootseamtest is the fault-injecting, labelling filesystem behind
// the crash-matrix kit (coretest/crashmatrix) and the swap's own crash
// tests: a crashable in-memory filesystem (pebble vfs.NewCrashableMem)
// behind an errorfs wrapper whose injector records every durable operation
// with the boot-writer label open when it ran (bootseam.Labeler), takes a
// crash clone before each kill point, and can return an error from one
// chosen operation. Test support only: no non-test core package imports it.
package bootseamtest

import (
	"io"
	"math/rand/v2"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/cockroachdb/pebble/v2/vfs/errorfs"

	"github.com/falkcorp/mediacore/internal/bootseam"
)

// Labels an operation can carry besides a writer-table label.
const (
	// LabelPebble is an operation of Pebble's own engine (a table, the
	// MANIFEST, OPTIONS, a marker, the WAL's creation or recycling, the
	// store directory's creation and syncs) outside any region: Pebble's
	// crash safety is relied on, not re-proven, and its operations are kill
	// points only (decision D12).
	LabelPebble = "pebble.engine"
	// LabelNone is a durable operation outside every region that is not
	// Pebble's own; a WAL write or sync outside a region is one (an
	// unlabelled batch).
	LabelNone = ""
	// LabelSettled is the label of Settled's clone, which no operation carries.
	LabelSettled = "settled"
)

// Event is one durable operation.
type Event struct {
	Seq   int            // order within the recorder
	Label string         // the region's label, LabelPebble or LabelNone
	Kind  errorfs.OpKind // the operation
	Path  string         // its path (a two-path operation's source)
	// Ordinal is the operation's index among the non-Pebble operations of
	// its label other than writes, which is deterministic across runs of one
	// boot (Pebble's background work is not). A write carries the ordinal of
	// the operation that follows it and its own index in Write: how many
	// writes a file takes follows the size of what is written (an SST of
	// records stamped with the boot's clock), so counting writes made the
	// ordinals of every later operation vary between a census boot and its
	// rerun.
	Ordinal int
	// Write is a write's index among the writes of its label since the
	// label's last other operation; 0 for every other operation.
	Write int
	// Engine is an operation of Pebble's engine, whatever region it ran in:
	// one of Pebble's own files, or the creation or a sync of a store
	// directory (Options.Stores), or, outside every region, a sync of one
	// of its ancestors (Pebble's MkdirAll). Such an operation is a kill
	// point only (decision D12): Pebble fails a WAL or MANIFEST write
	// fatally, in goroutines no recover reaches.
	Engine bool
	// PebbleFatal is an operation Pebble issues from inside its WAL rotation
	// (DB.rotateWAL: closing the old log, creating the new one, syncing the
	// directory), which a Flush or a full memtable runs. The log's own files
	// are Engine already; this catches the rest, the directory sync of a store
	// that is not in Options.Stores (M8's copy store), which carries the
	// region's label. Pebble treats an
	// I/O error there as fatal and panics, in a goroutine no recover
	// reaches, so in production an ENOSPC at that point behaves like a
	// process kill and recovery from it is the kill's. The matrix therefore
	// does not inject an error into it (Fatal); a kill before it is still
	// taken, so the crash is still covered.
	PebbleFatal bool
}

// Pebble reports an operation of Pebble's engine (Engine).
func (e Event) Pebble() bool { return e.Engine }

// Fatal reports an operation whose error Pebble escalates to a panic
// (PebbleFatal): a kill point only, never an error injection.
func (e Event) Fatal() bool { return e.PebbleFatal }

// rotateWALFrame is the function whose I/O errors Pebble panics on (db.go
// rotateWAL: "panic(err)" after the old log's Close and after the new log's
// Create). The match is on the call stack of the operation: the injector runs
// in the goroutine that issued it.
const rotateWALFrame = "pebble/v2.(*DB).rotateWAL"

// inRotateWAL reports whether the calling goroutine is inside Pebble's WAL
// rotation.
func inRotateWAL() bool {
	var pcs [48]uintptr
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs[:])])
	for {
		f, more := frames.Next()
		if strings.HasSuffix(f.Function, rotateWALFrame) {
			return true
		}
		if !more {
			return false
		}
	}
}

// Kill reports a kill point: an operation whose effect a crash can cut
// (a create, link, remove, rename, mkdir or sync). A write collapses into
// the next sync of its file: under CrashClone with no unsynced data a kill
// before a write equals a kill before that sync.
func (e Event) Kill() bool {
	switch e.Kind {
	case errorfs.OpCreate, errorfs.OpLink, errorfs.OpRemove, errorfs.OpRemoveAll, errorfs.OpRename,
		errorfs.OpReuseForWrite, errorfs.OpMkdirAll, errorfs.OpFileSync, errorfs.OpFileSyncData, errorfs.OpFileSyncTo:
		return true
	}
	return false
}

// Clone is the filesystem a crash just before Event would have left. A clone
// of the minimal kind holds exactly what was synced; a mixed one
// (Options.MixedSeeds) also holds, drawn from Seed, some of the directory
// entries and data blocks that were not.
type Clone struct {
	Event Event
	FS    *vfs.MemFS
	// Mixed marks a clone of the mixed kind, which Seed drew.
	Mixed bool
	Seed  uint64
}

// DefaultMixedPercent is the chance, in percent, that each unsynced directory
// entry and data block is in a mixed clone when Options.MixedPercent is zero.
const DefaultMixedPercent = 50

// Options configure a Recorder.
type Options struct {
	// Clones takes a crash clone (no unsynced data) before every kill point.
	Clones bool
	// CloneIf takes a crash clone before each kill point it accepts, when
	// Clones is not set: the nested kill points of a boot the matrix already
	// broke (R1-21 review M6). It runs with the recorder locked and must not
	// call back into it.
	CloneIf func(ev Event) bool
	// Fail returns the error to inject into ev, nil to let it run.
	Fail func(ev Event) error
	// MixedSeeds, when set, takes one more clone per seed before every kill
	// point the options above take a clone at: a mixed-persistence clone, in
	// which each directory entry and each data block that was not synced is
	// there with probability MixedPercent, drawn from a generator seeded with
	// the seed and the kill point's Seq (pebble's own crash tests do this).
	// The minimal clone keeps only what was synced, so for a sequence whose
	// only directory fsync is its last operation it is always the pre-state;
	// the mixed ones are where a torn file, a rename that outlived its data or
	// a copy without its entry show up. It is opt-in: a test that does not set
	// it sees the clones it always saw.
	MixedSeeds []uint64
	// MixedPercent is the probability, 1 to 99, of a mixed clone including an
	// unsynced entry or block; zero is DefaultMixedPercent.
	MixedPercent int
	// Stores are the absolute paths of the Pebble stores the boot opens: the
	// creation and syncs of these directories are Pebble's (Event.Engine).
	Stores []string
}

// Recorder is one boot's filesystem.
type Recorder struct {
	mem  *vfs.MemFS
	fs   vfs.FS
	opts Options

	// shared is the per-boot state every Seams this recorder makes carries.
	shared bootseam.Shared
	// cloneGate keeps a CrashClone out of every MemFS.Lock. Pebble's crashable
	// MemFS takes its clone mutex for reading in Lock and again, inside it, in
	// Create; a CrashClone (the writer) that arrives between the two parks the
	// second read lock behind it, and Lock, the clone and everything that
	// follows deadlock. The kill points of Pebble's own goroutines (the
	// cleanup manager removing obsolete files) clone while a boot opens a
	// store, so the window is real: Lock holds the gate for reading, a clone
	// takes it for writing.
	cloneGate sync.RWMutex

	pebbleRE *regexp.Regexp

	mu       sync.Mutex
	label    string
	depth    int
	frozen   bool
	events   []Event
	clones   []Clone
	ordinals map[string]int
	// writes counts, per label, the writes since the label's last other
	// non-Pebble operation (Event.Write).
	writes map[string]int
	// written holds a channel per label a caller waits for (Written), closed
	// when a region of that label that recorded a durable operation exits.
	written map[string]chan struct{}
	// wrote is the labels of the regions that have exited after recording a
	// durable operation; regionOps counts the operations of the outermost
	// region open now.
	wrote     map[string]bool
	regionOps int
}

// New wraps mem, which must be crashable when opts.Clones is set.
func New(mem *vfs.MemFS, opts Options) *Recorder {
	r := &Recorder{mem: mem, opts: opts, ordinals: map[string]int{}, writes: map[string]int{}, written: map[string]chan struct{}{}, wrote: map[string]bool{}, pebbleRE: pebbleName()}
	r.fs = errorfs.Wrap(&gatedMem{MemFS: mem, gate: &r.cloneGate}, r)
	return r
}

// gatedMem is the in-memory filesystem under the injector, with the two calls
// that re-enter MemFS's clone mutex excluded from CrashClone
// (Recorder.cloneGate): Lock calls Create, and ReuseForWrite calls Rename,
// each while holding that mutex for reading. The gate sits below the
// injector, not around it: the injector's own hook for ReuseForWrite is a kill
// point that takes the gate for writing.
type gatedMem struct {
	*vfs.MemFS
	gate *sync.RWMutex
}

// Unwrap lets vfs.Root see the MemFS underneath: the boot's state-directory
// logic tells the in-memory filesystem from the real one by its root type.
func (g *gatedMem) Unwrap() vfs.FS { return g.MemFS }

// Lock implements vfs.FS.
func (g *gatedMem) Lock(name string) (io.Closer, error) {
	g.gate.RLock()
	defer g.gate.RUnlock()
	return g.MemFS.Lock(name)
}

// ReuseForWrite implements vfs.FS.
func (g *gatedMem) ReuseForWrite(oldname, newname string, category vfs.DiskWriteCategory) (vfs.File, error) {
	g.gate.RLock()
	defer g.gate.RUnlock()
	return g.MemFS.ReuseForWrite(oldname, newname, category)
}

// FS is the recording filesystem.
func (r *Recorder) FS() vfs.FS { return r.fs }

// Mem is the underlying in-memory filesystem.
func (r *Recorder) Mem() *vfs.MemFS { return r.mem }

// Seams is a boot's bootseam.Seams over this recorder.
func (r *Recorder) Seams() *bootseam.Seams {
	return &bootseam.Seams{FS: r.fs, Labels: r, Shared: &r.shared}
}

// Enter opens a region (bootseam.Labeler); the outer label wins.
func (r *Recorder) Enter(label string) func() {
	r.mu.Lock()
	if r.depth == 0 {
		r.label = label
		r.regionOps = 0
	}
	r.depth++
	r.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			r.mu.Lock()
			r.depth--
			if r.depth == 0 {
				if r.regionOps > 0 && !r.frozen {
					r.markWritten(r.label)
				}
				r.label = ""
			}
			r.mu.Unlock()
		})
	}
}

// Freeze ends the boot's window: operations after it are neither recorded,
// cloned nor failed. The crash-matrix kit freezes at readiness, the end of
// 06 §6.5.1's writer table, so the shutdown that follows (the store's close
// and the WAL sync it makes) is no boot writer's.
func (r *Recorder) Freeze() {
	r.mu.Lock()
	r.frozen = true
	r.mu.Unlock()
}

// Written returns a channel closed once a region labelled label has exited
// after recording at least one durable operation: the labelled write has been
// made whole (all its operations, its syncs included, are recorded and each
// kill point cloned). It is closed at once when one already has. A wait on it
// synchronises on the write itself, so a test that must see a writer racing
// another goroutine waits for the writer instead of retrying boots until the
// race goes its way. A frozen recorder records nothing more, so a channel not
// closed by then never is.
func (r *Recorder) Written(label string) <-chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	ch, ok := r.written[label]
	if !ok {
		ch = make(chan struct{})
		r.written[label] = ch
		if r.wrote[label] {
			close(ch)
		}
	}
	return ch
}

// markWritten records that a region labelled label wrote, closing its Written
// channel when one is open. r.mu is held.
func (r *Recorder) markWritten(label string) {
	r.wrote[label] = true
	ch, ok := r.written[label]
	if !ok {
		return
	}
	select {
	case <-ch:
	default:
		close(ch)
	}
}

// Events is every durable operation recorded so far.
func (r *Recorder) Events() []Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Event(nil), r.events...)
}

// Clones is every kill point's clone, in order.
func (r *Recorder) Clones() []Clone {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Clone(nil), r.clones...)
}

// String implements errorfs.Injector.
func (r *Recorder) String() string { return "bootseamtest.Recorder" }

// MaybeError implements errorfs.Injector: it records each durable operation
// with its label, clones before a kill point, and injects Fail's error.
func (r *Recorder) MaybeError(op errorfs.Op) error {
	if !durable(op.Kind) {
		return nil
	}
	r.mu.Lock()
	if r.frozen {
		r.mu.Unlock()
		return nil
	}
	ev := Event{Seq: len(r.events), Kind: op.Kind, Path: op.Path, Engine: r.engine(op)}
	switch {
	case r.depth > 0:
		ev.Label = r.label
	case ev.Engine && !walWrite(op):
		ev.Label = LabelPebble
	}
	if !ev.Engine {
		ev.Ordinal = r.ordinals[ev.Label]
		if isWrite(ev.Kind) {
			ev.Write = r.writes[ev.Label]
			r.writes[ev.Label]++
		} else {
			r.ordinals[ev.Label]++
			r.writes[ev.Label] = 0
		}
		ev.PebbleFatal = inRotateWAL()
	}
	r.events = append(r.events, ev)
	if ev.Kill() && (r.opts.Clones || r.opts.CloneIf != nil && r.opts.CloneIf(ev)) {
		r.cloneGate.Lock()
		clone := r.mem.CrashClone(vfs.CrashCloneCfg{})
		mixed := make([]Clone, 0, len(r.opts.MixedSeeds))
		for _, seed := range r.opts.MixedSeeds {
			mixed = append(mixed, Clone{Event: ev, FS: r.mixedClone(seed, ev.Seq), Mixed: true, Seed: seed})
		}
		r.cloneGate.Unlock()
		r.clones = append(r.clones, Clone{Event: ev, FS: clone})
		r.clones = append(r.clones, mixed...)
	}
	if r.depth > 0 {
		r.regionOps++
	}
	fail := r.opts.Fail
	r.mu.Unlock()
	if fail != nil {
		return fail(ev)
	}
	return nil
}

// mixedClone is a crash clone in which each unsynced entry and block is kept
// with probability MixedPercent, from a generator seeded with seed and seq.
func (r *Recorder) mixedClone(seed uint64, seq int) *vfs.MemFS {
	pct := r.opts.MixedPercent
	if pct <= 0 {
		pct = DefaultMixedPercent
	}
	return r.mem.CrashClone(vfs.CrashCloneCfg{UnsyncedDataPercent: pct, RNG: rand.New(rand.NewPCG(seed, uint64(seq)))})
}

// Settled is the crash clone a crash just after the last operation recorded
// would leave (the minimal kind: exactly what was synced). A cell takes it
// when a call has returned, to assert that what the call acknowledged is
// durable: the pre-call clones cannot show that, because each is taken before
// an operation and the last is before the last operation. Its Event is the
// operation after the last, with the label "settled".
func (r *Recorder) Settled() Clone {
	r.mu.Lock()
	defer r.mu.Unlock()
	return Clone{Event: Event{Seq: len(r.events), Label: LabelSettled}, FS: r.mem.CrashClone(vfs.CrashCloneCfg{})}
}

// engine reports an operation of Pebble's engine (Event.Engine); r.mu is
// held.
func (r *Recorder) engine(op errorfs.Op) bool {
	if r.pebbleRE.MatchString(filepath.Base(op.Path)) {
		return true
	}
	sync := op.Kind == errorfs.OpFileSync || op.Kind == errorfs.OpFileSyncData || op.Kind == errorfs.OpFileSyncTo
	for _, store := range r.opts.Stores {
		switch {
		case (sync || op.Kind == errorfs.OpMkdirAll) && op.Path == store:
			return true
		case sync && r.depth == 0 && strings.HasPrefix(store, strings.TrimSuffix(op.Path, string(filepath.Separator))+string(filepath.Separator)):
			return true
		}
	}
	return false
}

// isWrite reports a write to an open file (Event.Write).
func isWrite(k errorfs.OpKind) bool {
	return k == errorfs.OpFileWrite || k == errorfs.OpFileWriteAt
}

// durable reports an operation that changes the filesystem.
func durable(k errorfs.OpKind) bool {
	switch k {
	case errorfs.OpCreate, errorfs.OpLink, errorfs.OpRemove, errorfs.OpRemoveAll, errorfs.OpRename,
		errorfs.OpReuseForWrite, errorfs.OpMkdirAll, errorfs.OpFileWrite, errorfs.OpFileWriteAt,
		errorfs.OpFileSync, errorfs.OpFileSyncData, errorfs.OpFileSyncTo:
		return true
	}
	return false
}

// pebbleName is the base name of one of Pebble's own files.
func pebbleName() *regexp.Regexp {
	return regexp.MustCompile(`^(\d+\.(sst|log|blob)|MANIFEST-\d+|OPTIONS-\d+|marker\..+|LOCK|CURRENT|.+\.dbtmp)$`)
}

// walWrite is a write or sync of a WAL file: a batch's commit, which carries
// the batch's label and is unlabelled outside a region.
func walWrite(op errorfs.Op) bool {
	if filepath.Ext(op.Path) != ".log" {
		return false
	}
	switch op.Kind {
	case errorfs.OpFileWrite, errorfs.OpFileWriteAt, errorfs.OpFileSync, errorfs.OpFileSyncData, errorfs.OpFileSyncTo:
		return true
	}
	return false
}
