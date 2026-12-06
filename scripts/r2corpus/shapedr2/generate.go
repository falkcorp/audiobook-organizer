// file: scripts/r2corpus/shapedr2/generate.go
// version: 0.1.0
// guid: 1d5c8b36-e4a0-4f72-9a18-70b3c6d2e5f9
// last-edited: 2026-11-28

//go:build r2corpus_shaped_r2

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/cockroachdb/pebble/v2"
	"golang.org/x/sync/errgroup"
)

const (
	// A worker's batch is committed at this many rows or bytes.
	batchRows  = 20000
	batchBytes = 8 << 20
	// A task is this many entries or operations: operations carry ~1900 log
	// rows each at scale 1, so a task of a few operations is a few batches.
	entriesPerTask = 4000
	opsPerTask     = 6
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
	// Operation clones.
	nOps                                  int64
	opT0, opStride                        int64
	nState, nCkpt, nLog, nErr, nRow, nEvt int64
	opsByDef                              map[string][]int64

	// What the writers wrote, per family .
	keys, keyBytes, valBytes []atomic.Int64
	evtShort                 atomic.Int64 // events asked of a template with fewer
	// metaValBytes is the size of the opv3:meta: value rewriteMeta wrote.
	metaValBytes int64
}

func newGen(fx *fixture, seed *seedUnits, p1 []p1Family, scale float64) (*gen, error) {
	g := &gen{fx: fx, seed: seed, p1: p1, scale: scale}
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
	g.nOps = c("opv2:op:")
	g.nState, g.nCkpt, g.nLog, g.nErr, g.nRow, g.nEvt = c("opv2:state:"), c("opv3:ckpt:"), c("opv2:log:"), c("opv2:err:"), c("opv2:row:"), c("opv3:evt:")
	if c("act:info:") > 0 {
		return nil, fmt.Errorf("the fixture holds fewer act:info: rows than the target: info entries are not cloned")
	}
	if c("opv2:rowix:") != g.nRow {
		return nil, fmt.Errorf("opv2:row: and opv2:rowix: grow by different counts (%d, %d)", g.nRow, c("opv2:rowix:"))
	}
	// A child family that takes at most one row per parent clone (a state or
	// checkpoint row per operation, an op index row per entry) is placed with
	// quota(...) == 1, which assigns nothing past one per parent: a child count
	// above its parent's would drop the rest without a word. The debug tier is
	// placed the same way among the m entries, but m is nEntry plus nDebug, so
	// nDebug <= m holds by construction and is not checked here.
	m := g.nEntry + g.nDebug
	for _, ch := range []struct {
		child, parent string
		n, of         int64
	}{
		{"opv2:state:", "opv2:op:", g.nState, g.nOps},
		{"opv3:ckpt:", "opv2:op:", g.nCkpt, g.nOps},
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

	// Operations.
	g.opT0 = seed.opWindow.lo
	g.opStride = max(10e6, (seed.opWindow.hi-seed.opWindow.lo)/(g.nOps+1))
	g.opsByDef = map[string][]int64{}
	for i := int64(0); i < g.nOps; i++ {
		d := g.opTpl(i).def
		g.opsByDef[d] = append(g.opsByDef[d], i)
	}
	if g.nOps == 0 && (g.nState+g.nCkpt+g.nLog+g.nErr+g.nRow+g.nEvt > 0) {
		return nil, fmt.Errorf("scale %v grows operation children but no operation: raise -scale so the operation families grow", scale)
	}

	return g, nil
}

func (g *gen) opTpl(i int64) *unit { return g.seed.ops[i%int64(len(g.seed.ops))] }

type opRef struct {
	id    string
	start int64
	tpl   *unit
}

func (g *gen) opAt(i int64) opRef {
	start := g.opT0 + (i+1)*g.opStride
	return opRef{id: ulid(msOf(start), rOp, i), start: start, tpl: g.opTpl(i)}
}

// opFor is the operation an activity entry that carries one points at: a clone
// operation of the template operation's definition when there is one, else any
// clone operation, else (a scale with no operation clones) a fixture operation.
func (g *gen) opFor(def string, ord int64) string {
	if g.nOps == 0 {
		return g.seed.ops[ord%int64(len(g.seed.ops))].id
	}
	if l := g.opsByDef[def]; len(l) > 0 {
		return g.opAt(l[ord%int64(len(l))]).id
	}
	return g.opAt(ord % g.nOps).id
}

// sink is a worker's batch writer and its local counts.
type sink struct {
	db                       *pebble.DB
	b                        *pebble.Batch
	rows, bytes              int
	keys, keyBytes, valBytes []int64
	other                    int64
}

func (g *gen) newSink(db *pebble.DB) *sink {
	n := len(famTable)
	return &sink{db: db, b: db.NewBatch(), keys: make([]int64, n), keyBytes: make([]int64, n), valBytes: make([]int64, n)}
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
	return nil
}

// worker is a task's reusable buffers.
type worker struct {
	g          *gen
	s          *sink
	vals       []string
	kbuf, vbuf []byte
	hbuf       []byte
	opHash     string // opsV3RowHash of the unit's opv2:op row, "" outside an operation
}

var (
	famOpV2   = famOf("opv2:op:")
	famProgV3 = famOf("opv3:prog:")
)

// opsV3RowHash is store.opsV3RowHash: the first 128 bits of the SHA-256 of the
// opv2:op row's bytes, hex (internal/books/store/pebble_store_ops_v3_migrate.go).
// The operation's opv3:prog record carries it as v2_row_hash (RunRecord.V2RowHash,
// iface_ops_v3.go: stored on opv3:prog: by the "RUN RECORD SPLIT"), and the boot's
// opv3 migration (MigrateOpsV2ToV3) skips a run whose hash matches its row and
// re-derives, with a "migrate" event, one whose does not. A clone's row has its
// own ids, clock and padding, so the template's hash would name no row of the
// clone's and a boot would rewrite every clone.
func opsV3RowHash(row []byte) string {
	sum := sha256.Sum256(row)
	return hex.EncodeToString(sum[:16])
}

var hashField = []byte(`"v2_row_hash":"`)

// stampRunHash overwrites the 32 hex digits of v2_row_hash in a built opv3:prog
// value with hash. The field is the same width in every record, so the value's
// length (and the family's byte share) is unchanged.
func stampRunHash(val []byte, hash string) error {
	i := bytes.Index(val, hashField)
	if i < 0 {
		return nil // a record with no hash: nothing names the row
	}
	at := i + len(hashField)
	if at+len(hash) >= len(val) || val[at+len(hash)] != '"' {
		return fmt.Errorf("opv3:prog value: v2_row_hash is not %d characters", len(hash))
	}
	copy(val[at:], hash)
	return nil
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
	if r.fam == famProgV3 && w.opHash != "" {
		if err := stampRunHash(w.vbuf, w.opHash); err != nil {
			return err
		}
	}
	return w.s.put(r.fam, w.kbuf, w.vbuf)
}

func (w *worker) emitUnit(u *unit, p *params, ord int64) error {
	w.vals = u.fill(w.vals, p)
	w.opHash = ""
	for i := range u.rows {
		if u.rows[i].fam == famOpV2 {
			w.hbuf = w.value(w.hbuf, &u.rows[i], w.vals, ord)
			w.opHash = opsV3RowHash(w.hbuf)
		}
	}
	for i := range u.rows {
		if err := w.emit(&u.rows[i], w.vals, ord); err != nil {
			return err
		}
	}
	w.opHash = ""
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
	seed, err := buildSeed(fx)
	if err != nil {
		return nil, err
	}
	g, err := newGen(fx, seed, p1, scale)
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
	if err := g.rewriteMeta(db); err != nil {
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
// faster. It is an event shortfall (a template operation asked for more events
// than it has) and a grown family with no reason in families.go whose generated
// count is not its planned clone count.
func (g *gen) shortfall(rep *generateReport) error {
	var short []string
	if rep.EventShortfall > 0 {
		short = append(short, fmt.Sprintf("%d opv3:evt: rows were asked of template operations with fewer events (event_shortfall)", rep.EventShortfall))
	}
	for i, fr := range rep.Families {
		if fr.Disposition == dispGrow && fr.Reason == "" && fr.Generated != g.plans[i].clones {
			short = append(short, fmt.Sprintf("%s: generated %d keys against a plan of %d, and families.go gives no reason for a difference", fr.Prefix, fr.Generated, g.plans[i].clones))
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
	for from := int64(0); from < g.nOps; from += opsPerTask {
		from, to := from, min(from+opsPerTask, g.nOps)
		run(func(w *worker) error { return g.ops(w, from, to) })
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
			p.ids[rOp] = g.opFor(u.opDef, opOrd)
		}
		if err := w.emitUnit(u, &p, ord); err != nil {
			return err
		}
	}
	return nil
}

// ops writes clone operations [from, to): the operation's own rows, its events,
// optional state and checkpoint rows, and its share of the log, error and plan
// row children, all keyed by the operation's new id and clocked from its start.
func (g *gen) ops(w *worker, from, to int64) error {
	var p params
	for i := from; i < to; i++ {
		oc := g.opAt(i)
		p = params{newBase: oc.start}
		p.ids[rOp] = oc.id
		p.ids[rTrace] = ulid(msOf(oc.start), rTrace, i)
		p.ids[rSpan] = ulid(msOf(oc.start), rSpan, i)
		if err := w.emitUnit(oc.tpl, &p, i); err != nil {
			return err
		}
		// The operation's event history: a prefix of the template's.
		if e := quota(i, g.nOps, g.nEvt); e > 0 {
			if e > int64(len(oc.tpl.evts)) {
				g.evtShort.Add(e - int64(len(oc.tpl.evts)))
				e = int64(len(oc.tpl.evts))
			}
			w.vals = oc.tpl.fill(w.vals, &p)
			for k := int64(0); k < e; k++ {
				if err := w.emit(&oc.tpl.evts[k], w.vals, i); err != nil {
					return err
				}
			}
		}
		if quota(i, g.nOps, g.nState) == 1 {
			su := g.seed.states[before(i, g.nOps, g.nState)%int64(len(g.seed.states))]
			sp := params{newBase: oc.start}
			sp.ids[rOp] = oc.id
			if err := w.emitUnit(su, &sp, before(i, g.nOps, g.nState)); err != nil {
				return err
			}
		}
		if quota(i, g.nOps, g.nCkpt) == 1 {
			cu := g.seed.ckpts[before(i, g.nOps, g.nCkpt)%int64(len(g.seed.ckpts))]
			cp := params{newBase: oc.start}
			cp.ids[rOp] = oc.id
			if err := w.emitUnit(cu, &cp, before(i, g.nOps, g.nCkpt)); err != nil {
				return err
			}
		}
		if err := g.children(w, i, oc); err != nil {
			return err
		}
	}
	return nil
}

// children writes operation i's log, error and plan row rows.
func (g *gen) children(w *worker, i int64, oc opRef) error {
	var p params
	p.ids[rOp] = oc.id
	p.ids[rDef] = strconv.Quote(oc.tpl.def)
	p.ids[rPlugin] = strconv.Quote(oc.tpl.plugin)

	logF, errF := famOf("opv2:log:"), famOf("opv2:err:")
	nl, ol := quota(i, g.nOps, g.nLog), before(i, g.nOps, g.nLog)
	for k := int64(0); k < nl; k++ {
		u := g.seed.logs[(ol+k)%int64(len(g.seed.logs))]
		ts := oc.start + (k+1)*1000
		p.newBase = ts
		w.vals = u.fill(w.vals, &p)
		w.kbuf = fmt.Appendf(w.kbuf[:0], "opv2:log:%s:%020d:%010d", oc.id, ts, k+1)
		w.vbuf = u.rows[0].val.build(w.vbuf, w.vals, g.plans[logF].want(ol+k))
		if err := w.s.put(logF, w.kbuf, w.vbuf); err != nil {
			return err
		}
	}
	ne, oe := quota(i, g.nOps, g.nErr), before(i, g.nOps, g.nErr)
	for k := int64(0); k < ne; k++ {
		u := g.seed.errs[(oe+k)%int64(len(g.seed.errs))]
		ts := oc.start + (k+1)*1000 + 500
		p.newBase = ts
		w.vals = u.fill(w.vals, &p)
		w.kbuf = fmt.Appendf(w.kbuf[:0], "opv2:err:%s:%020d", oc.id, ts)
		w.vbuf = u.rows[0].val.build(w.vbuf, w.vals, g.plans[errF].want(oe+k))
		if err := w.s.put(errF, w.kbuf, w.vbuf); err != nil {
			return err
		}
	}
	rowF, ixF := famOf("opv2:row:"), famOf("opv2:rowix:")
	nr, or := quota(i, g.nOps, g.nRow), before(i, g.nOps, g.nRow)
	for k := int64(0); k < nr; k++ {
		rp := &g.seed.rowPairs[(or+k)%int64(len(g.seed.rowPairs))]
		name := fmt.Sprintf("row-%09d", or+k)
		p.ids[rName] = name
		w.vals = rp.row.fill(w.vals, &p)
		w.kbuf = fmt.Appendf(w.kbuf[:0], "opv2:row:%s:%s%s", oc.id, rp.dir, name)
		w.vbuf = rp.row.rows[0].val.build(w.vbuf, w.vals, g.plans[rowF].want(or+k))
		if err := w.s.put(rowF, w.kbuf, w.vbuf); err != nil {
			return err
		}
		w.kbuf = fmt.Appendf(w.kbuf[:0], "opv2:rowix:%s:%s%s", oc.id, rp.dir, name)
		if err := w.s.put(ixF, w.kbuf, rp.rowix); err != nil {
			return err
		}
	}
	return nil
}

// rewriteMeta re-derives opv3:meta:counts, the aggregate of runs by state and by
// definition, from the final run set: the fixture's counts plus the clones'.
func (g *gen) rewriteMeta(db *pebble.DB) error {
	type counts struct {
		ByState map[string]int64 `json:"by_state"`
		ByDef   map[string]int64 `json:"by_def"`
		Total   int64            `json:"total"`
	}
	rows := g.fx.rows[famOf("opv3:meta:")]
	if len(rows) != 1 {
		return fmt.Errorf("opv3:meta: want one row, the fixture holds %d", len(rows))
	}
	var c counts
	dec := json.NewDecoder(bytes.NewReader(rows[0].val))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return fmt.Errorf("%s: %w (the generator re-derives only by_state, by_def and total)", rows[0].key, err)
	}
	for i := int64(0); i < g.nOps; i++ {
		t := g.opTpl(i)
		c.ByState[t.state]++
		c.ByDef[t.def]++
		c.Total++
	}
	out, err := json.Marshal(c)
	if err != nil {
		return err
	}
	g.metaValBytes = int64(len(out))
	return db.Set(rows[0].key, out, pebble.NoSync)
}

// generateReport is the counts-only record of a run.
type generateReport struct {
	Scale    float64        `json:"scale"`
	Families []familyReport `json:"families"`
	// OtherKeys is the fixture's keys outside every counted family; the generator
	// adds none there.
	OtherKeys int64 `json:"other_keys"`
	// EventShortfall is the events asked of a template operation with fewer.
	EventShortfall int64 `json:"event_shortfall"`
	// SkippedTemplates counts the fixture's would-be templates left out of their
	// pool because a row of theirs is torn; SkippedTemplateKeys names that row.
	SkippedTemplates    int64    `json:"skipped_templates"`
	SkippedTemplateKeys []string `json:"skipped_template_keys,omitempty"`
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
	// family, or a grown family whose Reason says why. The driver recomputes it
	// after the identity stage, and the Go tests hold it to a pinned table.
	Deviation int64    `json:"deviation"`
	Notes     []string `json:"notes,omitempty"`
}

func (g *gen) report() *generateReport {
	rep := &generateReport{
		Scale: g.scale, OtherKeys: g.fx.other, EventShortfall: g.evtShort.Load(),
		SkippedTemplates: int64(len(g.seed.skipped)), SkippedTemplateKeys: g.seed.skipped,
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
		if f.prefix == "opv3:meta:" {
			// Re-derived in place (rewriteMeta): the one value is the rewritten
			// one, not the fixture's.
			fr.RawValBytes = g.metaValBytes
		}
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
