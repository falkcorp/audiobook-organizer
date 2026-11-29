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
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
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
// is behind ONE unexported seam, flushStart. Everything else about a flush
// (the rows, evaluating them, the one batch that inserts the run and deletes
// the rows) is here. With the seam unset, which is production until the
// executor-internal flush origin is admitted (owner item 35), nothing is
// flushed: the held rows wait, and the debouncer says so once, at ERROR, at
// boot. It never drops a row.

// flushStarter is the flush-start seam: it answers who the run a flush
// enqueues is, for kind d and the params the flush composed. The engine stages
// the run itself (stageFlushRun) into the batch that deletes the rows, so the
// starter never touches storage.
type flushStarter func(ctx context.Context, d *def, params json.RawMessage) (prepared, error)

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
}

func newDebouncer(defs map[tasks.Kind]*def) *debouncer {
	db := &debouncer{wake: make(chan struct{}, 1), st: map[tasks.Kind]*holdState{}}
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

// debounceRecheck is how often held rows are looked at again.
func debounceRecheck(d *def) time.Duration { return debounceWindow(d) }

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
	if e.flushStart == nil {
		// Nothing is armed and the debouncer does not start (Run): the rows
		// wait for a boot that has a starter. They are not read, counted as
		// pending or dropped.
		e.log.Error("debounce flush has no starter: held subjects are not flushed and wait; nothing is dropped",
			"missing", "executor flush starter (the executor-internal debounce origin, owner item 35)",
			"kinds", len(db.kinds))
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
		rows = append(rows, heldRow{bucket: b.Bucket, subject: b.Subjects[0], first: b.First, last: b.Last})
	}
	slices.SortFunc(rows, func(a, b heldRow) int {
		if c := a.first.Compare(b.first); c != 0 {
			return c
		}
		return strings.Compare(tasks.FormatRef(a.subject), tasks.FormatRef(b.subject))
	})
	return rows, nil
}

// flushKind is one pass over kind's hold: it flushes what is ready into one
// run. byArrival says arrivals caused the pass.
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
	rows, err := e.heldRows(ctx, d.kind)
	if err != nil {
		e.log.Warn("debounce flush could not read the hold", "kind", d.kind, "err", err)
		remain = true
		return
	}
	if len(rows) == 0 {
		return
	}
	if err := e.flushRows(ctx, d, rows); err != nil {
		if ctx.Err() == nil {
			e.log.Warn("debounce flush failed; the subjects stay held", "kind", d.kind, "subjects", len(rows), "err", err)
		}
		remain = true
		return
	}
	e.wakeDispatcher()
}

// flushRows enqueues one run for every subject of rows and deletes their rows,
// in ONE batch: the run and the removal of what it carries commit together or
// not at all.
func (e *executor) flushRows(ctx context.Context, d *def, rows []heldRow) error {
	subjects := make([]entity.Ref, 0, len(rows))
	for _, r := range rows {
		if !slices.Contains(subjects, r.subject) {
			subjects = append(subjects, r.subject)
		}
	}
	params, err := json.Marshal(tasks.DebounceParams{Subjects: subjects})
	if err != nil {
		return err
	}
	prep, err := e.flushStart(ctx, d, params)
	if err != nil {
		return fmt.Errorf("flush start: %w", err)
	}
	return e.write(ctx, func(ctx context.Context, b *storage.Batch) error {
		if _, err := e.stageFlushRun(ctx, b, prep); err != nil {
			return err
		}
		for _, r := range rows {
			if err := e.runs.Debounce(ctx, b, tasks.DebounceBucket{Kind: d.kind, Bucket: r.bucket}); err != nil {
				return err
			}
		}
		return nil
	})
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
// kind's Common.Subjects when it sets one (so a kind that accepts another
// params shape names its subjects itself), else as tasks.DebounceParams. A
// start with no subject, or a subject without a module, kind or ID, is
// refused; duplicates collapse.
func (e *executor) debounceSubjects(d *def, params json.RawMessage) ([]entity.Ref, error) {
	var refs []entity.Ref
	if d.c.Subjects != nil {
		r, err := d.c.Subjects(params)
		if err != nil {
			return nil, fmt.Errorf("executor: %s: Subjects: %w", d.kind, err)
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
