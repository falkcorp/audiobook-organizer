// file: internal/books/cutover/identity_staged_test.go
// version: 1.0.0
// guid: b3e58769-3495-4feb-b294-e44eb9ac3fd1
// last-edited: 2026-11-29

package cutover

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/cockroachdb/pebble/v2/vfs"

	"github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/mediacore/coretest/crashmatrix"
	"github.com/falkcorp/mediacore/kernel"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/datamigrate"
)

// rigBuildF3 is the build of the first stage: books at level 1 with M2, no
// identity flip (the release prod serves).
const rigBuildF3 = "batcomputer-f3"

// realM2 is books' real M2 as the cutover build registers it, its Preflight
// counting its calls. Its importers are nil: on the staged store M2 is done,
// so neither its Step nor its Preflight may run.
func (r *idRig) realM2(calls *atomic.Int32) datamigrate.DataMigration {
	m := ConfigStep(nil, nil, ConfigStepOptions{LevelStepVersion: r.levelVersion(), DatabasePath: "/batcave/db/audiobooks.pebble"})
	pf := m.Preflight
	m.Preflight = func(ctx context.Context, src storage.Reader) ([]datamigrate.Blocker, error) {
		calls.Add(1)
		return pf(ctx, src)
	}
	return m
}

// stageOne boots the first stage over fsys: books' spec with the config flip
// only (level 1 behind books.level-1) and M2 run to done. M2 here is a
// stand-in with M2's ID, level and source that drains the source rows: the
// state a store that finished the F3 stage has, without core's config and
// secrets importers, which this rig does not build.
func (r *idRig) stageOne(t *testing.T, fsys vfs.FS) {
	t.Helper()
	ctx := context.Background()
	owners := r.owners(true)
	owners[0].Spec = NewFlipShape(FlipOptions{LevelStepVersion: r.levelVersion()}).Spec(store.BooksSpec(nil))
	var unused atomic.Int32
	m2 := r.realM2(&unused)
	m2.Preflight, m2.Verify = nil, nil
	m2.Step = func(_ context.Context, kv storage.KV, w *datamigrate.StepWriter) error { return w.Delete(kv.Key) }
	dms, err := kernel.NewDataMigrations(kernel.DataMigrationsConfig{ChunkItems: r.chunkItems, Build: rigBuildF3, Logger: slog.New(slog.DiscardHandler),
		Quarantine: storage.QuarantineWriter(nil), Preflight: kernel.CutoverPreflight(slog.New(slog.DiscardHandler))}, owners, m2)
	if err != nil {
		t.Fatal(err)
	}
	o, err := storage.Open(ctx, storage.OpenOptions{Path: rigStore, FS: storage.FSOf(fsys), Owners: owners, Build: rigBuildF3,
		FreeSpaceMargin: 1, DataSteps: dms.Steps(), Clock: crashmatrix.Now})
	if err != nil {
		t.Fatalf("stage 1 open: %v", err)
	}
	if err := dms.Preflight(ctx, o); err != nil {
		t.Fatalf("stage 1 preflight: %v", errors.Join(err, o.Close()))
	}
	db, err := o.Prepare(ctx)
	if err == nil {
		err = errors.Join(db.Migrate(ctx), db.Close())
	} else {
		err = errors.Join(err, o.Close())
	}
	if err != nil {
		t.Fatalf("stage 1 boot: %v", err)
	}
	syncTree(t, fsys, rigDir)
}

// stagedStates is books' committed level and M2's and M3's states on fsys.
func (r *idRig) stagedStates(t *testing.T, fsys vfs.FS, m2, m3 datamigrate.DataMigration) (int, []string) {
	t.Helper()
	ctx := context.Background()
	o, err := storage.Open(ctx, storage.OpenOptions{Path: rigStore, FS: storage.FSOf(fsys), Owners: r.owners(true), Build: rigBuildNew,
		ReadOnly: true, FreeSpaceMargin: 1, Clock: crashmatrix.Now})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = o.Close() }()
	states, err := o.CutoverStepStates(ctx, hookSteps(m2, m3))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, s := range states {
		out = append(out, s.ID+"="+s.State)
	}
	return o.Levels()[BooksOwner], out
}

// stagedDigest is what a refused boot of the cutover build must leave as it
// found it on a staged store: books' legacy rows and every c/ row, read
// through the cutover build's read-only open (logicalState opens as the
// pre-cutover build, which refuses a store at level 1), and the store
// directory's entries other than Pebble's own files, which an engine open
// rewrites whatever the caller writes.
func (r *idRig) stagedDigest(t *testing.T, fsys vfs.FS) map[string]string {
	t.Helper()
	ctx := context.Background()
	o, err := storage.Open(ctx, storage.OpenOptions{Path: rigStore, FS: storage.FSOf(fsys), Owners: r.owners(true), Build: rigBuildNew,
		ReadOnly: true, FreeSpaceMargin: 1, Clock: crashmatrix.Now})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = o.Close() }()
	out := map[string]string{}
	src, err := o.PreflightSource(BooksOwner)
	if err != nil {
		t.Fatal(err)
	}
	for kv, err := range src.Scan(ctx, storage.ScanOptions{}) {
		if err != nil {
			t.Fatal(err)
		}
		out["legacy "+string(kv.Key)] = string(kv.Value)
	}
	for _, step := range []string{ConfigCutoverID, IdentityCutoverID} {
		states, err := o.CutoverStepStates(ctx, []storage.CutoverStep{{Owner: BooksOwner, ID: step, RaisesLevel: 99, HasPreflight: true}})
		if err != nil {
			t.Fatal(err)
		}
		out["record "+step] = states[0].By
	}
	out["levels"] = fmt.Sprint(o.Levels())
	names, err := fsys.List(rigDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		out["entry "+n] = ""
	}
	return out
}

func hookSteps(migs ...datamigrate.DataMigration) []storage.CutoverStep {
	var out []storage.CutoverStep
	for _, m := range migs {
		out = append(out, storage.CutoverStep{Owner: m.Owner, ID: m.ID, RaisesLevel: m.RaisesLevel, HasPreflight: m.Preflight != nil})
	}
	return out
}

// TestIdentityCutover_StagedStore_BlockersListAndDelete (a5; prod's shape with
// the real M3): a blocker store that finished the F3 stage (books at level 1,
// M2 done) meets the cutover build, which registers the real M2 and M3.
//
//   - the boot refuses (exit 78) naming exactly the cell's row: M3's
//     Preflight ran, M2's did not (its source is drained and it is done);
//   - storage cutover-blockers opens the store (prod refused it: "the cutover
//     has started") with M3 alone pending, lists the row, and its delete
//     removes it (the edit's record is pinned by core's
//     TestEditCutoverBlocker_Record);
//   - the next boot passes the preflight, raises books to 2 and runs M3 to
//     done, M2's Preflight still never called.
func TestIdentityCutover_StagedStore_BlockersListAndDelete(t *testing.T) {
	for _, c := range blockerCells() {
		if c.name != "corrupt-user" && c.name != "apikey-orphan" {
			continue
		}
		t.Run(c.name, func(t *testing.T) {
			r := newIDRig(t, c.store)
			mem := r.newMem(t)
			r.stageOne(t, mem)
			var m2calls atomic.Int32
			m2, m3 := r.realM2(&m2calls), r.migration()
			if level, states := r.stagedStates(t, mem, m2, m3); level != BooksCutoverLevel ||
				!slices.Equal(states, []string{ConfigCutoverID + "=done", IdentityCutoverID + "=pending"}) {
				t.Fatalf("fixture: after stage 1 books=%d %v, want %d with M2 done and M3 pending", level, states, BooksCutoverLevel)
			}

			before := r.stagedDigest(t, mem)
			_, err := r.open(context.Background(), mem, []datamigrate.DataMigration{m2, m3})
			var cbe *storage.CutoverBlockedError
			if !errors.As(err, &cbe) || kernel.ExitCode(err) != 78 {
				t.Fatalf("the cutover build's boot = %v, want storage.ErrCutoverBlocked (exit 78)\n%s", err, r.logs.String())
			}
			if len(cbe.Blockers) != 1 || string(cbe.Blockers[0].Key) != c.key || cbe.Blockers[0].Step != IdentityCutoverID {
				t.Fatalf("blockers %+v, want exactly %s from %s", cbe.Blockers, c.key, IdentityCutoverID)
			}
			if n := m2calls.Load(); n != 0 {
				t.Errorf("the boot ran M2's Preflight %d times on a store where M2 is done", n)
			}
			if after := r.stagedDigest(t, mem); !maps.Equal(before, after) {
				t.Errorf("the refused boot changed the store:\nbefore %v\nafter  %v", before, after)
			}

			s := r.stagedSession(t, mem, m2, m3)
			if got := s.list(); len(got) != 1 || string(got[0].Key) != c.key {
				t.Fatalf("cutover-blockers list = %+v, want %s", got, c.key)
			}
			if _, err := s.edit(storage.CutoverBlockerDelete, []byte(c.key), nil); err != nil {
				t.Fatalf("cutover-blockers delete %s: %v", c.key, err)
			}
			if got := s.list(); len(got) != 0 {
				t.Fatalf("after the delete, list = %+v, want none", got)
			}
			s.close()
			if n := m2calls.Load(); n != 0 {
				t.Errorf("cutover-blockers ran M2's Preflight %d times", n)
			}

			if err := r.boot(context.Background(), mem, []datamigrate.DataMigration{m2, m3}, nil); err != nil {
				t.Fatalf("the boot after the delete: %v\n%s", err, r.logs.String())
			}
			if level, states := r.stagedStates(t, mem, m2, m3); level != BooksIdentityLevel ||
				!slices.Equal(states, []string{ConfigCutoverID + "=done", IdentityCutoverID + "=done"}) {
				t.Fatalf("after the boot books=%d %v, want %d with M2 and M3 done", level, states, BooksIdentityLevel)
			}
			if n := m2calls.Load(); n != 0 {
				t.Errorf("a boot ran M2's Preflight %d times", n)
			}
		})
	}
}

// stagedSession is storage cutover-blockers' open over the cutover build's
// steps (M2 and M3): it must return M3 alone as pending. The session acts on
// M3, the pending step, as the command does.
func (r *idRig) stagedSession(t *testing.T, fsys vfs.FS, m2, m3 datamigrate.DataMigration) *blockerSession {
	t.Helper()
	ctx := context.Background()
	owners := r.owners(true)
	dms, err := kernel.NewDataMigrations(kernel.DataMigrationsConfig{ChunkItems: r.chunkItems, Build: rigBuildNew, Logger: slog.New(slog.DiscardHandler),
		Quarantine: storage.QuarantineWriter(nil)}, owners, m2, m3)
	if err != nil {
		t.Fatal(err)
	}
	o, err := storage.Open(ctx, storage.OpenOptions{Path: rigStore, FS: storage.FSOf(fsys), Owners: owners, Build: rigBuildNew,
		FreeSpaceMargin: 1, DataSteps: dms.Steps(), Clock: crashmatrix.Now})
	if err != nil {
		t.Fatal(err)
	}
	db, pending, err := o.BeginCutoverBlockers(ctx, hookSteps(m2, m3))
	if err != nil {
		t.Fatalf("cutover-blockers open on the staged store: %v", errors.Join(err, o.Close()))
	}
	if len(pending) != 1 || pending[0].ID != IdentityCutoverID {
		_ = db.Close()
		t.Fatalf("cutover-blockers pending = %+v, want M3 alone", pending)
	}
	lr, _ := db.Legacy(BooksOwner)
	r.h.mu.Lock()
	r.h.legacy = lr
	r.h.mu.Unlock()
	s := &blockerSession{t: t, r: r, o: o, db: db, dm: m3}
	t.Cleanup(s.close)
	return s
}
