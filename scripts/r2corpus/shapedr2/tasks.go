// file: scripts/r2corpus/shapedr2/tasks.go
// version: 0.1.0
// guid: 3b8e51d0-6c47-4f2a-9d13-e7a40c25b986
// last-edited: 2026-12-07

//go:build r2corpus_shaped_r2

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"

	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/keys"
	"github.com/falkcorp/mediacore/tasks"
)

// The tasks stage. Books' M4 (internal/books/cutover/m4) imports every HEAD
// operation (the opv2:*/opv3:* families) into core's c/tasks/ keyspace, so the
// R2 fixture holds its operations as core runs and no HEAD op row at all. P1
// was measured on a HEAD store, so its operation families are the size of the
// run history a production store carries into core: this stage grows c/tasks/
// to them. It clones the fixture's terminal runs (a run that was in flight is
// the boot's to resume, so it is never a template), each with its event trail,
// intents, items, checkpoints, chunks and marks, under a fresh run ID and a
// shifted clock, and gives the clones the P1 log lines and plan rows by quota.
//
// Every row is written by core's own importer (tasks.NativeImporter, the writer
// M4 uses), so the run record, its queue and kind/state/done indexes, page
// numbering and guard rows are core's, not a copy of this program's idea of
// them. The importer stages into a storage.Batch of an open core store, and the
// generated store cannot be opened by core alone (its claims name every owner
// of the build), so each worker imports into a scratch in-memory store that
// declares only core/tasks, then copies that store's c/tasks/ rows into the
// generated store verbatim and clears the scratch store for its next task. The
// scratch store's own c/storage/ rows are never copied.

// tasksOwner is core's tasks owner; its keyspace is c/tasks/.
const tasksOwner storage.Owner = "core/tasks"

// tasksPrefix is the absolute prefix of the tasks keyspace.
const tasksPrefix = "c/tasks/"

// runsPerTask is how many clone runs one worker task imports. At scale 1 a run
// carries ~1900 log lines (~0.5 MB), so a task is a few tens of MB.
const runsPerTask = 32

// taskFamily names the c/tasks/ family of an absolute key: its first segment,
// and for the index and page families the second (ix/kind, page/log). "" when
// the key is not under c/tasks/ or does not split.
func taskFamily(key []byte) string {
	if !bytes.HasPrefix(key, []byte(tasksPrefix)) {
		return ""
	}
	segs, err := keys.Split(key[len(tasksPrefix):])
	if err != nil || len(segs) == 0 {
		return ""
	}
	f := tasksPrefix + string(segs[0])
	switch string(segs[0]) {
	case "ix":
		if len(segs) > 1 {
			f += "/" + string(segs[1])
		}
	case "page":
		if len(segs) > 2 {
			f += "/" + string(segs[2])
		}
	}
	return f
}

// taskRunOf is the run ID an absolute c/tasks/ key belongs to, for the
// per-run families; "" for every other key.
func taskRunOf(key []byte) string {
	if !bytes.HasPrefix(key, []byte(tasksPrefix)) {
		return ""
	}
	segs, err := keys.Split(key[len(tasksPrefix):])
	if err != nil || len(segs) < 2 {
		return ""
	}
	switch string(segs[0]) {
	case "run", "page", "ckpt", "chunk", "row", "mark", "strike":
		return string(segs[1])
	case "ix", "q":
		return string(segs[len(segs)-1])
	}
	return ""
}

// taskTargets maps a c/tasks/ family the stage grows to the P1 families it
// stands for. Every other family follows its template run (events,
// checkpoints, marks, indexes) and is reported, not planned.
var taskTargets = map[string][]string{
	tasksPrefix + "run":      {"opv2:op:"},
	tasksPrefix + "page/log": {"opv2:log:", "opv2:err:"},
	tasksPrefix + "row":      {"opv2:row:"},
}

// runTpl is one terminal fixture run and everything it owns, as core reads it.
type runTpl struct {
	rec   tasks.RunRecord
	pages []tasks.PageEntry // events, intents and items, in page order
	logs  []tasks.LogLine
	ckpts map[string][]byte
	chunk []tasks.Chunk
	rows  []tasks.Row
	marks []string
}

// tasksSeed is what the stage clones: the fixture's terminal runs, the pools
// the clones draw their log lines and plan rows from, and the census of the
// fixture's c/tasks/ families.
type tasksSeed struct {
	runs    []*runTpl
	kindOf  map[string]tasks.Kind // every fixture run, by ID (activity entries read it)
	logPool []tasks.LogLine
	rowPool []tasks.Row
	window  struct{ lo, hi int64 } // the runs' Created, UnixNano
	// fixture is the c/tasks/ census per family: keys, key bytes, value bytes.
	fixture map[string]*[3]int64
	// skipped are the c/tasks/ keys of the rows that kept a fixture run out of
	// the templates because they are torn (the run's first torn row).
	skipped []string
}

// tornCore reports a core value ("j" and a JSON document, storage's codec)
// that does not parse.
func tornCore(v []byte) bool {
	if len(v) > 0 && v[0] == 'j' {
		return !json.Valid(v[1:])
	}
	return tornJSON(v)
}

// scratchStore opens an empty store that declares only core's tasks owner:
// in memory when mem is set, else in a temporary directory removed on close.
// It declares core's Serialized ranges (run/, debounce/, sched/, idem/, as
// r2StoreTasksDB in internal/books does), so the importer's Expect on each
// run's guard is checked as it is in a real store. A Serialized range refuses
// a bare DeleteRange, so a store serves one task and is closed, not cleared.
type scratchStore struct {
	db  *storage.DB
	ks  storage.Keyspace
	dir string
}

func openScratch(ctx context.Context, mem bool) (*scratchStore, error) {
	var serialized []string
	for _, fam := range []string{"run", "debounce", "sched", "idem"} {
		serialized = append(serialized, string(keys.Prefix(keys.Str(fam))))
	}
	s := &scratchStore{}
	opts := storage.OpenOptions{
		Build: "shapedr2-tasks-stage", FreeSpaceMargin: 1,
		Owners: []storage.OwnerSpec{{Owner: tasksOwner, Spec: storage.Spec{Keyspace: true, Serialized: serialized}, Enabled: true}},
	}
	if mem {
		opts.FS = storage.FSOf(vfs.NewMem())
		opts.Path = "/scratch/tasks.pebble"
	} else {
		dir, err := os.MkdirTemp("", "shapedr2-tasks-")
		if err != nil {
			return nil, err
		}
		s.dir = dir
		opts.Path = dir + "/tasks.pebble"
	}
	o, err := storage.Open(ctx, opts)
	if err != nil {
		return nil, s.cleanup(err)
	}
	db, err := o.Prepare(ctx)
	if err == nil {
		err = db.Migrate(ctx)
	}
	if err != nil {
		if db != nil {
			err = errors.Join(err, db.Close())
		}
		return nil, s.cleanup(err)
	}
	ks, ok := db.Keyspace(tasksOwner)
	if !ok {
		return nil, s.cleanup(errors.Join(fmt.Errorf("the scratch store has no %s keyspace", tasksOwner), db.Close()))
	}
	if ks.Prefix() != tasksPrefix {
		return nil, s.cleanup(errors.Join(fmt.Errorf("core's tasks keyspace is %q, not %q", ks.Prefix(), tasksPrefix), db.Close()))
	}
	s.db, s.ks = db, ks
	return s, nil
}

func (s *scratchStore) cleanup(err error) error {
	if s.dir != "" {
		err = errors.Join(err, os.RemoveAll(s.dir))
	}
	return err
}

func (s *scratchStore) close() error { return s.cleanup(s.db.Close()) }

// loadTasksSeed reads the fixture's c/tasks/ keyspace: a raw pass for the
// census, the run IDs, the checkpoint names and the torn rows, then core's own
// reader (a read-only open through a scratch store's admin) for each terminal
// run that has no torn row.
func loadTasksSeed(ctx context.Context, path string) (seed *tasksSeed, err error) {
	seed = &tasksSeed{kindOf: map[string]tasks.Kind{}, fixture: map[string]*[3]int64{}}
	ids := map[string]bool{}
	torn := map[string]string{}
	ckpts := map[string][]string{}
	if err := func() (err error) {
		db, err := pebble.Open(path, &pebble.Options{ReadOnly: true})
		if err != nil {
			return fmt.Errorf("open %s: %w", path, err)
		}
		defer func() { err = errors.Join(err, db.Close()) }()
		it, err := db.NewIter(&pebble.IterOptions{LowerBound: []byte(tasksPrefix), UpperBound: keys.PrefixEnd([]byte(tasksPrefix))})
		if err != nil {
			return err
		}
		for ok := it.First(); ok; ok = it.Next() {
			k, v := it.Key(), it.Value()
			f := taskFamily(k)
			if f == "" {
				_ = it.Close()
				return fmt.Errorf("%q: not a key of core's tasks keyspace", k)
			}
			c := seed.fixture[f]
			if c == nil {
				c = &[3]int64{}
				seed.fixture[f] = c
			}
			c[0]++
			c[1] += int64(len(k))
			c[2] += int64(len(v))
			id := taskRunOf(k)
			if id == "" {
				continue
			}
			if f == tasksPrefix+"run" {
				ids[id] = true
			}
			if tornCore(v) && torn[id] == "" {
				torn[id] = string(k)
			}
			if f == tasksPrefix+"ckpt" {
				segs, err := keys.Split(k[len(tasksPrefix):])
				if err != nil || len(segs) != 3 {
					_ = it.Close()
					return fmt.Errorf("%q: not a checkpoint key", k)
				}
				ckpts[id] = append(ckpts[id], string(segs[2]))
			}
		}
		if err := it.Error(); err != nil {
			_ = it.Close()
			return err
		}
		return it.Close()
	}(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("the fixture holds no run under %s: M4 has not run on it, so there is nothing to clone", tasksPrefix)
	}

	// On disk: a read-only open goes through the scratch store's filesystem.
	sc, err := openScratch(ctx, false)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, sc.close()) }()
	abs, err := absPath(path)
	if err != nil {
		return nil, err
	}
	ro, err := sc.db.Admin().OpenReadOnly(ctx, abs)
	if err != nil {
		return nil, fmt.Errorf("open %s read-only through core: %w", path, err)
	}
	defer func() { err = errors.Join(err, ro.Close()) }()
	ks, err := ro.Keyspace(tasksOwner)
	if err != nil {
		return nil, err
	}
	runs := tasks.NativeStores(ks).Runs

	sorted := make([]string, 0, len(ids))
	for id := range ids {
		sorted = append(sorted, id)
	}
	sort.Strings(sorted)
	first := true
	for _, id := range sorted {
		if k := torn[id]; k != "" {
			seed.skipped = append(seed.skipped, k)
			continue
		}
		rid := tasks.RunID(id)
		rec, err := runs.Get(ctx, rid)
		if err != nil {
			return nil, fmt.Errorf("run %s: %w", id, err)
		}
		seed.kindOf[id] = rec.Kind
		if first || rec.Created.UnixNano() < seed.window.lo {
			seed.window.lo = rec.Created.UnixNano()
		}
		if first || rec.Created.UnixNano() > seed.window.hi {
			seed.window.hi = rec.Created.UnixNano()
		}
		first = false
		tpl := &runTpl{rec: rec, ckpts: map[string][]byte{}}
		for _, pk := range []tasks.PageKind{tasks.PageEvents, tasks.PageIntents, tasks.PageItems, tasks.PageLog} {
			after := ""
			for {
				n := 0
				for e, err := range runs.Pages(ctx, rid, tasks.PageQuery{Page: pk, After: after, Limit: 1000}) {
					if err != nil {
						return nil, fmt.Errorf("run %s: pages: %w", id, err)
					}
					n++
					after = e.Key
					if pk == tasks.PageLog {
						tpl.logs = append(tpl.logs, e.Log)
					} else {
						tpl.pages = append(tpl.pages, e)
					}
				}
				if n < 1000 {
					break
				}
			}
		}
		for _, name := range ckpts[id] {
			v, ok, err := runs.Checkpoint(ctx, rid, name)
			if err != nil || !ok {
				return nil, fmt.Errorf("run %s: checkpoint %q: found %v: %w", id, name, ok, err)
			}
			tpl.ckpts[name] = v
		}
		for c, err := range runs.Chunks(ctx, rid) {
			if err != nil {
				return nil, fmt.Errorf("run %s: chunks: %w", id, err)
			}
			tpl.chunk = append(tpl.chunk, c)
		}
		for r, err := range runs.Rows(ctx, rid) {
			if err != nil {
				return nil, fmt.Errorf("run %s: rows: %w", id, err)
			}
			tpl.rows = append(tpl.rows, r)
		}
		for m, err := range runs.Marks(ctx, rid) {
			if err != nil {
				return nil, fmt.Errorf("run %s: marks: %w", id, err)
			}
			tpl.marks = append(tpl.marks, m)
		}
		seed.logPool = append(seed.logPool, tpl.logs...)
		seed.rowPool = append(seed.rowPool, tpl.rows...)
		if !rec.State.Terminal() || rec.Finished.IsZero() {
			continue
		}
		seed.runs = append(seed.runs, tpl)
	}
	sort.Strings(seed.skipped)
	if len(seed.runs) == 0 {
		return nil, fmt.Errorf("the fixture holds no terminal run under %s to clone", tasksPrefix)
	}
	if len(seed.logPool) == 0 {
		return nil, fmt.Errorf("the fixture's runs hold no log line to clone")
	}
	for _, id := range sorted {
		if isGeneratedID(id) {
			return nil, fmt.Errorf("the source store already holds run %q, an ID of the shape the generator writes: refusing to grow it over its own output", id)
		}
	}
	return seed, nil
}

// tasksPlan is the stage's work: clone runs, and the log lines and plan rows
// they share by quota.
type tasksPlan struct {
	nRuns, nLogs, nRows int64
	t0, stride          int64
	logBytes            int64 // the value size a generated log line is padded toward
	targets             map[string]int64
}

func newTasksPlan(seed *tasksSeed, p1 []p1Family, scale float64) (*tasksPlan, error) {
	pl := &tasksPlan{targets: map[string]int64{}}
	have := func(f string) int64 {
		if c := seed.fixture[f]; c != nil {
			return c[0]
		}
		return 0
	}
	var logKeys, logVals int64
	for fam, from := range taskTargets {
		var target int64
		for _, pfx := range from {
			k, _, v := scaled(p1[famOf(pfx)], scale)
			target += k
			if fam == tasksPrefix+"page/log" {
				logKeys += k
				logVals += v
			}
		}
		pl.targets[fam] = target
	}
	pl.nRuns = max(0, pl.targets[tasksPrefix+"run"]-have(tasksPrefix+"run"))
	pl.nLogs = max(0, pl.targets[tasksPrefix+"page/log"]-have(tasksPrefix+"page/log"))
	pl.nRows = max(0, pl.targets[tasksPrefix+"row"]-have(tasksPrefix+"row"))
	if pl.nRuns == 0 && pl.nLogs+pl.nRows > 0 {
		return nil, fmt.Errorf("scale %v grows run log lines or plan rows but no run: raise -scale so the run family grows", scale)
	}
	if pl.nRows > 0 && len(seed.rowPool) == 0 {
		return nil, fmt.Errorf("the plan grows %s by %d but the fixture's runs hold no plan row to clone", tasksPrefix+"row", pl.nRows)
	}
	if logKeys > 0 {
		pl.logBytes = int64(math.Round(float64(logVals) / float64(logKeys)))
	}
	pl.t0 = seed.window.lo
	pl.stride = max(int64(10*time.Millisecond), (seed.window.hi-seed.window.lo)/(pl.nRuns+1))
	return pl, nil
}

// runAt is clone run i: its ID, its Created time and its template.
func (g *gen) runAt(i int64) (tasks.RunID, time.Time, *runTpl) {
	at := g.tp.t0 + (i+1)*g.tp.stride
	return tasks.RunID(ulid(msOf(at), rOp, i)), time.Unix(0, at).UTC(), g.ts.runs[i%int64(len(g.ts.runs))]
}

// shift moves t by d, leaving a zero time zero.
func shift(t time.Time, d time.Duration) time.Time {
	if t.IsZero() {
		return t
	}
	return t.Add(d)
}

// padLog grows a line's message so its stored value is about want bytes (the
// P1 average): storage's "j" marker and the {"v":1,...} envelope around the
// line's JSON.
func padLog(l tasks.LogLine, want int64) tasks.LogLine {
	if want <= 0 {
		return l
	}
	raw, err := json.Marshal(l)
	if err != nil {
		return l
	}
	const envelope = len(`j"v":1,`)
	if n := want - int64(len(raw)+envelope); n > 1 {
		l.Message += " " + strings.Repeat("~", int(n-1))
	}
	return l
}

// cloneRun builds clone i's record and data.
func (g *gen) cloneRun(i int64) (tasks.RunRecord, tasks.RunData) {
	id, created, tpl := g.runAt(i)
	d := created.Sub(tpl.rec.Created)
	rec := tpl.rec
	rec.ID = id
	rec.Created = created
	rec.Started = shift(rec.Started, d)
	rec.Finished = shift(rec.Finished, d)
	rec.DeferredSince = time.Time{}

	var data tasks.RunData
	for _, p := range tpl.pages {
		switch p.Page {
		case tasks.PageEvents:
			p.Event.At = shift(p.Event.At, d)
		}
		data.Pages = append(data.Pages, p)
	}
	nl, ol := quota(i, g.tp.nRuns, g.tp.nLogs), before(i, g.tp.nRuns, g.tp.nLogs)
	base := rec.Started
	if base.IsZero() {
		base = rec.Created
	}
	for k := int64(0); k < nl; k++ {
		l := g.ts.logPool[(ol+k)%int64(len(g.ts.logPool))]
		l.At = base.Add(time.Duration(k+1) * time.Millisecond)
		data.Pages = append(data.Pages, tasks.PageEntry{Page: tasks.PageLog, Seq: uint64(k + 1), Log: padLog(l, g.tp.logBytes)})
	}
	rec.Seq.Log = uint64(nl)
	data.Checkpoints = tpl.ckpts
	data.Chunks = tpl.chunk
	nr, or := quota(i, g.tp.nRuns, g.tp.nRows), before(i, g.tp.nRuns, g.tp.nRows)
	for k := int64(0); k < nr; k++ {
		r := g.ts.rowPool[(or+k)%int64(len(g.ts.rowPool))]
		dir := r.ID[:strings.LastIndex(r.ID, "/")+1]
		r.ID = fmt.Sprintf("%srow-%09d", dir, or+k)
		data.Rows = append(data.Rows, r)
	}
	data.Marks = tpl.marks
	return rec, data
}

// importBatchBytes is where an import batch is committed and the run's
// remaining data goes on in a fresh one.
const importBatchBytes = 4 << 20

// runs imports clone runs [from, to) into a fresh in-memory scratch store and
// copies its c/tasks/ rows into the generated store through the worker's sink.
func (g *gen) runs(ctx context.Context, w *worker, from, to int64) (err error) {
	sc, err := openScratch(ctx, true)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, sc.close()) }()
	imp := tasks.NativeImporter(sc.ks)
	limit := min(int64(importBatchBytes), max(1<<20, sc.ks.MaxBatchBytes()/2))
	for i := from; i < to; i++ {
		rec, data := g.cloneRun(i)
		b := sc.ks.NewIndexedBatch()
		if err := imp.Run(ctx, b, rec); err != nil {
			return errors.Join(fmt.Errorf("import run %s: %w", rec.ID, err), b.Close())
		}
		// The run's data in parts, each committed before its batch outgrows limit.
		rest := data
		for {
			part, more := splitData(&rest, 500)
			if err := imp.RunData(ctx, b, rec.ID, part); err != nil {
				return errors.Join(fmt.Errorf("import run %s data: %w", rec.ID, err), b.Close())
			}
			if !more {
				break
			}
			if int64(b.Len()) >= limit {
				if err := b.Commit(ctx, storage.NoSync); err != nil {
					return fmt.Errorf("commit run %s: %w", rec.ID, err)
				}
				b = sc.ks.NewIndexedBatch()
			}
		}
		if err := b.Commit(ctx, storage.NoSync); err != nil {
			return fmt.Errorf("commit run %s: %w", rec.ID, err)
		}
	}
	for kv, err := range sc.ks.Scan(ctx, storage.ScanOptions{}) {
		if err != nil {
			return err
		}
		w.kbuf = append(append(w.kbuf[:0], tasksPrefix...), kv.Key...)
		if err := w.s.putTask(w.kbuf, kv.Value); err != nil {
			return err
		}
	}
	return nil
}

// splitData takes up to n entries of each list from rest (checkpoints, chunks
// and marks in the first part) and reports whether any remain.
func splitData(rest *tasks.RunData, n int) (tasks.RunData, bool) {
	take := func(l int) int { return min(l, n) }
	var p tasks.RunData
	k := take(len(rest.Pages))
	p.Pages, rest.Pages = rest.Pages[:k], rest.Pages[k:]
	k = take(len(rest.Rows))
	p.Rows, rest.Rows = rest.Rows[:k], rest.Rows[k:]
	p.Checkpoints, rest.Checkpoints = rest.Checkpoints, nil
	p.Chunks, rest.Chunks = rest.Chunks, nil
	p.Marks, rest.Marks = rest.Marks, nil
	return p, len(rest.Pages)+len(rest.Rows) > 0
}

// tasksReport is the stage's counts per c/tasks/ family.
type tasksReport struct {
	Families []taskFamilyReport `json:"families"`
	// SkippedTemplates is the fixture runs left out of the templates because a
	// row of theirs is torn; SkippedTemplateKeys names that row.
	SkippedTemplates    int64    `json:"skipped_templates"`
	SkippedTemplateKeys []string `json:"skipped_template_keys,omitempty"`
	Templates           int      `json:"templates"`
}

type taskFamilyReport struct {
	Family string `json:"family"`
	// P1 names the P1 families the stage grows this one to; empty: the family
	// follows the runs it clones (events, checkpoints, marks, indexes).
	P1          []string `json:"p1,omitempty"`
	TargetKeys  int64    `json:"target_keys,omitempty"`
	FixtureKeys int64    `json:"fixture_keys"`
	Generated   int64    `json:"generated_keys"`
	Keys        int64    `json:"keys"`
	RawKeyBytes int64    `json:"raw_key_bytes"`
	RawValBytes int64    `json:"raw_value_bytes"`
	// Deviation is TargetKeys less Keys, for a planned family.
	Deviation int64 `json:"deviation,omitempty"`
}

func (g *gen) tasksReport() *tasksReport {
	rep := &tasksReport{SkippedTemplates: int64(len(g.ts.skipped)), SkippedTemplateKeys: g.ts.skipped, Templates: len(g.ts.runs)}
	fams := map[string]bool{}
	for f := range g.ts.fixture {
		fams[f] = true
	}
	g.tmu.Lock()
	for f := range g.tcount {
		fams[f] = true
	}
	var names []string
	for f := range fams {
		names = append(names, f)
	}
	sort.Strings(names)
	for _, f := range names {
		fr := taskFamilyReport{Family: f, P1: taskTargets[f], TargetKeys: g.tp.targets[f]}
		if c := g.ts.fixture[f]; c != nil {
			fr.FixtureKeys, fr.RawKeyBytes, fr.RawValBytes = c[0], c[1], c[2]
		}
		if c := g.tcount[f]; c != nil {
			fr.Generated = c[0]
			fr.RawKeyBytes += c[1]
			fr.RawValBytes += c[2]
		}
		fr.Keys = fr.FixtureKeys + fr.Generated
		if len(fr.P1) > 0 {
			fr.Deviation = fr.TargetKeys - fr.Keys
		}
		rep.Families = append(rep.Families, fr)
	}
	g.tmu.Unlock()
	return rep
}

func absPath(p string) (string, error) {
	if strings.HasPrefix(p, "/") {
		return p, nil
	}
	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	return wd + "/" + p, nil
}
