// file: internal/books/sidecutover/step_test.go
// guid: 2d7c5b18-94e3-4a6f-8c21-e0b9f6a3d754

package sidecutover_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"

	"github.com/falkcorp/audiobook-organizer/internal/books/flipshape"
	"github.com/falkcorp/audiobook-organizer/internal/books/runrecords"
	"github.com/falkcorp/audiobook-organizer/internal/books/sidecutover"
	"github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/kernel"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/datamigrate"
	"github.com/falkcorp/mediacore/storage/keys"
	"github.com/falkcorp/mediacore/tasks"
)

// The rig: books' real R1 storage spec on an in-memory filesystem, seeded
// with side records and core runs, then booted by a build that declares
// books.level-5 with the side-record claims retired and runs the step through
// the kernel's data-migration runner, as the served boot does.

const (
	rigDir      = "/batcave/db"
	rigStore    = "/batcave/db/audiobooks.pebble"
	ownerTasks  = "core/tasks"
	rigBuildOld = "batcomputer-1"
	rigBuildNew = "batcomputer-2"
)

var errKilled = errors.New("the process was killed here")

func diskUsage() vfs.DiskUsage {
	return vfs.DiskUsage{AvailBytes: 1 << 40, TotalBytes: 1 << 41, UsedBytes: 1 << 40}
}

// tasksSpec mirrors core's task keyspace claim (taskstore.StorageSpec).
func tasksSpec() storage.Spec {
	var ser []string
	for _, fam := range []string{"run", "debounce", "sched", "idem"} {
		ser = append(ser, string(keys.Prefix(keys.Str(fam))))
	}
	return storage.Spec{Keyspace: true, Serialized: ser}
}

func levelVersion() int {
	last := 0
	for _, m := range store.BooksSpec(nil).Migrations {
		last = max(last, m.Version)
	}
	return last + 1
}

func spec(cut bool) storage.Spec {
	s := store.BooksSpec(nil)
	if !cut {
		return s
	}
	s.Level = flipshape.BooksSideRecordsLevel
	s.Migrations = append(s.Migrations, flipshape.BooksLevelStep(levelVersion(), flipshape.BooksSideRecordsLevel))
	for i := range s.Claims {
		if slices.Contains(flipshape.SideRecordPrefixes, s.Claims[i].Prefix) {
			s.Claims[i].Mode = storage.ClaimRetired
		}
	}
	return s
}

func owners(cut bool) []storage.OwnerSpec {
	return []storage.OwnerSpec{
		{Owner: flipshape.BooksOwner, Spec: spec(cut), Enabled: true},
		{Owner: ownerTasks, Spec: tasksSpec(), Enabled: true},
	}
}

// lazyImporter is the kernel's late-bound importer: bound between Prepare and
// Migrate. kill, when set, runs before each RunData and can stop the boot
// there (a crash before that batch commits).
type lazyImporter struct {
	mu   sync.Mutex
	imp  tasks.Importer
	n    int
	kill func(n int) error
}

func (l *lazyImporter) bind(ks storage.Keyspace) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.imp = tasks.NativeImporter(ks)
}

func (l *lazyImporter) get() sidecutover.Importer {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.imp.(sidecutover.Importer)
}

func (l *lazyImporter) Run(ctx context.Context, b *storage.Batch, r tasks.RunRecord) error {
	return l.get().Run(ctx, b, r)
}

func (l *lazyImporter) RunData(ctx context.Context, b *storage.Batch, id tasks.RunID, d tasks.RunData) error {
	l.mu.Lock()
	l.n++
	n, kill := l.n, l.kill
	l.mu.Unlock()
	if kill != nil {
		if err := kill(n); err != nil {
			return err
		}
	}
	return l.get().RunData(ctx, b, id, d)
}

func (l *lazyImporter) Clock(ctx context.Context, b *storage.Batch, k tasks.Kind, c tasks.Clock) error {
	return l.get().Clock(ctx, b, k, c)
}
func (l *lazyImporter) Pause(ctx context.Context, b *storage.Batch, p tasks.Pause) error {
	return l.get().Pause(ctx, b, p)
}
func (l *lazyImporter) StandDown(ctx context.Context, b *storage.Batch, s tasks.StandDown) error {
	return l.get().StandDown(ctx, b, s)
}
func (l *lazyImporter) Debounce(ctx context.Context, b *storage.Batch, d tasks.DebounceBucket) error {
	return l.get().Debounce(ctx, b, d)
}
func (l *lazyImporter) Stamp(ctx context.Context, b *storage.Batch, s entity.Ref, k tasks.Kind, at time.Time) error {
	return l.get().Stamp(ctx, b, s, k, at)
}
func (l *lazyImporter) RenameKind(ctx context.Context, b *storage.Batch, from, to tasks.Kind, cursor string, limit int) (string, error) {
	return l.get().RenameKind(ctx, b, from, to, cursor, limit)
}
func (l *lazyImporter) ImportedRun(ctx context.Context, b *storage.Batch, id tasks.RunID) (tasks.RunRecord, bool, error) {
	return l.get().ImportedRun(ctx, b, id)
}
func (l *lazyImporter) CheckpointRuns(ctx context.Context, prefix string) ([]tasks.RunID, error) {
	return l.get().CheckpointRuns(ctx, prefix)
}
func (l *lazyImporter) ImportedCheckpoints(ctx context.Context, id tasks.RunID, prefix string) iter.Seq2[tasks.NamedCheckpoint, error] {
	return l.get().ImportedCheckpoints(ctx, id, prefix)
}
func (l *lazyImporter) ImportedCheckpoint(ctx context.Context, b *storage.Batch, id tasks.RunID, name string) ([]byte, bool, error) {
	return l.get().ImportedCheckpoint(ctx, b, id, name)
}
func (l *lazyImporter) DeleteCheckpoint(ctx context.Context, b *storage.Batch, id tasks.RunID, name string) error {
	return l.get().DeleteCheckpoint(ctx, b, id, name)
}
func (l *lazyImporter) ImportedRow(ctx context.Context, b *storage.Batch, id tasks.RunID, rowID string) (bool, error) {
	return l.get().ImportedRow(ctx, b, id, rowID)
}
func (l *lazyImporter) RebuildSubjectIndex(ctx context.Context) error {
	return l.get().RebuildSubjectIndex(ctx)
}

// ---- the corpus ----

var created = time.Date(2026, time.December, 9, 21, 0, 0, 0, time.UTC)

func runOf(id tasks.RunID, state tasks.RunState) tasks.RunRecord {
	r := tasks.RunRecord{ID: id, Kind: "books.metadata.candidate-fetch", Mode: tasks.ModeLive, State: state, Created: created,
		Actor: tasks.Actor{UserID: "bruce"}, Priority: tasks.PriorityHigh, Attempt: 1, FenceEpoch: 1}
	if state.Terminal() {
		r.Finished = created.Add(time.Hour)
	}
	return r
}

func result(run, book, status string) []byte {
	b, _ := json.Marshal(store.OperationResult{OperationID: run, BookID: book, Status: status, ResultJSON: `{"status":"` + status + `"}`, CreatedAt: created})
	return b
}

// Runs: DONE (succeeded fetch), OPEN (queued), V1 (succeeded, imported v1
// checkpoints only). GONE has records but no run.
var (
	legacyRows = map[string][]byte{
		"taskresult:DONE:a":                           result("DONE", "a", "matched"),
		"taskresult:DONE:b":                           result("DONE", "b", "applied"),
		"taskresult:DONE:c":                           result("DONE", "c", "no_match"), // core already holds c
		"taskresult:DONE:z":                           result("OTHER", "z", "matched"), // names another run: quarantined
		"taskresult:GONE:x":                           result("GONE", "x", "matched"),  // run gone: deleted
		"taskstate:OPEN":                              []byte(`{"phase":"scan","phase_index":7}`),
		"taskstate:OPEN:params":                       []byte(`{"chunk":3}`),
		"taskstate:DONE":                              []byte(`{"phase":"done"}`),
		"taskstate:GONE:params":                       []byte(`{"chunk":1}`),
		"taskstate:metabatch:metadata-upgrade-cursor": []byte(`{"after_id":"book-9"}`),
		"tasksummary:DONE":                            []byte(`{"processed":3}`),
	}
	coreRuns = []tasks.RunRecord{runOf("DONE", tasks.StateSucceeded), runOf("OPEN", tasks.StateQueued), runOf("V1", tasks.StateSucceeded)}
	v1       = map[string][]byte{
		"head-v1-result:d":            result("V1", "d", "matched"),
		"head-v1-result:e":            result("V1", "e", "rejected"),
		"head-v1-result:/books/f.m4b": []byte(`{"path":"/books/f.m4b"}`),              // path-named, not a result
		"head-v1-result:g":            result("V1", "g", strings.Repeat("x", 70<<10)), // over the row limit
		"head-v1-summary":             []byte(`{"kept":true}`),                        // not a result checkpoint
	}
)

// answers is what the store holds after the step, whichever way it got there.
type answers struct {
	Rows        map[string]string // run/row -> class
	Checkpoints map[string]string // run/name -> data
	Decisions   map[string]string // candreview key -> status
	Cursor      string
	Left        []string // keys left under the three families
	Quarantined []string
	State       string
	Indexed     []string // run/row via RowsBySubject
}

func want() answers {
	return answers{
		Rows: map[string]string{
			"DONE/a": "matched", "DONE/b": "applied", "DONE/c": "kept-by-core",
			"V1/d": "matched", "V1/e": "rejected",
		},
		Checkpoints: map[string]string{
			"OPEN/books.state":        `{"phase":"scan","phase_index":7}`,
			"OPEN/books.state.params": `{"chunk":3}`,
			"V1/head-v1-summary":      `{"kept":true}`,
		},
		Decisions:   map[string]string{"candreview:DONE:b": "applied", "candreview:V1:e": "rejected"},
		Cursor:      `{"after_id":"book-9"}`,
		Quarantined: []string{"taskresult:DONE:z"},
		State:       datamigrate.StateDone,
		Indexed:     []string{"DONE/a", "DONE/b", "DONE/c", "V1/d", "V1/e"},
	}
}

// seed writes the pre-step store: the R1 spec's fresh install, the legacy rows
// and the core runs with their rows and checkpoints.
func seed(t testing.TB) *vfs.MemFS {
	t.Helper()
	mem := vfs.NewCrashableMem()
	mem.TestingSetDiskUsage(diskUsage())
	if err := mem.MkdirAll(rigDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// The host's data directory exists durably before the store does: sync
	// each directory so a crash clone keeps the path.
	for _, dir := range []string{"/", "/batcave", rigDir} {
		d, err := mem.OpenDir(dir)
		if err == nil {
			err = errors.Join(d.Sync(), d.Close())
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	o, err := storage.Open(ctx, storage.OpenOptions{Path: rigStore, FS: storage.FSOf(mem), Owners: owners(false), Build: rigBuildOld, FreeSpaceMargin: 1})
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
	lr, _ := db.Legacy(flipshape.BooksOwner)
	b := lr.NewBatch()
	for _, k := range slices.Sorted(maps.Keys(legacyRows)) {
		if err := b.Set([]byte(k), legacyRows[k]); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.Commit(ctx, storage.Sync); err != nil {
		t.Fatal(err)
	}
	ks, _ := db.Keyspace(ownerTasks)
	imp := tasks.NativeImporter(ks)
	tb := ks.NewIndexedBatch()
	for _, r := range coreRuns {
		if err := imp.Run(ctx, tb, r); err != nil {
			t.Fatal(err)
		}
	}
	kept := tasks.Row{ID: "c", Class: "kept-by-core", Subjects: []entity.Ref{sidecutover.BookSubject("c")}, Data: result("DONE", "c", "kept-by-core")}
	if err := imp.RunData(ctx, tb, "DONE", tasks.RunData{Rows: []tasks.Row{kept}}); err != nil {
		t.Fatal(err)
	}
	if err := imp.RunData(ctx, tb, "V1", tasks.RunData{Checkpoints: v1}); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(tb.Commit(ctx, storage.Sync), db.Close()); err != nil {
		t.Fatal(err)
	}
	return mem
}

type rig struct {
	imp   *lazyImporter
	chunk int
	logs  strings.Builder
	mig   *sidecutover.Migration
	cfg   sidecutover.Config
	// extend, when set, is the boot's start-timeout extension.
	extend func(step string)
}

func newRig() *rig {
	return &rig{imp: &lazyImporter{}, chunk: 1}
}

func (r *rig) migration(t testing.TB) datamigrate.DataMigration {
	t.Helper()
	cfg := r.cfg
	cfg.Tasks = r.imp
	cfg.Logger = slog.New(slog.DiscardHandler)
	dm, m, err := sidecutover.New(cfg, flipshape.SideRecordsCutoverID, flipshape.BooksSideRecordsLevel,
		[]storage.StepRef{flipshape.BooksLevelStepRef(levelVersion())})
	if err != nil {
		t.Fatal(err)
	}
	dm.Parallelism = tasks.Sequential("test: rows in key order so a kill lands on a known row")
	r.mig = m
	return dm
}

// boot is one boot of the level-5 build over fsys; observe reads the store
// before it closes.
func (r *rig) boot(ctx context.Context, t testing.TB, fsys vfs.FS, observe func(ctx context.Context, db *storage.DB) error) error {
	dm := r.migration(t)
	cfg := kernel.DataMigrationsConfig{ChunkItems: r.chunk, Build: rigBuildNew, Logger: slog.New(slog.DiscardHandler),
		Quarantine: storage.QuarantineWriter(nil), Preflight: kernel.CutoverPreflight(slog.New(slog.DiscardHandler)),
		ExtendStart: r.extend}
	dms, err := kernel.NewDataMigrations(cfg, owners(true), dm)
	if err != nil {
		return err
	}
	o, err := storage.Open(ctx, storage.OpenOptions{Path: rigStore, FS: storage.FSOf(fsys), Owners: owners(true), Build: rigBuildNew,
		FreeSpaceMargin: 1, DataSteps: dms.Steps()})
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
	ks, _ := db.Keyspace(ownerTasks)
	r.imp.bind(ks)
	err = db.Migrate(ctx)
	if err == nil && observe != nil {
		err = observe(ctx, db)
	}
	return errors.Join(err, db.Close())
}

func read(ctx context.Context, db *storage.DB) (answers, error) {
	a := answers{Rows: map[string]string{}, Checkpoints: map[string]string{}, Decisions: map[string]string{}}
	ks, _ := db.Keyspace(ownerTasks)
	runs := tasks.NativeStores(ks).Runs
	for _, id := range []tasks.RunID{"DONE", "OPEN", "V1"} {
		for row, err := range runs.Rows(ctx, id) {
			if err != nil {
				return a, err
			}
			a.Rows[string(id)+"/"+row.ID] = row.Class
		}
		for _, name := range []string{"books.state", "books.state.params", "head-v1-summary"} {
			v, ok, err := runs.Checkpoint(ctx, id, name)
			if err != nil {
				return a, err
			}
			if ok {
				a.Checkpoints[string(id)+"/"+name] = string(v)
			}
		}
		if rd, ok := runs.(interface {
			ScanCheckpoints(context.Context, tasks.RunID, string) iter.Seq2[[]byte, error]
		}); ok {
			for v, err := range rd.ScanCheckpoints(ctx, id, sidecutover.V1ResultPrefix) {
				if err != nil {
					return a, err
				}
				a.Checkpoints[string(id)+"/v1-left"] += string(v)
			}
		}
	}
	lr, _ := db.Legacy(flipshape.BooksOwner)
	for kv, err := range lr.Scan(ctx, storage.ScanOptions{Start: []byte("candreview:"), End: []byte("candreview;")}) {
		if err != nil {
			return a, err
		}
		var d struct{ Status string }
		_ = json.Unmarshal(kv.Value, &d)
		a.Decisions[string(kv.Key)] = d.Status
	}
	switch v, err := lr.Get(ctx, []byte(sidecutover.UpgradeCursorKey)); {
	case err == nil:
		a.Cursor = string(v)
	case !errors.Is(err, storage.ErrNotFound):
		return a, err
	}
	for _, rg := range []storage.Range{
		{Start: []byte("taskresult:"), End: []byte("taskresult;")},
		{Start: []byte("taskstate:"), End: []byte("taskstate;")},
		{Start: []byte("tasksummary:"), End: []byte("tasksummary;")},
	} {
		for kv, err := range lr.Scan(ctx, storage.ScanOptions{Start: rg.Start, End: rg.End, KeysOnly: true}) {
			if err != nil {
				return a, err
			}
			a.Left = append(a.Left, string(kv.Key))
		}
	}
	q, err := db.Quarantine(ctx, flipshape.SideRecordsCutoverID)
	if err != nil {
		return a, err
	}
	for _, e := range q {
		a.Quarantined = append(a.Quarantined, string(e.Record.Key))
	}
	sks, _ := db.Keyspace("core/storage")
	if raw, err := sks.Get(ctx, storage.DataMigrationKey(flipshape.SideRecordsCutoverID)); err == nil {
		rec, err := storage.DataMigrationCodec().Decode(raw)
		if err != nil {
			return a, err
		}
		a.State = rec.State
	}
	if idx, ok := runs.(tasks.SubjectIndex); ok && a.State == datamigrate.StateDone {
		for rr, err := range idx.RowsBySubject(ctx, tasks.SubjectRowQuery{Subject: runrecords.BookSubject("")}, nil) {
			if err != nil {
				return a, err
			}
			a.Indexed = append(a.Indexed, string(rr.Run)+"/"+rr.Row.ID)
		}
		slices.Sort(a.Indexed)
	}
	return a, nil
}

func check(t *testing.T, got answers) {
	t.Helper()
	w := want()
	if !maps.Equal(got.Rows, w.Rows) {
		t.Errorf("rows = %v, want %v", got.Rows, w.Rows)
	}
	if !maps.Equal(got.Checkpoints, w.Checkpoints) {
		t.Errorf("checkpoints = %v, want %v", got.Checkpoints, w.Checkpoints)
	}
	if !maps.Equal(got.Decisions, w.Decisions) {
		t.Errorf("decisions = %v, want %v", got.Decisions, w.Decisions)
	}
	if got.Cursor != w.Cursor {
		t.Errorf("cursor = %q, want %q", got.Cursor, w.Cursor)
	}
	if len(got.Left) != 0 {
		t.Errorf("rows left in the retired families: %v", got.Left)
	}
	if !slices.Equal(got.Quarantined, w.Quarantined) {
		t.Errorf("quarantined = %v, want %v", got.Quarantined, w.Quarantined)
	}
	if got.State != w.State {
		t.Errorf("state = %q, want %q", got.State, w.State)
	}
	if !slices.Equal(got.Indexed, w.Indexed) {
		t.Errorf("rows by subject = %v, want %v", got.Indexed, w.Indexed)
	}
}

// TestSideRecordsStep_Answers: one uninterrupted boot leaves the answers, and
// a second boot of the same build changes nothing (done is never re-entered).
func TestSideRecordsStep_Answers(t *testing.T) {
	fs := seed(t)
	r := newRig()
	var got answers
	if err := r.boot(t.Context(), t, fs, func(ctx context.Context, db *storage.DB) (err error) {
		got, err = read(ctx, db)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	check(t, got)
	if n := r.mig.V1Oversize.Load(); n != 1 {
		t.Errorf("v1 oversize = %d, want 1", n)
	}
	if n := r.mig.V1Invalid.Load(); n != 1 {
		t.Errorf("v1 invalid = %d, want 1", n)
	}
	if err := r.boot(t.Context(), t, fs, func(ctx context.Context, db *storage.DB) (err error) {
		got, err = read(ctx, db)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	check(t, got)
}

// TestSideRecordsStep_FinishKeepsStartAlive: Finish asks for start time once
// per committed page of v1 results and again while it rebuilds the subject
// index. The 18j prod-copy rehearsal (2026-12-20) measured Finish at ~17 min
// on 2.5 M checkpoints with one extension at its start, so prod's systemd
// would have killed the boot part way through.
func TestSideRecordsStep_FinishKeepsStartAlive(t *testing.T) {
	fs := seed(t)
	r := newRig()
	r.cfg.FinishBatchItems = 1
	var mu sync.Mutex
	finish := 0
	r.extend = func(step string) {
		if strings.HasSuffix(step, " finish") {
			mu.Lock()
			finish++
			mu.Unlock()
		}
	}
	if err := r.boot(t.Context(), t, fs, nil); err != nil {
		t.Fatal(err)
	}
	pages := int(r.mig.V1Converted.Load() + r.mig.V1Invalid.Load() + r.mig.V1Oversize.Load() + r.mig.V1Kept.Load())
	if pages < 2 {
		t.Fatalf("only %d v1 checkpoints seeded: the test proves too little", pages)
	}
	// One at Finish's start, one per page, at least one from the rebuild.
	if want := 1 + pages + 1; finish < want {
		t.Errorf("finish extensions = %d, want at least %d (1 + %d pages + rebuild)", finish, want, pages)
	}
}

// TestSideRecordsStep_CrashMatrix: a kill before every importer write (every
// chunk of the shards and every Finish batch) and a reboot of the same build
// on what was durable leaves the same answers as an uninterrupted boot: no
// row lost, none written twice, no quarantine entry repeated.
func TestSideRecordsStep_CrashMatrix(t *testing.T) {
	for k := 1; ; k++ {
		fs := seed(t)
		r := newRig()
		r.cfg.FinishBatchItems = 1
		var clone *vfs.MemFS
		r.imp.kill = func(n int) error {
			if n == k {
				clone = fs.CrashClone(vfs.CrashCloneCfg{})
				clone.TestingSetDiskUsage(diskUsage())
				return errKilled
			}
			return nil
		}
		err := r.boot(t.Context(), t, fs, nil)
		if clone == nil {
			if err != nil {
				t.Fatalf("kill point %d: the uninterrupted boot failed: %v", k, err)
			}
			if k < 4 {
				t.Fatalf("only %d importer writes: the matrix covers too little", k-1)
			}
			return
		}
		if !errors.Is(err, errKilled) {
			t.Fatalf("kill point %d: boot = %v, want the kill", k, err)
		}
		t.Run(fmt.Sprintf("kill-%d", k), func(t *testing.T) {
			r2 := newRig()
			var got answers
			if err := r2.boot(t.Context(), t, clone, func(ctx context.Context, db *storage.DB) (err error) {
				got, err = read(ctx, db)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			check(t, got)
		})
	}
}

// TestSideRecordsStep_DryRunCounts: the step's outcomes counted over the
// source with a batch that is never committed (what the dry run's scratch copy
// sees) are the outcomes the answers imply.
func TestSideRecordsStep_DryRunCounts(t *testing.T) {
	fs := seed(t)
	r := newRig()
	r.imp.kill = func(int) error { return nil }
	counts := map[string]int{}
	ctx := t.Context()
	o, err := storage.Open(ctx, storage.OpenOptions{Path: rigStore, FS: storage.FSOf(fs), Owners: owners(false), Build: rigBuildOld, FreeSpaceMargin: 1})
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
	defer db.Close()
	ks, _ := db.Keyspace(ownerTasks)
	r.imp.bind(ks)
	dm := r.migration(t)
	lr, _ := db.Legacy(flipshape.BooksOwner)
	for _, rg := range dm.Source {
		for kv, err := range lr.Scan(ctx, storage.ScanOptions{Start: rg.Start, End: rg.End}) {
			if err != nil {
				t.Fatal(err)
			}
			b := lr.NewIndexedBatch()
			sink := &countSink{counts: counts, b: b}
			if err := dm.Step(ctx, kv, datamigrate.NewStepWriter(sink, sink)); err != nil {
				t.Fatal(err)
			}
			_ = b.Close()
		}
	}
	want := map[string]int{
		sidecutover.OutcomeResultConverted: 2, sidecutover.OutcomeResultKept: 1, sidecutover.OutcomeResultOrphan: 1,
		sidecutover.OutcomeDecision: 1, datamigrate.OutcomeQuarantined: 1,
		sidecutover.OutcomeStateConverted: 2, sidecutover.OutcomeStateDropped: 2, sidecutover.OutcomeCursorMoved: 1,
		sidecutover.OutcomeSummaryDropped: 1,
	}
	if !maps.Equal(counts, want) {
		t.Fatalf("dry-run counts = %v, want %v", counts, want)
	}
	if n := counts[datamigrate.OutcomeQuarantined] + counts[sidecutover.OutcomeResultConverted] + counts[sidecutover.OutcomeResultKept] +
		counts[sidecutover.OutcomeResultOrphan] + counts[sidecutover.OutcomeStateConverted] + counts[sidecutover.OutcomeStateDropped] +
		counts[sidecutover.OutcomeCursorMoved] + counts[sidecutover.OutcomeSummaryDropped]; n != len(legacyRows) {
		t.Fatalf("outcomes cover %d source rows, want %d", n, len(legacyRows))
	}
}

// countSink is a chunk that counts and writes nothing.
type countSink struct {
	counts map[string]int
	b      *storage.Batch
}

func (s *countSink) Set([]byte, []byte) error                    { return nil }
func (s *countSink) Delete([]byte) error                         { return nil }
func (s *countSink) SetIfAbsent([]byte, []byte) error            { return nil }
func (s *countSink) SetIfUnchanged([]byte, []byte, []byte) error { return nil }
func (s *countSink) DeleteIfUnchanged([]byte, []byte) error      { return nil }
func (s *countSink) Hold([]byte, string)                         {}
func (s *countSink) Count(o string)                              { s.counts[o]++ }
func (s *countSink) Quarantine([]byte, []byte, string) error {
	s.counts[datamigrate.OutcomeQuarantined]++
	return nil
}
func (s *countSink) Batch() *storage.Batch { return s.b }

// TestBookSubjectMatchesRunRecords pins the step's subject to the reader's.
func TestBookSubjectMatchesRunRecords(t *testing.T) {
	if sidecutover.BookSubject("b") != runrecords.BookSubject("b") {
		t.Fatal("the step files rows under another subject than runrecords reads")
	}
}
