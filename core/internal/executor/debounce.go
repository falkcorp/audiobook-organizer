// file: core/internal/executor/debounce.go
// version: 0.1.0
// guid: 3b9e1c70-6a24-4d58-8f13-c2d70e5a94b6
// last-edited: 2026-11-28

package executor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
	"golang.org/x/sync/errgroup"
)

// The debounce window engine (F5-18).
//
// A kind that declares tasks.Debounce makes no run when it is started. The
// start (stageStart's arrival branch) holds each subject of its params as one
// row of c/tasks/debounce/<kind>/ (Bucket "s:" + FormatRef(subject), First the
// first arrival and kept across holds, Last the latest), in the caller's own
// batch, so StartIn, the outbox relay and rc.Enqueue keep their atomicity.
// This file is the other half: one goroutine, the debouncer on e.bg, decides
// when a kind's hold is flushed and enqueues one run for the subjects that
// were collected.
//
// When a kind is due, per kind:
//
//   - while arrivals are pending: min(lastArrival + Window, firstArrival + MaxWait),
//     the window restarting on each arrival but the first flush never waiting
//     past MaxWait;
//   - otherwise, while held rows may exist: lastFire + Recheck (Recheck
//     defaults to Window, the v2 5 s cadence).
//
// Nothing is armed for a kind with no arrivals and no held rows, and the
// goroutine does not start at all unless a registered kind declares Debounce,
// so an executor without one sees no new timer.
//
// Boot: debounceReload (called from Run after the resume sweep and before the
// dispatcher) recomputes each kind's due time from the rows that survived: the
// earliest First of the kind and "now" as the latest arrival, so a hold older
// than MaxWait flushes at once and a fresh one waits one window (v2's debounce
// reload, 05-tasks).
//
// Flush start. Who the flushed run is (its actor, origin, grants and priority)
// is behind ONE unexported seam, flushStart, which defaults to flushRunStart
// below: the kind's own module system actor, the executor's flush origin
// (originDebounce), Live. Everything else about a flush (the rows, evaluating
// them, the one batch that inserts the run and deletes the rows) is here.
// Tests replace the seam to hold a flush mid-start or to read what it was asked.

// flushStarter is the flush-start seam: it answers who the run a flush
// enqueues is, for kind d and the params the flush composed. The engine stages
// the run itself (stageFlushRun) into the batch that deletes the rows, so the
// starter never touches storage.
type flushStarter func(ctx context.Context, d *def, params json.RawMessage) (prepared, error)

// flushRunStart is the production flushStarter: the run a flush enqueues is the
// kind's own module's system actor's, started Live from the executor's flush
// origin (owner item 35, approved 2026-11-29). The held subjects were each
// admitted at their arrival, on the arriving caller's Perms.Start (or, for the
// module's own system actor, on D1 (i)), so the flush is the one start that does
// not ask Start again: admitsSystemStart admits originDebounce for a kind that
// declares Debounce and for nothing else. The run records Grants "" and no
// ChildrenChecked (a system actor's), and its recorded origin "debounce" is not
// a system origin (systemOrigin), so what the run enqueues is judged on Start
// like a person's run's children. It goes through prepare, never stageStart:
// a Debounce kind staged there is an arrival and would hold its subjects again.
func (e *executor) flushRunStart(ctx context.Context, d *def, params json.RawMessage) (prepared, error) {
	req := tasks.StartRequest{
		Actor:  tasks.Actor{AuthMethod: systemMethod, System: d.module},
		Mode:   tasks.ModeRequestLive,
		Params: params,
	}
	return e.prepare(ctx, d.kind, req, starter{origin: startOrigin{kind: originDebounce}}, modeRequired)
}

// subjectRowPrefix marks a per-subject hold row's bucket name.
const subjectRowPrefix = "s:"

// subjectBucket is the bucket name of ref's hold row.
func subjectBucket(ref entity.Ref) string { return subjectRowPrefix + tasks.FormatRef(ref) }

// debounceWindow is d's quiet period: Debounce.Window or its default.
func debounceWindow(d *def) time.Duration {
	if w := d.c.Debounce.Window; w > 0 {
		return w
	}
	return tasks.DefaultDebounceWindow
}

// debounceMaxWait is how long a subject's first arrival may be held back by
// later ones: Debounce.MaxWait or its default, and never below the window.
func debounceMaxWait(d *def) time.Duration {
	m := d.c.Debounce.MaxWait
	if m <= 0 {
		m = tasks.DefaultDebounceMaxWait
	}
	return max(m, debounceWindow(d))
}

// holdState is one kind's timing state. Under debouncer.mu.
type holdState struct {
	first, last time.Time // the pending arrivals' first and latest time; zero: none pending
	holding     bool      // rows may exist: the kind is polled every Recheck
	fired       time.Time // when the last pass began (the loop's start before the first)
	retry       time.Time // a pass that could not run asks again at this time; zero: none
}

// debouncer is the state the flush goroutine and the arrivals share.
type debouncer struct {
	kinds []*def // the registered Debounce kinds, in kind order
	wake  chan struct{}
	mu    sync.Mutex
	st    map[tasks.Kind]*holdState

	// checked is when each held subject's requirement was last asked, per kind
	// and row bucket. Only the flush goroutine touches it (judgeRows, forget),
	// so it needs no lock. It starts empty at every boot, which makes every
	// held subject due at once.
	checked map[tasks.Kind]map[string]time.Time
}

func newDebouncer(defs map[tasks.Kind]*def) *debouncer {
	db := &debouncer{wake: make(chan struct{}, 1), st: map[tasks.Kind]*holdState{}, checked: map[tasks.Kind]map[string]time.Time{}}
	for _, k := range sortedKinds(defs) {
		if d := defs[k]; d.c.Debounce != nil {
			db.kinds = append(db.kinds, d)
			db.st[k] = &holdState{}
		}
	}
	return db
}

func sortedKinds(defs map[tasks.Kind]*def) []tasks.Kind {
	out := make([]tasks.Kind, 0, len(defs))
	for k := range defs {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// arrived records that rows of kind were staged at now. It is called from the
// staging of the start, which is before its batch commits (StartIn's batch
// belongs to the caller), so a pass can run between the note and the commit
// and find nothing: every pass an arrival caused is therefore followed by one
// more poll (holding), which finds such a row.
func (db *debouncer) arrived(kind tasks.Kind, now time.Time) {
	db.mu.Lock()
	if s := db.st[kind]; s != nil {
		if s.first.IsZero() {
			s.first = now
		}
		s.last = now
	}
	db.mu.Unlock()
	select {
	case db.wake <- struct{}{}:
	default:
	}
}

// due is when kind's next pass is due, and whether one is.
func (db *debouncer) due(d *def, s *holdState) (time.Time, bool) {
	switch {
	case !s.retry.IsZero():
		return s.retry, true
	case !s.first.IsZero():
		return minTime(s.last.Add(debounceWindow(d)), s.first.Add(debounceMaxWait(d))), true
	case s.holding:
		return s.fired.Add(debounceRecheck(d)), true
	}
	return time.Time{}, false
}

// debounceRecheck is how often held rows are looked at again: Recheck, which
// defaults to the window (the v2 cadence).
func debounceRecheck(d *def) time.Duration {
	if r := d.c.Debounce.Recheck; r > 0 {
		return r
	}
	return debounceWindow(d)
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// next is the earliest due time over every kind.
func (db *debouncer) next() (time.Time, bool) {
	db.mu.Lock()
	defer db.mu.Unlock()
	var at time.Time
	var any bool
	for _, d := range db.kinds {
		if t, ok := db.due(d, db.st[d.kind]); ok && (!any || t.Before(at)) {
			at, any = t, true
		}
	}
	return at, any
}

// take claims every kind due at now: it clears the pending arrivals (a row
// staged after this point notes itself again) and returns the kinds with
// whether arrivals had caused the pass.
func (db *debouncer) take(now time.Time) (due []*def, byArrival []bool) {
	db.mu.Lock()
	defer db.mu.Unlock()
	for _, d := range db.kinds {
		s := db.st[d.kind]
		if t, ok := db.due(d, s); !ok || t.After(now) {
			continue
		}
		due = append(due, d)
		byArrival = append(byArrival, !s.first.IsZero())
		s.first, s.last, s.retry = time.Time{}, time.Time{}, time.Time{}
		s.fired = now
	}
	return due, byArrival
}

// checkedOf is kind's last-asked times, created on first use. Flush goroutine only.
func (db *debouncer) checkedOf(kind tasks.Kind) map[string]time.Time {
	m := db.checked[kind]
	if m == nil {
		m = map[string]time.Time{}
		db.checked[kind] = m
	}
	return m
}

// forget drops the last-asked time of every subject that is no longer held:
// keep is the set of buckets still held (nil: none). Flush goroutine only.
func (db *debouncer) forget(kind tasks.Kind, keep map[string]struct{}) {
	m := db.checked[kind]
	for b := range m {
		if _, ok := keep[b]; !ok {
			delete(m, b)
		}
	}
}

// done records what a pass found: whether rows of the kind remain.
func (db *debouncer) done(kind tasks.Kind, byArrival, remain bool, retry time.Time) {
	db.mu.Lock()
	defer db.mu.Unlock()
	s := db.st[kind]
	// A pass that arrivals caused is followed by one more poll even when it
	// left no row: see arrived.
	s.holding = remain || byArrival
	s.retry = retry
}

// debounceReload is the boot step: it recomputes each Debounce kind's due time
// from the rows that survived the restart. It runs before the dispatcher
// starts and before the debouncer does, so nothing races it.
func (e *executor) debounceReload(ctx context.Context) error {
	db := e.deb
	if len(db.kinds) == 0 {
		return nil
	}
	earliest := map[tasks.Kind]time.Time{}
	for row, err := range e.runs.DebounceBuckets(ctx) {
		if err != nil {
			return fmt.Errorf("executor: debounce reload: %w", err)
		}
		if _, ok := db.st[row.Kind]; !ok {
			continue // a kind this boot does not register: its rows are not ours to flush
		}
		if t, seen := earliest[row.Kind]; !seen || row.First.Before(t) {
			earliest[row.Kind] = row.First
		}
	}
	now := e.now()
	db.mu.Lock()
	defer db.mu.Unlock()
	for _, d := range db.kinds {
		s := db.st[d.kind]
		s.fired = now // a hold is looked at one Recheck after boot at the earliest, not at once
		if first, ok := earliest[d.kind]; ok {
			s.first, s.last, s.holding = first, now, true
		}
	}
	return nil
}

// debouncer is the flush goroutine (on e.bg: Shutdown waits for it).
func (e *executor) debouncer() {
	defer e.bg.Done()
	db := e.deb
	for {
		var tc <-chan time.Time
		var tm *time.Timer
		if at, ok := db.next(); ok {
			tm = time.NewTimer(max(at.Sub(e.now()), 0))
			tc = tm.C
		}
		select {
		case <-e.bgCtx.Done():
			if tm != nil {
				tm.Stop()
			}
			return
		case <-db.wake:
		case <-tc:
		}
		if tm != nil {
			tm.Stop()
		}
		due, byArrival := db.take(e.now())
		for i, d := range due {
			if e.bgCtx.Err() != nil {
				return
			}
			e.flushKind(e.bgCtx, d, byArrival[i])
		}
	}
}

// heldRow is one subject's hold row, as a pass read it.
type heldRow struct {
	bucket      string
	subject     entity.Ref
	rev         uint64 // the row's revision as the pass read it
	first, last time.Time
}

// heldRows reads kind's per-subject rows, ordered by First then subject.
func (e *executor) heldRows(ctx context.Context, kind tasks.Kind) ([]heldRow, error) {
	var rows []heldRow
	for b, err := range e.runs.DebounceBuckets(ctx) {
		if err != nil {
			return nil, err
		}
		if b.Kind != kind || !strings.HasPrefix(b.Bucket, subjectRowPrefix) || len(b.Subjects) == 0 {
			continue
		}
		rows = append(rows, heldRow{bucket: b.Bucket, subject: b.Subjects[0], rev: b.Rev, first: b.First, last: b.Last})
	}
	slices.SortFunc(rows, func(a, b heldRow) int {
		if c := a.first.Compare(b.first); c != 0 {
			return c
		}
		return strings.Compare(tasks.FormatRef(a.subject), tasks.FormatRef(b.subject))
	})
	return rows, nil
}

// drainLegacy turns the multi-subject buckets the cutover (m4) imported into the
// per-subject hold rows, so the pass that follows judges and flushes them like any
// arrival. HEAD kept a debounce bucket as one row per pending subject and m4 folds
// them into ONE record per kind, Bucket "" with every subject in it: a record the
// per-subject pass does not read (heldRows takes only "s:" rows), so without this
// step those subjects would wait forever. Each such record is replaced by one row
// per subject, First and Last the record's, merged into a row the subject already
// has (the earliest First wins, as for any arrival), in ONE batch with the record's
// deletion, which names the revision this read saw: a record that changed since
// is left for the next pass. Nothing else writes a record of this shape natively,
// so the guard is never hit in practice. A subject without a module, kind or ID
// cannot be held and is dropped with a warning. Runs on the flush goroutine, after
// the readiness gate (it touches rows) and before the rows are read.
func (e *executor) drainLegacy(ctx context.Context, d *def) error {
	var legacy []tasks.DebounceBucket
	for b, err := range e.runs.DebounceBuckets(ctx) {
		if err != nil {
			return err
		}
		if b.Kind == d.kind && !strings.HasPrefix(b.Bucket, subjectRowPrefix) {
			legacy = append(legacy, b)
		}
	}
	for _, rec := range legacy {
		var subjects []entity.Ref
		skipped := 0
		for _, s := range rec.Subjects {
			switch {
			case s.Module == "" || s.Kind == "" || s.ID == "":
				skipped++
			case !slices.Contains(subjects, s):
				subjects = append(subjects, s)
			}
		}
		err := e.write(ctx, func(ctx context.Context, b *storage.Batch) error {
			for _, s := range subjects {
				row := tasks.DebounceBucket{Kind: d.kind, Bucket: subjectBucket(s), Subjects: []entity.Ref{s}, First: rec.First, Last: rec.Last}
				if err := e.runs.Debounce(ctx, b, row); err != nil {
					return err
				}
			}
			return e.runs.Debounce(ctx, b, tasks.DebounceBucket{Kind: d.kind, Bucket: rec.Bucket, FlushIfRev: rec.Rev})
		})
		if errors.Is(err, tasks.ErrDebounceChanged) {
			continue
		}
		if err != nil {
			return err
		}
		if skipped > 0 {
			e.log.Warn("debounce dropped imported subjects that cannot be held (no module, kind or ID)", "kind", d.kind, "count", skipped)
		}
		e.log.Info("debounce drained an imported bucket into per-subject holds", "kind", d.kind, "subjects", len(subjects))
	}
	return nil
}

// reasonNotWhile is the reason of a run that waits for a NotWhile kind to
// finish. A waiting_deps run with any other reason was not made by this executor:
// the cutover imports HEAD's deps waits with none.
const reasonNotWhile = "not_while"

// The reasons holdImportedWait ends an imported wait with.
const (
	reasonMovedToHold = "moved to the debounce hold"
	reasonNoSubject   = "no subject: its requirement can never hold"
)

// holdImportedWait is the boot step for a waiting_deps run the cutover imported
// for a kind whose readiness is a Debounce.Requires (F3). HEAD parks a run it
// cannot dispatch yet in waiting_deps and releases it on NotWhile alone, so left
// there the run would be released and dispatched ungated, the very thing the
// requirement exists to prevent. Its subjects, read as a start of the kind reads
// them, go to the hold as rows of their own (First the run's creation, so a
// subject that waited is not made to wait a window again) and the run ends
// interrupted_dropped, in ONE batch, so a subject is never in both or in
// neither. A run with no subject to hold (HEAD parked those too, and could never
// satisfy them) ends with the reason saying so. It is never dispatched. It runs
// in the resume sweep, before the debouncer reloads the hold and before the
// dispatcher, so the rows it stages are the ones the reload arms.
func (e *executor) holdImportedWait(ctx context.Context, rec tasks.RunRecord, d *def) error {
	subjects, err := e.debounceSubjects(d, rec.Params)
	reason := reasonMovedToHold
	if err != nil || len(subjects) == 0 {
		subjects, reason = nil, reasonNoSubject
	}
	now := e.now()
	first := rec.Created
	if first.IsZero() {
		first = now // a zero First is a flush to the store, never a hold
	}
	_, err = e.move(ctx, rec.ID, func(cur tasks.RunRecord) (tasks.RunRecord, tasks.RunEvent, error) {
		if cur.State != tasks.StateWaitingDeps || cur.Reason == reasonNotWhile {
			return cur, tasks.RunEvent{}, errStale(cur, "hold imported wait")
		}
		next := cur
		next.State, next.Reason, next.Finished = tasks.StateInterruptedDropped, reason, now
		return next, tasks.RunEvent{Event: "resume", Reason: reason}, nil
	}, func(ctx context.Context, b *storage.Batch, _ tasks.RunRecord) error {
		for _, s := range subjects {
			row := tasks.DebounceBucket{Kind: d.kind, Bucket: subjectBucket(s), Subjects: []entity.Ref{s}, First: first, Last: now}
			if err := e.runs.Debounce(ctx, b, row); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		e.log.Info("imported waiting run of a Requires kind ended; its subjects are held instead",
			"run", string(rec.ID), "kind", string(d.kind), "subjects", len(subjects), "reason", reason)
	}
	return err
}

// flushKind is one pass over kind's hold: it asks each held subject's
// requirement (when the kind has one), flushes the ready ones into one run and
// drops the gone ones. A subject that is waiting, or whose check failed, stays
// held and is asked again after Recheck. byArrival says arrivals caused the
// pass.
func (e *executor) flushKind(ctx context.Context, d *def, byArrival bool) {
	db := e.deb
	var retry time.Time
	remain := false
	defer func() { db.done(d.kind, byArrival, remain, retry) }()
	e.mu.Lock()
	shutting := e.shutting
	e.mu.Unlock()
	if shutting || e.held(d.kind) {
		// A kind whose module is disabled keeps its rows, and a shutting-down
		// executor flushes nothing; the next boot reloads both.
		remain = true
		return
	}
	req := d.c.Debounce.Requires
	if req != nil && !e.ready(d) {
		// The readiness gate: while the kind's Ready signals are not up (right
		// after a boot, say, when the reload fires a hold past MaxWait at
		// once) no Check is called and no row is touched, so a source that is
		// not warm yet can neither drop a subject as gone nor hold it as
		// waiting on a wrong answer. The next pass is one Recheck away.
		remain = true
		return
	}
	if err := e.drainLegacy(ctx, d); err != nil {
		if ctx.Err() == nil {
			e.log.Warn("debounce flush could not drain the imported buckets; they stay held", "kind", d.kind, "err", err)
		}
		remain = true
		return
	}
	rows, err := e.heldRows(ctx, d.kind)
	if err != nil {
		e.log.Warn("debounce flush could not read the hold", "kind", d.kind, "err", err)
		remain = true
		return
	}
	if len(rows) == 0 {
		db.forget(d.kind, nil)
		return
	}
	ready, gone := rows, []heldRow(nil)
	if req != nil {
		ready, gone, remain = e.judgeRows(ctx, d, req, rows)
		if ctx.Err() != nil {
			remain = true
			return
		}
	}
	if len(ready) == 0 && len(gone) == 0 {
		return
	}
	left, err := e.flushRows(ctx, d, ready, gone)
	if len(left) > 0 {
		remain = true // held again since the verdict: the next pass judges them afresh
	}
	if err != nil {
		if ctx.Err() == nil {
			e.log.Warn("debounce flush failed; the subjects stay held",
				"kind", d.kind, "ready", len(ready), "gone", len(gone), "err", err)
		}
		remain = true
		return
	}
	var dropped, ran int
	for _, r := range gone {
		if !left[r.bucket] {
			dropped++
		}
	}
	for _, r := range ready {
		if !left[r.bucket] {
			ran++
		}
	}
	if dropped > 0 {
		e.log.Info("debounce dropped held subjects that are gone", "kind", d.kind, "requires", req.Name, "count", dropped)
	}
	if ran > 0 {
		e.wakeDispatcher()
	}
}

// judgeRows asks req about the held rows, at most passLimit of them in one
// pass (the ones checked longest ago first, so a held set larger than the cap
// is walked in turn and none starves), and sorts them: ready, gone, and the
// rest, which stay held. remain says rows are left held, so the kind is polled
// again after Recheck. A subject whose check failed is in the rest.
func (e *executor) judgeRows(ctx context.Context, d *def, req *tasks.SubjectRequirement, rows []heldRow) (ready, gone []heldRow, remain bool) {
	db := e.deb
	now := e.now()
	checked := db.checkedOf(d.kind)
	order := slices.Clone(rows) // already First, subject order: the sort is stable
	slices.SortStableFunc(order, func(a, b heldRow) int { return checked[a.bucket].Compare(checked[b.bucket]) })
	if len(order) > passLimit {
		order = order[:passLimit]
	}
	verdicts, errs := e.evaluate(ctx, d, req, order)
	if ctx.Err() != nil {
		return nil, nil, true
	}
	failed := 0
	var firstErr error
	for i, r := range order {
		checked[r.bucket] = now
		switch {
		case errs[i] != nil:
			failed++
			if firstErr == nil {
				firstErr = errs[i]
			}
		case verdicts[i] == tasks.SubjectReady:
			ready = append(ready, r)
		case verdicts[i] == tasks.SubjectGone:
			gone = append(gone, r)
		}
	}
	if failed > 0 {
		e.log.Warn("debounce requirement check failed; those subjects stay held and are asked again",
			"kind", d.kind, "requires", req.Name, "failed", failed, "err", firstErr)
	}
	remain = len(ready)+len(gone) < len(rows)
	held := make(map[string]struct{}, len(rows))
	for _, r := range rows {
		held[r.bucket] = struct{}{}
	}
	for _, r := range slices.Concat(ready, gone) {
		delete(held, r.bucket)
	}
	db.forget(d.kind, held)
	return ready, gone, remain
}

// evaluate runs req.Check for each of rows in a pool of at most
// runtime.NumCPU() goroutines (the check reads a store per subject: this is a
// whole-library-scale loop, and it must neither run one at a time nor fan out
// one goroutine per subject). Each result lands in its own slot, so the pool
// shares nothing but the slices it fills. A Check that returns an error, an
// invalid verdict or panics gives an error for that subject only.
func (e *executor) evaluate(ctx context.Context, d *def, req *tasks.SubjectRequirement, rows []heldRow) ([]tasks.SubjectState, []error) {
	verdicts := make([]tasks.SubjectState, len(rows))
	errs := make([]error, len(rows))
	var g errgroup.Group
	g.SetLimit(runtime.NumCPU())
	for i := range rows {
		if ctx.Err() != nil {
			break
		}
		g.Go(func() error {
			verdicts[i], errs[i] = e.checkOne(ctx, d, req, rows[i].subject)
			return nil
		})
	}
	_ = g.Wait() // the closures return nil: failures are per subject, in errs
	return verdicts, errs
}

// checkOne asks req about one subject and turns a panic or a verdict that is
// not one of the three into an error.
func (e *executor) checkOne(ctx context.Context, d *def, req *tasks.SubjectRequirement, subject entity.Ref) (state tasks.SubjectState, err error) {
	defer func() {
		if r := recover(); r != nil {
			state, err = 0, fmt.Errorf("executor: %s: requirement %q panicked on %s: %v", d.kind, req.Name, tasks.FormatRef(subject), r)
		}
	}()
	state, err = req.Check(ctx, subject)
	if err != nil {
		return 0, fmt.Errorf("executor: %s: requirement %q on %s: %w", d.kind, req.Name, tasks.FormatRef(subject), err)
	}
	switch state {
	case tasks.SubjectReady, tasks.SubjectWaiting, tasks.SubjectGone:
		return state, nil
	}
	return 0, fmt.Errorf("executor: %s: requirement %q gave no verdict (%d) on %s", d.kind, req.Name, state, tasks.FormatRef(subject))
}

// errRestage ends a flush attempt whose batch found a hold that arrived again
// after its verdict: the batch is discarded and the flush is composed again
// without that subject.
var errRestage = errors.New("executor: debounce flush restaged")

// debounceMaxSubjects is the subjects one flushed run of d carries at most.
func debounceMaxSubjects(d *def) int {
	if n := d.c.Debounce.MaxSubjects; n > 0 {
		return n
	}
	return tasks.DefaultDebounceMaxSubjects
}

// flushRows enqueues the runs for the ready rows and deletes their rows and the
// gone rows. It works in batches of at most passLimit rows; each batch commits
// the runs it enqueues together with the deletion of every row it covers, or
// nothing. It returns the buckets it left held because they arrived again
// after the verdict on them was read.
//
// Arrivals run concurrently with the flush, so exclusion is row-guarded, not
// serialised: each row is deleted through RunStore.Debounce naming the revision
// (FlushIfRev) the pass read, which reads the row through the batch under the
// guard that fails the commit if the row changes afterwards, and refuses
// (tasks.ErrDebounceChanged) a row whose revision is no longer that. A subject
// held again between its verdict and the commit therefore keeps its row, is left
// out of the run, and is judged afresh by the pass its arrival causes: it is
// neither lost (its row survives) nor dispatched twice (it is in no run of this
// flush). The revision is bumped by every merge, so this holds for two arrivals
// that carry the same timestamp, which a comparison of Last would not tell apart.
func (e *executor) flushRows(ctx context.Context, d *def, ready, gone []heldRow) (left map[string]bool, err error) {
	left = map[string]bool{}
	for len(ready)+len(gone) > 0 {
		r, g := ready, gone
		if len(r) > passLimit {
			r, g = r[:passLimit], nil
		} else if len(r)+len(g) > passLimit {
			g = g[:passLimit-len(r)]
		}
		dropped, err := e.flushBatch(ctx, d, r, g)
		maps.Copy(left, dropped)
		if err != nil {
			return left, err
		}
		ready, gone = ready[len(r):], gone[len(g):]
	}
	return left, nil
}

// flushBatch is one atomic flush batch of ready and gone rows (see flushRows).
func (e *executor) flushBatch(ctx context.Context, d *def, ready, gone []heldRow) (dropped map[string]bool, err error) {
	dropped = map[string]bool{}
	for {
		var prep []prepared
		r := without(ready, dropped)
		g := without(gone, dropped)
		for chunk := range slices.Chunk(r, debounceMaxSubjects(d)) {
			subjects := make([]entity.Ref, 0, len(chunk))
			for _, row := range chunk {
				if !slices.Contains(subjects, row.subject) {
					subjects = append(subjects, row.subject)
				}
			}
			params, err := json.Marshal(tasks.DebounceParams{Subjects: subjects})
			if err != nil {
				return dropped, err
			}
			p, err := e.flushStart(ctx, d, params)
			if err != nil {
				return dropped, fmt.Errorf("flush start: %w", err)
			}
			prep = append(prep, p)
		}
		if len(r)+len(g) == 0 {
			return dropped, nil
		}
		var changed []string
		err := e.write(ctx, func(ctx context.Context, b *storage.Batch) error {
			changed = changed[:0] // a conflict retry stages everything again from a fresh read
			for _, row := range slices.Concat(r, g) {
				err := e.runs.Debounce(ctx, b, tasks.DebounceBucket{Kind: d.kind, Bucket: row.bucket, FlushIfRev: row.rev})
				if errors.Is(err, tasks.ErrDebounceChanged) {
					changed = append(changed, row.bucket)
				} else if err != nil {
					return err
				}
			}
			if len(changed) > 0 {
				return errRestage // before any run is staged: nothing of this attempt commits
			}
			for _, p := range prep {
				if _, err := e.stageFlushRun(ctx, b, p); err != nil {
					return err
				}
			}
			return nil
		})
		if errors.Is(err, errRestage) {
			for _, bucket := range changed {
				dropped[bucket] = true
			}
			continue
		}
		return dropped, err
	}
}

// without is rows minus the buckets in drop.
func without(rows []heldRow, drop map[string]bool) []heldRow {
	if len(drop) == 0 {
		return rows
	}
	out := make([]heldRow, 0, len(rows))
	for _, r := range rows {
		if !drop[r.bucket] {
			out = append(out, r)
		}
	}
	return out
}

// stageFlushRun stages the run a flush enqueues: a plain insert, never a fold
// (the kind may not set Dedupe, and the run carries more than one caller's
// subjects).
func (e *executor) stageFlushRun(ctx context.Context, b *storage.Batch, p prepared) (tasks.RunID, error) {
	id, err := e.runs.NewID(ctx)
	if err != nil {
		return "", err
	}
	rec := tasks.RunRecord{
		ID: id, Kind: p.d.kind, Mode: p.mode, State: tasks.StateQueued, Actor: p.req.Actor,
		Trigger: tasks.TriggerDebounce, Created: e.now(), Priority: p.prio, Params: p.params,
		Origin: p.origin, WindowChecked: p.windowChecked, ChildrenChecked: p.childrenChecked, Grants: p.grants,
	}
	if err := e.runs.Insert(ctx, b, rec); err != nil {
		return "", err
	}
	e.emitRunChanged(ctx, rec)
	return id, nil
}

// stageArrival stages the start of a Debounce kind: one hold row per subject
// of the params, merged into any row the subject already has (First keeps the
// earliest arrival), into the caller's batch. It makes no run.
func (e *executor) stageArrival(ctx context.Context, b *storage.Batch, p prepared) (tasks.RunRef, error) {
	subjects, err := e.debounceSubjects(p.d, p.params)
	if err != nil {
		return tasks.RunRef{}, err
	}
	now := e.now()
	for _, s := range subjects {
		row := tasks.DebounceBucket{Kind: p.d.kind, Bucket: subjectBucket(s), Subjects: []entity.Ref{s}, First: now, Last: now}
		if err := e.runs.Debounce(ctx, b, row); err != nil {
			return tasks.RunRef{}, err
		}
	}
	e.deb.arrived(p.d.kind, now)
	return tasks.RunRef{Debounced: true}, nil
}

// debounceSubjects reads the subjects of params for kind d: through the
// kind's Debounce.ParseSubjects when it sets one (so a kind that accepts another
// params shape names its subjects itself), else as tasks.DebounceParams. A
// start with no subject, or a subject without a module, kind or ID, is
// refused; duplicates collapse.
func (e *executor) debounceSubjects(d *def, params json.RawMessage) ([]entity.Ref, error) {
	var refs []entity.Ref
	if parse := d.c.Debounce.ParseSubjects; parse != nil {
		r, err := parse(params)
		if err != nil {
			return nil, fmt.Errorf("%w: %s: ParseSubjects: %w", tasks.ErrDebounceParams, d.kind, err)
		}
		refs = r
	} else {
		var dp tasks.DebounceParams
		if err := json.Unmarshal(params, &dp); err != nil {
			return nil, fmt.Errorf("%w: %w", tasks.ErrDebounceParams, err)
		}
		refs = dp.Subjects
	}
	if len(refs) == 0 {
		return nil, fmt.Errorf("%w: %s names none", tasks.ErrDebounceParams, d.kind)
	}
	out := make([]entity.Ref, 0, len(refs))
	for _, r := range refs {
		if r.Module == "" || r.Kind == "" || r.ID == "" {
			return nil, fmt.Errorf("%w: %s names a subject without a module, kind and ID", tasks.ErrDebounceParams, d.kind)
		}
		if !slices.Contains(out, r) {
			out = append(out, r)
		}
	}
	return out, nil
}

// heldSubjectCounts is the held_subjects gauge's reading: the subjects held
// per Debounce kind, from the store (a scan, so it is right after a restart, a
// crash or a restore without any counter to keep). A registered Debounce kind
// with nothing held reads 0.
func (e *executor) heldSubjectCounts(ctx context.Context) (map[tasks.Kind]int64, error) {
	out := map[tasks.Kind]int64{}
	for _, d := range e.deb.kinds {
		out[d.kind] = 0
	}
	if len(out) == 0 {
		return out, nil
	}
	var errs []error
	for b, err := range e.runs.DebounceBuckets(ctx) {
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if _, ok := out[b.Kind]; ok {
			out[b.Kind] += int64(len(b.Subjects))
		}
	}
	return out, errors.Join(errs...)
}
