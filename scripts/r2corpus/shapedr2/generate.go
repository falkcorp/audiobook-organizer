// file: scripts/r2corpus/shapedr2/generate.go
// version: 0.2.0
// guid: 1d5c8b36-e4a0-4f72-9a18-70b3c6d2e5f9
// last-edited: 2026-12-07

//go:build r2corpus_shaped_r2

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/cockroachdb/pebble/v2"
	"golang.org/x/sync/errgroup"

	"github.com/falkcorp/mediacore/tasks"
)

const (
	// A worker's batch is committed at this many rows or bytes.
	batchRows  = 20000
	batchBytes = 8 << 20
	// A task is this many activity entries (runs: runsPerTask, tasks.go).
	entriesPerTask = 4000
)

// quota is the share of item i out of m for a total of n, so the shares sum to n
// exactly and are spread evenly (Bresenham): item i takes floor((i+1)n/m) -
// floor(in/m). before is the sum of the shares of items 0..i-1.
func quota(i, m, n int64) int64 { return before(i+1, m, n) - before(i, m, n) }
func before(i, m, n int64) int64 {
	if m == 0 {
		return 0
	}
	return i * n / m
}

const crock = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// ulid is a ULID whose time part is ms and whose 80 random bits are the role and
// the counter n: distinct per (role, n), and never equal to a fixture id (those
// carry random bits).
func ulid(ms int64, role int, n int64) string {
	var o [26]byte
	t := uint64(ms)
	for i := 9; i >= 0; i-- {
		o[i] = crock[t&31]
		t >>= 5
	}
	hi, lo := uint64(0xA000+role), uint64(n)
	for i := 25; i >= 10; i-- {
		o[i] = crock[lo&31]
		lo = lo>>5 | hi<<59
		hi >>= 5
	}
	return string(o[:])
}

func msOf(ns int64) int64 { return ns / 1e6 }

// famPlan is the work for one P1 family.
type famPlan struct {
	target, have, clones int64
	// Value sizes: clone r takes valBase (+1 for the first valRem), so the
	// generated value bytes add up to the family's P1 bytes less the fixture's.
	valBase, valRem int64
	note            string
}

func (p *famPlan) want(r int64) int {
	v := p.valBase
	if r < p.valRem {
		v++
	}
	return int(v)
}

// scaled is the family's counts at scale, at least one key for a family that has any.
func scaled(f p1Family, scale float64) (keys, keyBytes, valueBytes int64) {
	if scale == 1 || f.Keys == 0 {
		return f.Keys, f.RawKeyBytes, f.RawValueBytes
	}
	keys = max(1, int64(math.Round(float64(f.Keys)*scale)))
	avgK := float64(f.RawKeyBytes) / float64(f.Keys)
	avgV := float64(f.RawValueBytes) / float64(f.Keys)
	return keys, int64(math.Round(avgK * float64(keys))), int64(math.Round(avgV * float64(keys)))
}

// gen is one generation run.
type gen struct {
	fx    *fixture
	seed  *seedUnits
	p1    []p1Family
	scale float64
	plans []famPlan

	// Entry clones.
	nEntry, nDebug, nEntryOp int64
	entryStride, entryT0     int64
	entryTpl                 map[string][2][]*unit // tier -> [no op, op]

	// The tasks stage (tasks.go): the fixture's runs, the plan, and the clone
	// runs of each kind (activity entries that carry an operation point at one).
	ts         *tasksSeed
	tp         *tasksPlan
	runsByKind map[tasks.Kind][]int64

	// What the writers wrote, per family .
	keys, keyBytes, valBytes []atomic.Int64
	// ... and per c/tasks/ family (keys, key bytes, value bytes).
	tmu    sync.Mutex
	tcount map[string]*[3]int64
}

func newGen(fx *fixture, seed *seedUnits, ts *tasksSeed, p1 []p1Family, scale float64) (*gen, error) {
	g := &gen{fx: fx, seed: seed, ts: ts, p1: p1, scale: scale, tcount: map[string]*[3]int64{}}
	n := len(famTable)
	g.keys, g.keyBytes, g.valBytes = make([]atomic.Int64, n), make([]atomic.Int64, n), make([]atomic.Int64, n)
	g.plans = make([]famPlan, n)
	for i, f := range p1 {
		keys, _, valBytes := scaled(f, scale)
		pl := &g.plans[i]
		pl.target, pl.have = keys, fx.keys[i]
		if famTable[i].disp == dispGrow {
			pl.clones = max(0, keys-pl.have)
			if pl.clones > 0 {
				tot := valBytes - fx.valBytes[i]
				if tot < 0 {
					tot = 0
					pl.note = "the fixture's values already exceed the P1 value bytes: generated values keep their template size"
				}
				pl.valBase, pl.valRem = tot/pl.clones, tot%pl.clones
			}
		}
	}
	c := func(p string) int64 { return g.plans[famOf(p)].clones }
	g.nEntry, g.nDebug, g.nEntryOp = c("act:change:"), c("act:debug:"), c("act:op:")
	if c("act:info:") > 0 {
		return nil, fmt.Errorf("the fixture holds fewer act:info: rows than the target: info entries are not cloned")
	}
	// A child family that takes at most one row per parent clone (an op index
	// row per entry) is placed with quota(...) == 1, which assigns nothing past
	// one per parent: a child count above its parent's would drop the rest
	// without a word. The debug tier is placed the same way among the m
	// entries, but m is nEntry plus nDebug, so nDebug <= m holds by
	// construction and is not checked here.
	m := g.nEntry + g.nDebug
	for _, ch := range []struct {
		child, parent string
		n, of         int64
	}{
		{"act:op:", "act:change: plus act:debug:", g.nEntryOp, m},
	} {
		if ch.n > ch.of {
			return nil, fmt.Errorf("scale %v grows %s by %d but %s by only %d: at most one %s row is cloned per parent, so %d would be dropped",
				scale, ch.child, ch.n, ch.parent, ch.of, ch.child, ch.n-ch.of)
		}
	}

	// Entries.
	g.entryTpl = map[string][2][]*unit{}
	for _, u := range seed.entries {
		l := g.entryTpl[u.tier]
		i := 0
		if u.hasOp {
			i = 1
		}
		l[i] = append(l[i], u)
		g.entryTpl[u.tier] = l
	}
	g.entryT0 = seed.window.lo
	g.entryStride = max(1000, (seed.window.hi-seed.window.lo)/(m+1))
	if m > 0 {
		for _, tier := range []string{"change", "debug"} {
			if (tier == "change" && g.nEntry == 0) || (tier == "debug" && g.nDebug == 0) {
				continue
			}
			l := g.entryTpl[tier]
			if len(l[0]) == 0 {
				return nil, fmt.Errorf("no %s entry without an operation in the fixture to clone", tier)
			}
			if g.nEntryOp > 0 && len(l[1]) == 0 {
				return nil, fmt.Errorf("no %s entry with an operation in the fixture to clone", tier)
			}
		}
	}

	// Runs.
	tp, err := newTasksPlan(ts, p1, scale)
	if err != nil {
		return nil, err
	}
	g.tp = tp
	g.runsByKind = map[tasks.Kind][]int64{}
	for i := int64(0); i < tp.nRuns; i++ {
		_, _, tpl := g.runAt(i)
		g.runsByKind[tpl.rec.Kind] = append(g.runsByKind[tpl.rec.Kind], i)
	}
	return g, nil
}

// opFor is the run an activity entry that carries one points at: a clone run
// of the template run's kind when there is one, else any clone run, else (a
// scale with no run clones) a fixture run.
func (g *gen) opFor(kind tasks.Kind, ord int64) string {
	if g.tp.nRuns == 0 {
		return string(g.ts.runs[ord%int64(len(g.ts.runs))].rec.ID)
	}
	if l := g.runsByKind[kind]; len(l) > 0 {
		id, _, _ := g.runAt(l[ord%int64(len(l))])
		return string(id)
	}
	id, _, _ := g.runAt(ord % g.tp.nRuns)
	return string(id)
}

// sink is a worker's batch writer and its local counts.
type sink struct {
	db                       *pebble.DB
	b                        *pebble.Batch
	rows, bytes              int
	keys, keyBytes, valBytes []int64
	other                    int64
	tcount                   map[string]*[3]int64
}

func (g *gen) newSink(db *pebble.DB) *sink {
	n := len(famTable)
	return &sink{db: db, b: db.NewBatch(), keys: make([]int64, n), keyBytes: make([]int64, n), valBytes: make([]int64, n), tcount: map[string]*[3]int64{}}
}

func (s *sink) put(fam int, k, v []byte) error {
	if err := s.b.Set(k, v, nil); err != nil {
		return err
	}
	if fam >= 0 {
		s.keys[fam]++
		s.keyBytes[fam] += int64(len(k))
		s.valBytes[fam] += int64(len(v))
	} else {
		s.other++
	}
	s.rows++
	s.bytes += len(k) + len(v)
	if s.rows >= batchRows || s.bytes >= batchBytes {
		return s.flush()
	}
	return nil
}

// putTask writes one c/tasks/ row (the tasks stage's copy) and counts it under
// its c/tasks/ family.
func (s *sink) putTask(k, v []byte) error {
	f := taskFamily(k)
	if f == "" {
		return fmt.Errorf("%q: the tasks stage copied a key outside %s", k, tasksPrefix)
	}
	c := s.tcount[f]
	if c == nil {
		c = &[3]int64{}
		s.tcount[f] = c
	}
	c[0]++
	c[1] += int64(len(k))
	c[2] += int64(len(v))
	return s.put(-1, k, v)
}

func (s *sink) flush() error {
	if s.rows == 0 {
		return nil
	}
	if err := s.b.Commit(pebble.NoSync); err != nil {
		return err
	}
	s.b.Reset()
	s.rows, s.bytes = 0, 0
	return nil
}

// finish commits a worker's last batch, closes it and adds its counts to the
// run's. The batch is closed on every path, and its close error returned.
func (g *gen) finish(s *sink) error {
	if err := s.flush(); err != nil {
		return errors.Join(err, s.b.Close())
	}
	if err := s.b.Close(); err != nil {
		return fmt.Errorf("close a worker's batch: %w", err)
	}
	for i := range s.keys {
		g.keys[i].Add(s.keys[i])
		g.keyBytes[i].Add(s.keyBytes[i])
		g.valBytes[i].Add(s.valBytes[i])
	}
	g.tmu.Lock()
	defer g.tmu.Unlock()
	for f, c := range s.tcount {
		t := g.tcount[f]
		if t == nil {
			t = &[3]int64{}
			g.tcount[f] = t
		}
		for j := range c {
			t[j] += c[j]
		}
	}
	return nil
}

// worker is a task's reusable buffers.
type worker struct {
	g          *gen
	s          *sink
	vals       []string
	kbuf, vbuf []byte
}

// value builds one unit row's value for the clone whose slot values are vals,
// sized to the family's P1 average for clone ordinal ord.
func (w *worker) value(dst []byte, r *urow, vals []string, ord int64) []byte {
	want := -1
	if r.val.sized && r.fam >= 0 {
		want = w.g.plans[r.fam].want(ord)
	}
	return r.val.build(dst, vals, want)
}

// emit writes one unit row for the clone whose slot values are vals, sized to
// the family's P1 average for clone ordinal ord.
func (w *worker) emit(r *urow, vals []string, ord int64) error {
	w.kbuf = r.key.build(w.kbuf, vals, -1)
	w.vbuf = w.value(w.vbuf, r, vals, ord)
	return w.s.put(r.fam, w.kbuf, w.vbuf)
}

func (w *worker) emitUnit(u *unit, p *params, ord int64) error {
	w.vals = u.fill(w.vals, p)
	for i := range u.rows {
		if err := w.emit(&u.rows[i], w.vals, ord); err != nil {
			return err
		}
	}
	return nil
}

// generate grows the fixture store at storePath to the counts at scale.
func generate(storePath, countsPath string, scale float64, workers int, settle bool) (*generateReport, error) {
	if workers < 1 {
		workers = runtime.NumCPU()
	}
	if scale <= 0 {
		return nil, fmt.Errorf("-scale %v: must be positive", scale)
	}
	p1, err := loadCounts(countsPath)
	if err != nil {
		return nil, err
	}
	cl := newClassifier()
	fx, err := loadFixture(storePath, cl)
	if err != nil {
		return nil, err
	}
	if err := fx.checkAbsent(); err != nil {
		return nil, err
	}
	ts, err := loadTasksSeed(context.Background(), storePath)
	if err != nil {
		return nil, err
	}
	seed, err := buildSeed(fx, ts.kindOf)
	if err != nil {
		return nil, err
	}
	g, err := newGen(fx, seed, ts, p1, scale)
	if err != nil {
		return nil, err
	}
	db, err := openForWrite(storePath)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", storePath, err)
	}
	if err := g.write(db, workers); err != nil {
		return nil, closing(db, err)
	}
	if err := db.Flush(); err != nil {
		return nil, closing(db, err)
	}
	// A bulk-loaded store is all compaction debt: the boot's own background
	// compactions would chew through it, and Pebble's Close waits for a running
	// one, so the measured stop took 2 s to 27 s run to run (the kernel's shutdown
	// budget is 25 s) for a reason a long-lived store never has. Settle the LSM the
	// way a production store has had years to: one full-range manual compaction.
	// settle=false (the driver's --no-settle) skips it: that store reproduces the
	// measured stop-time spread.
	if settle {
		if err := db.Compact(context.Background(), []byte{0x00}, bytes.Repeat([]byte{0xff}, 16), true); err != nil {
			return nil, closing(db, fmt.Errorf("settle the LSM: %w", err))
		}
	}
	if err := db.Close(); err != nil {
		return nil, err
	}
	rep := g.report()
	return rep, g.shortfall(rep)
}

// shortfall is what the run could not write as planned, as an error rather than
// a line in the report: a store short of its plan would still boot, and boot
// faster. It is a grown family with no reason in families.go whose generated
// count is not its planned clone count, and a c/tasks/ family the tasks stage
// plans (taskTargets) whose generated count is not its plan.
func (g *gen) shortfall(rep *generateReport) error {
	var short []string
	for i, fr := range rep.Families {
		if fr.Disposition == dispGrow && fr.Reason == "" && fr.Generated != g.plans[i].clones {
			short = append(short, fmt.Sprintf("%s: generated %d keys against a plan of %d, and families.go gives no reason for a difference", fr.Prefix, fr.Generated, g.plans[i].clones))
		}
	}
	planned := map[string]int64{tasksPrefix + "run": g.tp.nRuns, tasksPrefix + "page/log": g.tp.nLogs, tasksPrefix + "row": g.tp.nRows}
	got := map[string]int64{}
	if rep.Tasks != nil {
		for _, fr := range rep.Tasks.Families {
			got[fr.Family] = fr.Generated
		}
	}
	for _, f := range []string{tasksPrefix + "run", tasksPrefix + "page/log", tasksPrefix + "row"} {
		if got[f] != planned[f] {
			short = append(short, fmt.Sprintf("%s: the tasks stage generated %d keys against a plan of %d", f, got[f], planned[f]))
		}
	}
	if len(short) > 0 {
		return fmt.Errorf("the generated store falls short of its plan:\n  %s", strings.Join(short, "\n  "))
	}
	return nil
}

// closing is err with db's own close error joined on, for a failure path that
// must still close the store.
func closing(db *pebble.DB, err error) error { return errors.Join(err, db.Close()) }

func (g *gen) write(db *pebble.DB, workers int) error {
	eg, ctx := errgroup.WithContext(context.Background())
	eg.SetLimit(workers)
	run := func(f func(w *worker) error) {
		eg.Go(func() error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			w := &worker{g: g, s: g.newSink(db)}
			if err := f(w); err != nil {
				return errors.Join(err, w.s.b.Close())
			}
			return g.finish(w.s)
		})
	}
	m := g.nEntry + g.nDebug
	for from := int64(0); from < m; from += entriesPerTask {
		from, to := from, min(from+entriesPerTask, m)
		run(func(w *worker) error { return g.entries(w, from, to) })
	}
	for from := int64(0); from < g.tp.nRuns; from += runsPerTask {
		from, to := from, min(from+runsPerTask, g.tp.nRuns)
		run(func(w *worker) error { return g.runs(ctx, w, from, to) })
	}
	return eg.Wait()
}

// entries writes clone activity entries [from, to): each with its tier row and
// its lvl, src, typ and (for a share of them) op index rows, all under one new
// ULID, clock and id, so every index row points at a primary row that exists.
func (g *gen) entries(w *worker, from, to int64) error {
	m := g.nEntry + g.nDebug
	var p params
	for j := from; j < to; j++ {
		tier := "change"
		ord := j - before(j, m, g.nDebug)
		if quota(j, m, g.nDebug) == 1 {
			tier, ord = "debug", before(j, m, g.nDebug)
		}
		hasOp := 0
		opOrd := before(j, m, g.nEntryOp)
		if quota(j, m, g.nEntryOp) == 1 {
			hasOp = 1
		}
		cands := g.entryTpl[tier][hasOp]
		u := cands[j%int64(len(cands))]
		ts := g.entryT0 + (j+1)*g.entryStride
		p.ids[rEntry] = ulid(msOf(ts), rEntry, j)
		p.num = g.seed.maxEntry + 1 + j
		p.newBase = ts
		if hasOp == 1 {
			p.ids[rOp] = g.opFor(u.opKind, opOrd)
		}
		if err := w.emitUnit(u, &p, ord); err != nil {
			return err
		}
	}
	return nil
}

// generateReport is the counts-only record of a run.
type generateReport struct {
	Scale    float64        `json:"scale"`
	Families []familyReport `json:"families"`
	// OtherKeys is the fixture's keys outside every counted family; the row
	// writer adds none there (the tasks stage's c/tasks/ rows are in Tasks).
	OtherKeys int64 `json:"other_keys"`
	// SkippedTemplates counts the fixture's would-be templates left out of their
	// pool because a row of theirs is torn; SkippedTemplateKeys names that row.
	SkippedTemplates    int64    `json:"skipped_templates"`
	SkippedTemplateKeys []string `json:"skipped_template_keys,omitempty"`
	// Tasks is the tasks stage: core's c/tasks/ keyspace per family.
	Tasks *tasksReport `json:"tasks_stage"`
}

type familyReport struct {
	Prefix      string      `json:"prefix"`
	Disposition disposition `json:"disposition"`
	Reason      string      `json:"reason,omitempty"`
	P1Keys      int64       `json:"p1_keys"`
	P1KeyBytes  int64       `json:"p1_raw_key_bytes"`
	P1ValBytes  int64       `json:"p1_raw_value_bytes"`
	TargetKeys  int64       `json:"target_keys"`
	FixtureKeys int64       `json:"fixture_keys"`
	Generated   int64       `json:"generated_keys"`
	Keys        int64       `json:"keys"`
	RawKeyBytes int64       `json:"raw_key_bytes"`
	RawValBytes int64       `json:"raw_value_bytes"`
	// Deviation is the target less the keys the store holds. A grown family with
	// no Reason generates exactly its planned clones (generate refuses a run where
	// one does not), so its deviation is non-zero only where the fixture already
	// holds more than the target; every other deviation is a kept, absent or core
	// family (the operation families' P1 counts are core's runs, in the tasks
	// stage's report), or a grown family whose Reason says why. The driver recomputes it
	// after the identity stage, and the Go tests hold it to a pinned table.
	Deviation int64    `json:"deviation"`
	Notes     []string `json:"notes,omitempty"`
}

func (g *gen) report() *generateReport {
	rep := &generateReport{
		Scale: g.scale, OtherKeys: g.fx.other,
		SkippedTemplates: int64(len(g.seed.skipped)), SkippedTemplateKeys: g.seed.skipped,
		Tasks: g.tasksReport(),
	}
	for i, f := range famTable {
		fr := familyReport{
			Prefix: f.prefix, Disposition: f.disp, Reason: f.reason,
			P1Keys: g.p1[i].Keys, P1KeyBytes: g.p1[i].RawKeyBytes, P1ValBytes: g.p1[i].RawValueBytes,
			TargetKeys: g.plans[i].target, FixtureKeys: g.fx.keys[i],
			Generated: g.keys[i].Load(),
		}
		fr.Keys = fr.FixtureKeys + fr.Generated
		fr.RawKeyBytes = g.fx.keyBytes[i] + g.keyBytes[i].Load()
		fr.RawValBytes = g.fx.valBytes[i] + g.valBytes[i].Load()
		fr.Deviation = fr.TargetKeys - fr.Keys
		if g.plans[i].note != "" {
			fr.Notes = append(fr.Notes, g.plans[i].note)
		}
		if fr.Keys > 0 && g.p1[i].Keys > 0 && f.disp == dispGrow {
			off := func(got, want int64) bool { return math.Abs(float64(got-want)) > 0.1*float64(want)+1 }
			if off(fr.RawKeyBytes/fr.Keys, g.p1[i].RawKeyBytes/g.p1[i].Keys) {
				fr.Notes = append(fr.Notes, fmt.Sprintf("average key %d bytes vs P1 %d", fr.RawKeyBytes/fr.Keys, g.p1[i].RawKeyBytes/g.p1[i].Keys))
			}
			if off(fr.RawValBytes/fr.Keys, g.p1[i].RawValueBytes/g.p1[i].Keys) {
				fr.Notes = append(fr.Notes, fmt.Sprintf("average value %d bytes vs P1 %d (a template with no string to resize keeps its size)", fr.RawValBytes/fr.Keys, g.p1[i].RawValueBytes/g.p1[i].Keys))
			}
		}
		rep.Families = append(rep.Families, fr)
	}
	return rep
}
