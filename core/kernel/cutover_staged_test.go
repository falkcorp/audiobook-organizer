// file: core/kernel/cutover_staged_test.go
// version: 1.0.0
// guid: deed49ec-623a-4b66-b715-b54a0a0fd765
// last-edited: 2026-11-28

package kernel

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	cpebble "github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"

	"github.com/falkcorp/mediacore/internal/bootseam"
	ipebble "github.com/falkcorp/mediacore/internal/pebble"
	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/datamigrate"
	"github.com/falkcorp/mediacore/tasks"
)

// A staged cutover, prod's shape (the scoped "cutover started" rule, 05-storage
// §5S.3.13 "When"): owner wayne meets its cutover in stages, each a release.
// Stage 1 raises wayne to level 1 with A (wayne.batcave-import); stage 2 to
// level 2 with B (wayne.arkham-import); stage 3 to level 3 with C
// (wayne.gotham-import). Each hook step's Preflight is a spy that counts its
// calls, so a cell sees which ran. A's always reports one blocker once the
// fixture is drained (real M2 on a store it already drained); B's reports every
// "arkham:bad:" row, which its Step also fails on, and its DeleteBlocker
// removes; C reports nothing.

const (
	stagedA = "wayne.batcave-import"
	stagedB = "wayne.arkham-import"
	stagedC = "wayne.gotham-import"
)

// stagedRows are the legacy rows every stage starts from, written by the
// build before stage 1 (every claim read-write).
var stagedRows = map[string]string{
	"batcave:cave/001": "Batmobile blueprints",
	"arkham:bad:joker": "Joker venom formula",
	"arkham:ok:harley": "Harley Quinn's case file",
	"gotham:gcpd/001":  "Commissioner Gordon's notes",
}

type stagedFixture struct {
	t        *testing.T
	h        *swapHost
	drained  atomic.Bool // A's Preflight reports its blocker
	cleanB   atomic.Bool // B's Preflight reports nothing (the step still fails on a bad row)
	calls    map[string]*atomic.Int32
	log      bytes.Buffer
	logMu    lockedWriter
	families map[string]string
}

// lockedWriter serialises writes to a buffer shared by the kernel's loggers.
type lockedWriter struct {
	mu  chan struct{}
	buf *bytes.Buffer
}

func (w lockedWriter) Write(p []byte) (int, error) {
	w.mu <- struct{}{}
	defer func() { <-w.mu }()
	return w.buf.Write(p)
}

func (w lockedWriter) String() string {
	w.mu <- struct{}{}
	defer func() { <-w.mu }()
	return w.buf.String()
}

// newStagedEmpty is the fixture over a host with no store yet.
func newStagedEmpty(t *testing.T) *stagedFixture {
	t.Helper()
	f := &stagedFixture{t: t, h: newSwapHost(t), calls: map[string]*atomic.Int32{stagedA: {}, stagedB: {}, stagedC: {}},
		families: map[string]string{stagedA: "batcave:", stagedB: "arkham:", stagedC: "gotham:"}}
	f.logMu = lockedWriter{mu: make(chan struct{}, 1), buf: &f.log}
	return f
}

// newStaged seeds the legacy rows under the pre-cutover build (level 0) and
// returns the fixture.
func newStaged(t *testing.T) *stagedFixture {
	t.Helper()
	f := newStagedEmpty(t)
	k := f.h.mustBoot(f.config(0))
	lr, _ := k.store.db.Legacy("wayne")
	b := lr.NewBatch()
	for key, v := range stagedRows {
		if err := b.Set([]byte(key), []byte(v)); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.Commit(f.h.ctx, storage.Sync); err != nil {
		t.Fatal(err)
	}
	f.h.close(k)
	return f
}

// step is one stage's hook step: raising wayne to level, its source the
// family's legacy rows, After its own level step (version = level).
func (f *stagedFixture) step(id string, level int) datamigrate.DataMigration {
	prefix := f.families[id]
	end := prefix[:len(prefix)-1] + ";"
	after := []storage.StepRef{{Owner: "wayne", Version: level}}
	if id == stagedB {
		after = append(after, storage.StepRef{Owner: "wayne", DataMigration: stagedA})
	}
	if id == stagedC {
		after = append(after, storage.StepRef{Owner: "wayne", DataMigration: stagedB})
	}
	return datamigrate.DataMigration{
		ID: id, Owner: "wayne", Description: "import " + prefix + " rows",
		Source:      []storage.Range{{Start: []byte(prefix), End: []byte(end)}},
		Parallelism: tasks.Sequential("test: one shard"), Mode: datamigrate.BootBlocking,
		Compat: storage.Breaking, Cutover: true, RaisesLevel: level, After: after,
		Preflight: func(ctx context.Context, r storage.Reader) ([]datamigrate.Blocker, error) {
			f.calls[id].Add(1)
			switch {
			case id == stagedA && f.drained.Load():
				return []datamigrate.Blocker{{Key: []byte("batcave:drained"), Family: "wayne.batcave", Reason: "source drained",
					Fix: "storage cutover-blockers delete"}}, nil
			case id == stagedB && !f.cleanB.Load():
				var out []datamigrate.Blocker
				for kv, err := range r.Scan(ctx, storage.ScanOptions{Start: []byte("arkham:bad:"), End: []byte("arkham:bad;")}) {
					if err != nil {
						return nil, err
					}
					out = append(out, datamigrate.Blocker{Key: bytes.Clone(kv.Key), Family: "wayne.arkham", Reason: "an inmate file that does not decode",
						Fix: "storage cutover-blockers delete"})
				}
				return out, nil
			}
			return nil, nil
		},
		DeleteBlocker: func(_ context.Context, b *storage.Batch, key []byte) ([]string, error) {
			return nil, b.Delete(key)
		},
		Step: func(ctx context.Context, kv storage.KV, w *datamigrate.StepWriter) error {
			if strings.HasPrefix(string(kv.Key), "arkham:bad:") {
				return errors.New("the Joker's file does not decode")
			}
			if err := w.Delete(kv.Key); err != nil {
				return err
			}
			w.Count("imported")
			return nil
		},
	}
}

// config is the build of stage level: wayne at that level with its level
// steps, the families of the stages up to it retired, and those stages'
// hook steps. Level 0 is the pre-cutover build.
func (f *stagedFixture) config(level int) Config {
	ids := []string{stagedA, stagedB, stagedC}[:level]
	m := mod("wayne", nil).with(func(m *module.Manifest) {
		m.Storage = wayneSpec(level)
		m.DataMigrations = nil
		for i, id := range ids {
			m.DataMigrations = append(m.DataMigrations, f.step(id, i+1))
		}
	})
	c := testConfig(f.t, m)
	c.Logger = slog.New(slog.NewTextHandler(f.logMu, nil))
	c.StoragePath, c.StateDir = f.h.db, f.h.state
	return c
}

// wayneSpec is wayne's storage spec in stage level's build: that level, its
// level steps at versions 1..level, the families of the stages up to it
// retired and the rest read-write.
func wayneSpec(level int) storage.Spec {
	spec := storage.Spec{Keyspace: true, Level: level}
	for i, prefix := range []string{"batcave:", "arkham:", "gotham:"} {
		mode := storage.ClaimReadWrite
		if i < level {
			mode = storage.ClaimRetired
		}
		spec.Claims = append(spec.Claims, storage.Claim{Prefix: prefix, Mode: mode, Description: "Wayne Enterprises' " + prefix + " rows"})
	}
	for l := 1; l <= level; l++ {
		var after []storage.StepRef
		if l > 1 {
			after = []storage.StepRef{{Owner: "wayne", Version: l - 1}}
		}
		spec.Migrations = append(spec.Migrations, storage.LevelStep("wayne", l, l, after...))
	}
	return spec
}

// served boots stage level's build to completion and closes it.
func (f *stagedFixture) served(level int) {
	f.t.Helper()
	f.h.close(f.h.mustBoot(f.config(level)))
}

// state is wayne's committed level and each hook step's record state ("" =
// none), read from the closed store opened read-only, through
// CutoverStepStates (Offline refuses a store with a pending level step).
func (f *stagedFixture) state(c Config) (int, map[string]string) {
	f.t.Helper()
	ctx := f.h.ctx
	k, err := offlineKernel(c)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = k.closeOffline(context.Background()) }()
	opts, err := k.storageOptions(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	opts.ReadOnly, opts.DataSteps = true, nil
	o, err := storage.Open(ctx, opts)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = o.Close() }()
	var steps []storage.CutoverStep
	for i, id := range []string{stagedA, stagedB, stagedC} {
		steps = append(steps, storage.CutoverStep{ID: id, Owner: "wayne", HasPreflight: true, RaisesLevel: 10 + i}) // a level never reached: By reports the record alone
	}
	states, err := o.CutoverStepStates(ctx, steps)
	if err != nil {
		f.t.Fatal(err)
	}
	recs := map[string]string{}
	for _, s := range states {
		recs[s.ID], _ = strings.CutPrefix(s.By, "record ")
		if !strings.HasPrefix(s.By, "record ") {
			recs[s.ID] = ""
		}
	}
	return o.Levels()["wayne"], recs
}

// snapshot is what a boot that refuses at P4a must leave alone: the
// checkpoint area's entries, whether the pointer exists, and every c/ key
// with its value.
func (f *stagedFixture) snapshot() (cps []string, ptr bool, core map[string]string) {
	f.t.Helper()
	entries, _ := os.ReadDir(filepath.Join(filepath.Dir(f.h.db), ".mediacore-checkpoints"))
	for _, e := range entries {
		cps = append(cps, e.Name())
	}
	_, err := os.Stat(f.h.db + ".migration-checkpoint")
	raw, rerr := cpebble.Open(f.h.db, &cpebble.Options{ReadOnly: true, Logger: quietPebble{}})
	if rerr != nil {
		f.t.Fatal(rerr)
	}
	defer func() { _ = raw.Close() }()
	it, ierr := raw.NewIter(&cpebble.IterOptions{LowerBound: []byte("c/"), UpperBound: []byte("c0")})
	if ierr != nil {
		f.t.Fatal(ierr)
	}
	core = map[string]string{}
	for it.First(); it.Valid(); it.Next() {
		core[string(it.Key())] = string(it.Value())
	}
	if cerr := it.Close(); cerr != nil {
		f.t.Fatal(cerr)
	}
	return cps, err == nil, core
}

// legacyLeft is the legacy keys under prefix still in the closed store.
func (f *stagedFixture) legacyLeft(prefix string) []string {
	f.t.Helper()
	raw, err := cpebble.Open(f.h.db, &cpebble.Options{ReadOnly: true, Logger: quietPebble{}})
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	it, err := raw.NewIter(&cpebble.IterOptions{LowerBound: []byte(prefix), UpperBound: []byte(prefix[:len(prefix)-1] + ";")})
	if err != nil {
		f.t.Fatal(err)
	}
	var out []string
	for it.First(); it.Valid(); it.Next() {
		out = append(out, string(it.Key()))
	}
	if err := it.Close(); err != nil {
		f.t.Fatal(err)
	}
	return out
}

func (f *stagedFixture) resetCalls() {
	for _, c := range f.calls {
		c.Store(0)
	}
}

// TestPreflight_StagedStore_PendingFilterAndBlockedBoot (the scoped rule's
// boot and cutover-blockers on prod's shape; design §9.4, cells a3, a4):
// wayne at level 1 with A done meets the stage-2 build (A and B, level 2).
//
//   - storage cutover-blockers list runs B's Preflight only and lists B's
//     row; A's spy is never called (a3);
//   - the boot refuses with ErrCutoverBlocked (exit 78) listing exactly B's
//     row, A's spy not called, nothing written (no new checkpoint, pointer or
//     core key), wayne still at 1 and no B record (a4);
//   - after the operator deletes the row with storage cutover-blockers
//     delete, the next boot passes the preflight (logging skipped_done=[A]),
//     raises wayne to 2 and imports B's other row with B done.
func TestPreflight_StagedStore_PendingFilterAndBlockedBoot(t *testing.T) {
	f := newStaged(t)
	f.served(1)
	if level, recs := f.state(f.config(1)); level != 1 || recs[stagedA] != "done" || recs[stagedB] != "" {
		t.Fatalf("fixture: after stage 1 wayne=%d records %v, want 1 with A done", level, recs)
	}
	f.drained.Store(true)
	f.resetCalls()
	c := f.config(2)

	t.Run("a3 list runs B's preflight only", func(t *testing.T) {
		cb, err := OpenCutoverBlockers(f.h.ctx, c, true, CutoverBlockersOptions{})
		if err != nil {
			t.Fatalf("open on prod's shape = %v, want it to open (B pending)", err)
		}
		got, err := cb.List(f.h.ctx)
		if cerr := cb.Close(); cerr != nil {
			t.Fatal(cerr)
		}
		if err != nil || !slices.Equal(blockerKeys(got), []string{"arkham:bad:joker"}) {
			t.Fatalf("list = %v, %v; want B's row alone", blockerKeys(got), err)
		}
		if n := f.calls[stagedA].Load(); n != 0 {
			t.Errorf("A's Preflight ran %d times on a store where A is done", n)
		}
		if n := f.calls[stagedB].Load(); n == 0 {
			t.Error("B's Preflight did not run")
		}
	})

	f.resetCalls()
	cps, ptr, core := f.snapshot()
	_, err := f.h.boot(c)
	if !errors.Is(err, storage.ErrCutoverBlocked) || ExitCode(err) != ExitConfig {
		t.Fatalf("boot 1 = %v (exit %d), want ErrCutoverBlocked and exit %d", err, ExitCode(err), ExitConfig)
	}
	be, ok := errors.AsType[*storage.CutoverBlockedError](err)
	if !ok || !slices.Equal(blockerKeys(be.Blockers), []string{"arkham:bad:joker"}) || be.Blockers[0].Step != stagedB {
		t.Fatalf("boot 1 blockers = %+v, want exactly B's arkham:bad:joker", err)
	}
	if n := f.calls[stagedA].Load(); n != 0 {
		t.Errorf("boot 1 ran A's Preflight %d times; A is done", n)
	}
	if cps2, ptr2, core2 := f.snapshot(); !slices.Equal(cps, cps2) || ptr != ptr2 || !maps.Equal(core, core2) {
		t.Errorf("boot 1's refusal wrote: checkpoints %v -> %v, pointer %t -> %t, core keys changed %t", cps, cps2, ptr, ptr2, !maps.Equal(core, core2))
	}
	if level, recs := f.state(c); level != 1 || recs[stagedB] != "" {
		t.Fatalf("after the refusal wayne=%d, B record %q; want 1 and none", level, recs[stagedB])
	}

	cb, err := OpenCutoverBlockers(f.h.ctx, c, false, CutoverBlockersOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cb.Delete(f.h.ctx, []byte("arkham:bad:joker"), "alfred"); err != nil {
		t.Fatal(errors.Join(err, cb.Close()))
	}
	if err := cb.Close(); err != nil {
		t.Fatal(err)
	}

	f.resetCalls()
	before := f.logMu.String()
	f.h.close(f.h.mustBoot(c))
	if n := f.calls[stagedA].Load(); n != 0 {
		t.Errorf("boot 2 ran A's Preflight %d times", n)
	}
	level, recs := f.state(c)
	if level != 2 || recs[stagedB] != "done" || recs[stagedA] != "done" {
		t.Fatalf("after boot 2 wayne=%d records %v, want 2 with A and B done", level, recs)
	}
	if left := f.legacyLeft("arkham:"); len(left) != 0 {
		t.Errorf("after boot 2 arkham rows %v remain, want harley imported", left)
	}
	logged := strings.TrimPrefix(f.logMu.String(), before)
	passed := ""
	for line := range strings.SplitSeq(logged, "\n") {
		if strings.Contains(line, "cutover preflight passed") {
			passed = line
		}
	}
	if !strings.Contains(passed, "skipped_done=") || !strings.Contains(passed, stagedA) || strings.Contains(passed, stagedB) {
		t.Errorf("boot 2's passed line = %q, want skipped_done naming A only", passed)
	}
}

// TestPreflight_StagedStore_ResumingBootRunsNoPreflight (b3): with B in
// progress (its step failed on a row, leaving a non-done record) the stage-3
// build, which adds a pending C, runs no Preflight at all: not B's and not
// C's. The boot logs the skip naming B; the cutover-blockers open refuses
// naming B as started. A boot that skipped only the started step would run
// C's.
func TestPreflight_StagedStore_ResumingBootRunsNoPreflight(t *testing.T) {
	f := newStaged(t)
	f.served(1)
	f.cleanB.Store(true) // B's Preflight lets the bad row through; its Step fails on it
	if _, err := f.h.boot(f.config(2)); err == nil {
		t.Fatal("stage 2 with the bad row succeeded; the fixture needs B to fail")
	}
	if level, recs := f.state(f.config(2)); recs[stagedB] == "" || recs[stagedB] == "done" {
		t.Fatalf("fixture: wayne=%d B record %q, want B in progress", level, recs[stagedB])
	}
	f.cleanB.Store(false)
	f.drained.Store(true)
	f.resetCalls()
	c := f.config(3)
	before := f.logMu.String()
	_, _ = f.h.boot(c) // B resumes and fails on the same row again; only the preflight is under test
	for id, n := range f.calls {
		if n.Load() != 0 {
			t.Errorf("the resuming boot ran %s's Preflight %d times", id, n.Load())
		}
	}
	logged := strings.TrimPrefix(f.logMu.String(), before)
	if !strings.Contains(logged, "cutover preflight skipped") || !strings.Contains(logged, fmt.Sprintf("cutover step %s is in progress", stagedB)) {
		t.Errorf("the resuming boot's log = %q, want the skip naming B in progress", logged)
	}
	_, err := OpenCutoverBlockers(f.h.ctx, c, true, CutoverBlockersOptions{})
	if !errors.Is(err, storage.ErrCutoverStarted) || !strings.Contains(err.Error(), "cutover step "+stagedB+" has started") {
		t.Errorf("open with B in progress = %v, want ErrCutoverStarted naming B", err)
	}
}

// TestDryRun_StagedStore_ListsThePendingStepsBlockers (a6): migrate
// --dry-run over prod's shape (A done at level 1) with the stage-2 build
// reports B's blocker in its first section, from B's Preflight only, and
// --estimate does the same over the live store.
func TestDryRun_StagedStore_ListsThePendingStepsBlockers(t *testing.T) {
	f := newStaged(t)
	f.served(1)
	f.drained.Store(true)
	c := f.config(2)
	migs := []datamigrate.DataMigration{f.step(stagedA, 1), f.step(stagedB, 2)}
	for _, estimate := range []bool{false, true} {
		t.Run(fmt.Sprintf("estimate=%t", estimate), func(t *testing.T) {
			f.resetCalls()
			rep, err := DryRun(f.h.ctx, c, DryRunOptions{Estimate: estimate, Migrations: migs})
			if !estimate && !errors.Is(err, storage.ErrCutoverBlocked) {
				t.Fatalf("dry run = %v, want ErrCutoverBlocked", err)
			}
			if rep == nil || !slices.Equal(blockerKeys(rep.Blockers), []string{"arkham:bad:joker"}) {
				t.Fatalf("report blockers = %+v, want B's row alone", rep)
			}
			if n := f.calls[stagedA].Load(); n != 0 {
				t.Errorf("the dry run ran A's Preflight %d times", n)
			}
		})
	}
}

// TestDryRun_StagedStore_SaysThePreflightWasSkipped: with B in progress the
// dry run and the estimate run no Preflight (as the resuming boot does) and
// their report says so, naming B, instead of an empty blocker section that
// reads as a clean check.
func TestDryRun_StagedStore_SaysThePreflightWasSkipped(t *testing.T) {
	f := newStaged(t)
	f.served(1)
	f.cleanB.Store(true) // B's Preflight lets the bad row through; its Step fails on it
	if _, err := f.h.boot(f.config(2)); err == nil {
		t.Fatal("stage 2 with the bad row succeeded; the fixture needs B to fail")
	}
	f.cleanB.Store(false) // B's Preflight would now block, if anything ran it
	c := f.config(2)
	migs := []datamigrate.DataMigration{f.step(stagedA, 1), f.step(stagedB, 2)}
	for _, estimate := range []bool{false, true} {
		t.Run(fmt.Sprintf("estimate=%t", estimate), func(t *testing.T) {
			f.resetCalls()
			rep, _ := DryRun(f.h.ctx, c, DryRunOptions{Estimate: estimate, Migrations: migs})
			if rep == nil {
				t.Fatal("no report")
			}
			for id, n := range f.calls {
				if n.Load() != 0 {
					t.Errorf("the dry run ran %s's Preflight %d times", id, n.Load())
				}
			}
			if len(rep.Blockers) != 0 || rep.PreflightSkipped != "cutover step "+stagedB+" is in progress" {
				t.Fatalf("report blockers=%d skipped=%q, want none and B named", len(rep.Blockers), rep.PreflightSkipped)
			}
			if lines := strings.Join(rep.Lines(), "\n"); !strings.Contains(lines, "cutover preflight skipped: cutover step "+stagedB+" is in progress") {
				t.Errorf("report lines = %q, want the skip line naming B", lines)
			}
		})
	}
}

// TestPreflight_StagedStore_FreshInstallTwice (s1): a fresh install with the
// stage-2 build runs both hook steps' Preflights over the empty legacy range
// (as before this rule: nothing has started), then the fresh-install batch
// leaves wayne at 2 with A and B done. The second boot runs no Preflight:
// both steps are done, not in progress by level.
func TestPreflight_StagedStore_FreshInstallTwice(t *testing.T) {
	f := newStagedEmpty(t)
	f.drained.Store(true) // A would block if its Preflight ran on the second boot
	c := f.config(2)
	f.drained.Store(false)
	f.h.close(f.h.mustBoot(c))
	if a, b := f.calls[stagedA].Load(), f.calls[stagedB].Load(); a != 1 || b != 1 {
		t.Errorf("the fresh install ran A's Preflight %d and B's %d times, want 1 each", a, b)
	}
	level, recs := f.state(c)
	if level != 2 || recs[stagedA] != "done" || recs[stagedB] != "done" {
		t.Fatalf("after the fresh install wayne=%d records %v, want 2 with A and B done", level, recs)
	}
	f.drained.Store(true)
	f.resetCalls()
	before := f.logMu.String()
	f.h.close(f.h.mustBoot(c))
	for id, n := range f.calls {
		if n.Load() != 0 {
			t.Errorf("the second boot ran %s's Preflight %d times", id, n.Load())
		}
	}
	if logged := strings.TrimPrefix(f.logMu.String(), before); strings.Contains(logged, "cutover preflight skipped") {
		t.Errorf("the second boot logged a skip (a resuming boot) on a finished fresh install: %q", logged)
	}
}

// TestPreflight_StagedStore_FreshInstallBatchRecordsTheHookSteps (s1, the
// fresh-install batch alone): Prepare on an empty store stamps wayne at 2 in
// one batch. Closed before Migrate runs any step (a kill right after that
// batch), the store reads A and B done, not in progress by the level the batch
// stamped: the batch records every registered data step done with the stamps.
func TestPreflight_StagedStore_FreshInstallBatchRecordsTheHookSteps(t *testing.T) {
	f := newStagedEmpty(t)
	mem := roomy(vfs.NewMem())
	ctx := context.Background()
	owners := []storage.OwnerSpec{{Owner: "wayne", Enabled: true, Spec: wayneSpec(2)}}
	discard := slog.New(slog.DiscardHandler)
	dms, err := NewDataMigrations(DataMigrationsConfig{Build: "batcomputer-2", Logger: discard, LevelStep: LevelStep,
		Preflight: CutoverPreflight(discard), Quarantine: storage.QuarantineWriter(nil)}, owners, f.step(stagedA, 1), f.step(stagedB, 2))
	if err != nil {
		t.Fatal(err)
	}
	o, err := storage.Open(ctx, storage.OpenOptions{Path: cutoverPath, FS: storage.FSOf(mem), Owners: owners,
		Build: "batcomputer-2", FreeSpaceMargin: 1, DataSteps: dms.Steps()})
	if err != nil {
		t.Fatal(err)
	}
	db, err := o.Prepare(ctx)
	if err != nil {
		t.Fatal(errors.Join(err, o.Close()))
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	level, states := memStates(t, mem)
	if level != 2 || len(states) != 2 || states[0].State != storage.CutoverStepDone || states[1].State != storage.CutoverStepDone {
		t.Fatalf("after the fresh-install batch wayne=%d states %+v, want 2 with A and B done", level, states)
	}
}

// cloneAt is a crash-matrix labeler that clones the store's filesystem as a
// crash would leave it (vfs.CrashClone, unsynced data dropped) at the Enter
// of its nth labelled operation, before that operation writes: the state a
// kill there leaves. nth -1 only records the labels.
type cloneAt struct {
	mu     sync.Mutex
	fs     *vfs.MemFS
	nth    int
	labels []string
	snap   *vfs.MemFS
}

func (c *cloneAt) Enter(label string) func() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.labels) == c.nth {
		c.snap = c.fs.CrashClone(vfs.CrashCloneCfg{})
	}
	c.labels = append(c.labels, label)
	return func() {}
}

func roomy(fs *vfs.MemFS) *vfs.MemFS {
	fs.TestingSetDiskUsage(vfs.DiskUsage{AvailBytes: 1 << 40, TotalBytes: 1 << 41, UsedBytes: 1 << 40})
	return fs
}

// memBoot is P4 of stage level's build over fs at storage level, as the
// kernel wires it: the cutover preflight at P4a, then Prepare and Migrate.
func (f *stagedFixture) memBoot(ctx context.Context, fs *vfs.MemFS, level int, log *slog.Logger) error {
	f.t.Helper()
	owners := []storage.OwnerSpec{{Owner: "wayne", Enabled: true, Spec: wayneSpec(level)}}
	var steps []datamigrate.DataMigration
	for i, id := range []string{stagedA, stagedB, stagedC}[:level] {
		steps = append(steps, f.step(id, i+1))
	}
	dms, err := NewDataMigrations(DataMigrationsConfig{Build: "batcomputer-2", Logger: log, LevelStep: LevelStep,
		Preflight: CutoverPreflight(log), Quarantine: storage.QuarantineWriter(nil)}, owners, steps...)
	if err != nil {
		f.t.Fatal(err)
	}
	o, err := storage.Open(ctx, storage.OpenOptions{Path: cutoverPath, FS: storage.FSOf(fs), Owners: owners,
		Build: "batcomputer-2", FreeSpaceMargin: 1, DataSteps: dms.Steps()})
	if err != nil {
		return err
	}
	if err := dms.Preflight(ctx, o); err != nil {
		return errors.Join(err, o.Close())
	}
	db, err := o.Prepare(ctx)
	if err != nil {
		return errors.Join(err, o.Close())
	}
	return errors.Join(db.Migrate(ctx), db.Close())
}

// memStates is wayne's stamp and A's and B's states on fs, opened read-only.
func memStates(t *testing.T, fs *vfs.MemFS) (int, []storage.CutoverStepState) {
	t.Helper()
	ctx := context.Background()
	o, err := storage.Open(ctx, storage.OpenOptions{Path: cutoverPath, FS: storage.FSOf(fs), ReadOnly: true, FreeSpaceMargin: 1,
		Owners: []storage.OwnerSpec{{Owner: "wayne", Enabled: true, Spec: wayneSpec(2)}}, Build: "batcomputer-2"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = o.Close() }()
	states, err := o.CutoverStepStates(ctx, []storage.CutoverStep{
		{ID: stagedA, Owner: "wayne", RaisesLevel: 1, HasPreflight: true},
		{ID: stagedB, Owner: "wayne", RaisesLevel: 2, HasPreflight: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	return o.Levels()["wayne"], states
}

// TestPreflight_StagedStore_KillWindowResumes (s5, the kernel twin of s2's
// kill window): the stage-2 boot is cut right after its level step commits
// wayne=2 and before B writes any record (the next labelled write). The
// store then reads B in progress by level with no record and no error (no
// runtime backstop refuses it), and the next boot logs the skip, runs no
// Preflight, and B resumes to done.
func TestPreflight_StagedStore_KillWindowResumes(t *testing.T) {
	f := newStagedEmpty(t)
	mem := roomy(vfs.NewCrashableMem())
	discard := slog.New(slog.DiscardHandler)
	ctx := context.Background()
	// Stage 0 writes the rows (no bad row: B runs clean), stage 1 finishes A.
	o, err := storage.Open(ctx, storage.OpenOptions{Path: cutoverPath, FS: storage.FSOf(mem), Owners: []storage.OwnerSpec{{Owner: "wayne", Enabled: true, Spec: wayneSpec(0)}},
		Build: "batcomputer-1", FreeSpaceMargin: 1})
	if err != nil {
		t.Fatal(err)
	}
	db, err := o.Prepare(ctx)
	if err == nil {
		err = db.Migrate(ctx)
	}
	if err != nil {
		t.Fatal(errors.Join(err, o.Close()))
	}
	lr, _ := db.Legacy("wayne")
	b := lr.NewBatch()
	for _, k := range []string{"batcave:cave/001", "arkham:ok:harley", "arkham:ok:ivy"} {
		if err := b.Set([]byte(k), []byte("a Wayne Enterprises file")); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(b.Commit(ctx, storage.Sync), db.Close()); err != nil {
		t.Fatal(err)
	}
	if err := f.memBoot(ctx, mem, 1, discard); err != nil {
		t.Fatal(err)
	}

	// The clean stage-2 run's labels, on a copy, locate the level step's commit.
	rec := &cloneAt{fs: roomy(mem.CrashClone(vfs.CrashCloneCfg{})), nth: -1}
	if err := f.memBoot(bootseam.With(ctx, &bootseam.Seams{FS: rec.fs, Labels: rec}), rec.fs, 2, discard); err != nil {
		t.Fatalf("the clean stage-2 run: %v", err)
	}
	first := slices.Index(rec.labels, "storage.step.batch")
	if first < 0 {
		t.Fatalf("no storage.step.batch in the stage-2 run's labels %q", rec.labels)
	}
	kill := &cloneAt{fs: roomy(mem.CrashClone(vfs.CrashCloneCfg{})), nth: first + 1}
	if err := f.memBoot(bootseam.With(ctx, &bootseam.Seams{FS: kill.fs, Labels: kill}), kill.fs, 2, discard); err != nil {
		t.Fatalf("the stage-2 run to clone: %v", err)
	}
	if kill.snap == nil {
		t.Fatalf("no clone taken at label %d of %q", first+1, kill.labels)
	}
	crashed := roomy(kill.snap)
	level, states := memStates(t, crashed)
	if level != 2 || states[0].State != storage.CutoverStepDone || states[1].State != storage.CutoverStepInProgress || states[1].Record != "" {
		t.Fatalf("at the kill after label %d (%q) wayne=%d states %+v; want 2 with A done and B in progress by level, no record", first, rec.labels, level, states)
	}

	f.drained.Store(true)
	f.resetCalls()
	var logged bytes.Buffer
	log := slog.New(slog.NewTextHandler(lockedWriter{mu: make(chan struct{}, 1), buf: &logged}, nil))
	if err := f.memBoot(ctx, crashed, 2, log); err != nil {
		t.Fatalf("the resuming boot = %v, want B resumed to done", err)
	}
	for id, n := range f.calls {
		if n.Load() != 0 {
			t.Errorf("the resuming boot ran %s's Preflight %d times", id, n.Load())
		}
	}
	if !strings.Contains(logged.String(), "cutover preflight skipped") || !strings.Contains(logged.String(), stagedB+" is in progress") {
		t.Errorf("the resuming boot's log = %q, want the skip naming B", logged.String())
	}
	if level, states := memStates(t, crashed); level != 2 || states[1].State != storage.CutoverStepDone {
		t.Fatalf("after the resuming boot wayne=%d states %+v, want B done", level, states)
	}
}

// TestPreflight_StagedStore_RestoredCheckpointIsPendingAgain (s4): wayne at
// level 1 with A done meets the stage-2 build, which checkpoints the store,
// raises wayne to 2 and finishes B. storage restore-offline of that
// checkpoint puts back the level-1 store. B is pending again (its state is
// read from the restored store's committed stamp and records, not from
// anything the finished upgrade left behind), so the next stage-2 boot runs
// B's Preflight, which reports the Joker's row planted after the restore,
// and refuses; with the row deleted it runs B to done. The refused boot
// runs with the level sidecar planted at 2, ahead of the restored stamp (a
// crash between the sidecar and the stamp leaves that, and the guard
// tolerates it while the build supports the level): a state read from the
// sidecar, or from the larger of the two, reads B in progress and skips the
// Preflight.
func TestPreflight_StagedStore_RestoredCheckpointIsPendingAgain(t *testing.T) {
	f := newStaged(t)
	f.served(1)
	// B's Step fails on the Joker's row; the stage-2 run that the restore
	// undoes must finish, so the row goes first, under the stage-1 build
	// (arkham: is read-write there).
	f.legacyWrite(f.config(1), func(b *storage.Batch) error { return b.Delete([]byte("arkham:bad:joker")) })
	c := f.config(2)
	f.served(2)
	if level, recs := f.state(c); level != 2 || recs[stagedA] != "done" || recs[stagedB] != "done" {
		t.Fatalf("fixture: after stage 2 wayne=%d records %v, want 2 with A and B done", level, recs)
	}
	cp := f.h.pointer()
	if _, err := RestoreOffline(f.h.ctx, c, RestoreOfflineRequest{Checkpoint: cp, AcceptLoss: true}); err != nil {
		t.Fatalf("restore-offline of stage 2's checkpoint %s: %v", cp, err)
	}
	level, recs := f.state(c)
	if level != 1 || recs[stagedA] != "done" || recs[stagedB] != "" {
		t.Fatalf("after the restore wayne=%d records %v, want 1 with A done and no B record", level, recs)
	}
	f.legacyWrite(f.config(1), func(b *storage.Batch) error {
		return b.Set([]byte("arkham:bad:joker"), []byte("Joker venom formula"))
	})

	f.sidecarLevel(2)
	f.drained.Store(true)
	f.resetCalls()
	_, err := f.h.boot(c)
	f.sidecarLevel(1)
	var blocked *storage.CutoverBlockedError
	if !errors.As(err, &blocked) || ExitCode(err) != 78 {
		t.Fatalf("the restored store's stage-2 boot = %v, want ErrCutoverBlocked (exit 78): B is pending again", err)
	}
	if got := blockerKeys(blocked.Blockers); !slices.Equal(got, []string{"arkham:bad:joker"}) {
		t.Errorf("blockers = %v, want B's row only", got)
	}
	if a, b := f.calls[stagedA].Load(), f.calls[stagedB].Load(); a != 0 || b != 1 {
		t.Errorf("the boot ran A's Preflight %d and B's %d times, want 0 and 1", a, b)
	}

	f.legacyWrite(f.config(1), func(b *storage.Batch) error { return b.Delete([]byte("arkham:bad:joker")) })
	f.served(2)
	if level, recs := f.state(c); level != 2 || recs[stagedB] != "done" {
		t.Fatalf("after the fix wayne=%d records %v, want 2 with B done", level, recs)
	}
}

// sidecarLevel writes wayne's level into the closed store's level sidecar,
// leaving every other owner's entry as it is.
func (f *stagedFixture) sidecarLevel(level int) {
	f.t.Helper()
	levels, _, err := ipebble.ReadLevels(vfs.Default, f.h.db)
	if err != nil {
		f.t.Fatal(err)
	}
	if levels == nil {
		levels = map[string]int{}
	}
	levels["wayne"] = level
	if err := ipebble.WriteLevels(vfs.Default, f.h.db, levels); err != nil {
		f.t.Fatal(err)
	}
}

// legacyWrite commits one batch to wayne's legacy range under build c (a
// build whose claim on the rows is read-write).
func (f *stagedFixture) legacyWrite(c Config, write func(*storage.Batch) error) {
	f.t.Helper()
	k := f.h.mustBoot(c)
	defer f.h.close(k)
	lr, ok := k.store.db.Legacy("wayne")
	if !ok {
		f.t.Fatal("wayne has no legacy range")
	}
	b := lr.NewBatch()
	if err := write(b); err != nil {
		f.t.Fatal(err)
	}
	if err := b.Commit(f.h.ctx, storage.Sync); err != nil {
		f.t.Fatal(err)
	}
}

// TestRunPreflights_RefusesABlockerNamingAnotherStep: a pending step's
// Preflight that returns a blocker naming a done step is refused. Without the
// refusal the blocker is listed under the done step, and cutover-blockers'
// edit and Rows look the step up by Blocker.Step, so a fix or delete would run
// the done step's Fix or Delete on its imported rows. A blocker naming its own
// step, or no step, is kept under the step that found it.
func TestRunPreflights_RefusesABlockerNamingAnotherStep(t *testing.T) {
	ctx := context.Background()
	source := func(storage.Owner) (storage.Reader, error) { return nil, nil }
	pending := []storage.CutoverStepState{
		{ID: stagedA, State: storage.CutoverStepDone},
		{ID: stagedB, State: storage.CutoverStepPending},
	}
	step := func(named string) []datamigrate.DataMigration {
		return []datamigrate.DataMigration{
			{ID: stagedA, Owner: "wayne", Preflight: func(context.Context, storage.Reader) ([]datamigrate.Blocker, error) {
				t.Errorf("the done step's Preflight ran")
				return nil, nil
			}},
			{ID: stagedB, Owner: "wayne", Preflight: func(context.Context, storage.Reader) ([]datamigrate.Blocker, error) {
				return []datamigrate.Blocker{{Step: named, Key: []byte("case:file/joker"), Family: "case", Reason: "unreadable"}}, nil
			}},
		}
	}

	got, err := runPreflights(ctx, step(stagedA), pending, source)
	if err == nil || !strings.Contains(err.Error(), "preflight of "+stagedB+" returned a blocker naming step "+stagedA) {
		t.Fatalf("a blocker naming the done step = %+v, %v; want a refusal naming both steps", got, err)
	}
	for _, named := range []string{"", stagedB} {
		got, err := runPreflights(ctx, step(named), pending, source)
		if err != nil || len(got) != 1 || got[0].Step != stagedB {
			t.Errorf("a blocker with Step %q = %+v, %v; want it kept under %s", named, got, err, stagedB)
		}
	}
}
