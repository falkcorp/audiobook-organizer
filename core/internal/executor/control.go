// file: core/internal/executor/control.go
// guid: e0da087e-cd1b-40dd-8ed9-97f8b015517f

package executor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strings"

	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// Scopes the executor checks itself (05-rbac's fixed core:* catalog).
const (
	scopeTasksView   rbac.Permission = "core:tasks.view"
	scopeTasksManage rbac.Permission = "core:tasks.manage"
	// scopeSystemManage is the extra scope a cancel of a Background kind needs.
	scopeSystemManage rbac.Permission = "core:system.manage"
)

// caller resolves the caller of a Client call (principal).
func (e *executor) caller(ctx context.Context) (tasks.Actor, rbac.Checker) {
	a, who, ok := e.principal(ctx)
	if !ok {
		return tasks.Actor{}, nil
	}
	return a, who
}

// Get implements tasks.Client.Get; a run the caller may not view is not
// found (closed).
func (e *executor) Get(ctx context.Context, id tasks.RunID) (tasks.RunView, error) {
	rec, err := e.runs.Get(ctx, id)
	if err != nil {
		return tasks.RunView{}, err
	}
	_, who := e.caller(ctx)
	v := e.viewer(ctx, who)
	if !v.may(rec.Kind) {
		return tasks.RunView{}, fmt.Errorf("%w: %s", tasks.ErrRunNotFound, id)
	}
	return e.viewAs(v, rec), nil
}

// Rows checks visibility on each iteration, just like Log.
func (e *executor) Rows(ctx context.Context, id tasks.RunID) iter.Seq2[tasks.Row, error] {
	return func(yield func(tasks.Row, error) bool) {
		if _, err := e.Get(ctx, id); err != nil {
			yield(tasks.Row{}, err)
			return
		}
		e.runs.Rows(ctx, id)(yield)
	}
}

// Row uses the native point lookup when available. Older stores only
// expose the ordered iterator.
func (e *executor) Row(ctx context.Context, id tasks.RunID, rowID string) (tasks.Row, bool, error) {
	if _, err := e.Get(ctx, id); err != nil {
		return tasks.Row{}, false, err
	}
	if records, ok := e.runs.(tasks.RunRecords); ok {
		return records.Row(ctx, id, rowID)
	}
	for row, err := range e.runs.Rows(ctx, id) {
		if err != nil {
			return tasks.Row{}, false, err
		}
		if row.ID == rowID {
			return row, true, nil
		}
	}
	return tasks.Row{}, false, nil
}

// Checkpoint returns the committed application value. As in Restore, an
// imported checkpoint has no envelope and predates any from-zero marker.
func (e *executor) Checkpoint(ctx context.Context, id tasks.RunID, name string) ([]byte, bool, error) {
	if _, err := e.Get(ctx, id); err != nil {
		return nil, false, err
	}
	if err := tasks.ValidateCheckpointName(name); err != nil {
		return nil, false, err
	}
	raw, found, err := e.runs.Checkpoint(ctx, id, name)
	if err != nil || !found {
		return nil, false, err
	}
	data, attemptOf, _ := unwrapCkpt(raw)
	marker, ok, err := e.runs.Checkpoint(ctx, id, ckptZero)
	if err != nil {
		return nil, false, err
	}
	if ok {
		var zeroFrom int
		if err := json.Unmarshal(unwrapData(marker), &zeroFrom); err != nil {
			return nil, false, fmt.Errorf("executor: invalid from-zero marker for run %s: %w", id, err)
		}
		if attemptOf < zeroFrom {
			return nil, false, nil
		}
	}
	return data, true, nil
}

// Runs implements tasks.Client.Runs, omitting runs the caller may not view.
func (e *executor) Runs(ctx context.Context, q tasks.RunQuery) iter.Seq2[tasks.RunView, error] {
	_, who := e.caller(ctx)
	return func(yield func(tasks.RunView, error) bool) {
		// One rule per kind for the whole iteration. The viewer's memo is a plain
		// map and is never shared between reads, and an iter.Seq2 may be ranged
		// more than once, and from more than one goroutine, so the viewer is
		// built per range here and not once per call to Runs.
		v := e.viewer(ctx, who)
		for rec, err := range e.runs.List(ctx, q) {
			if err != nil {
				e.ins.undecodable("run")
				continue // hidden (5T.5)
			}
			if !v.may(rec.Kind) || e.hiddenBackground(who, rec.Kind, q.Kinds) {
				continue
			}
			if !yield(e.viewAs(v, rec), nil) {
				return
			}
		}
	}
}

// hiddenBackground reports whether a run of kind is left out of a listing for
// caller who: a Background kind (tasks.Common.Background) is hidden from every
// caller with a checker unless the query names it in named. The kernel's own
// reads (who nil) see every run.
func (e *executor) hiddenBackground(who rbac.Checker, kind tasks.Kind, named []tasks.Kind) bool {
	if who == nil {
		return false
	}
	d := e.defs[kind]
	return d != nil && d.c.Background && !slices.Contains(named, kind)
}

// Timeline implements tasks.Client.Timeline: runs finished in [From, To)
// plus unfinished ones, newest first.
//
// The store answers it from its indexes when it can (tasks.TimelineLister).
// Without that, and for a query with no From that names kinds or states, it
// filters Runs: the kind and state indexes then bound the read better than the
// finish time does.
func (e *executor) Timeline(ctx context.Context, q tasks.TimelineQuery) ([]tasks.RunView, error) {
	limit := q.Limit
	if limit <= 0 {
		limit = 100
	}
	limit = min(limit, 1000)
	var out []tasks.RunView
	tl, ok := e.runs.(tasks.TimelineLister)
	if ok && (!q.From.IsZero() || len(q.Kinds) == 0 && len(q.States) == 0) {
		_, who := e.caller(ctx)
		v := e.viewer(ctx, who)
		q.Limit = limit
		for rec, err := range tl.TimelineRuns(ctx, q, func(k tasks.Kind) bool {
			return v.may(k) && !e.hiddenBackground(who, k, q.Kinds)
		}) {
			if errors.Is(err, tasks.ErrRunMalformed) {
				e.ins.undecodable("run")
				continue // hidden (5T.5)
			}
			if err != nil {
				return nil, err
			}
			out = append(out, e.viewAs(v, rec))
		}
		return out, nil
	}
	for v, err := range e.Runs(ctx, tasks.RunQuery{Kinds: q.Kinds, States: q.States, Limit: 1000}) {
		if err != nil {
			return nil, err
		}
		if !v.Finished.IsZero() && (!q.From.IsZero() && v.Finished.Before(q.From) || !q.To.IsZero() && !v.Finished.Before(q.To)) {
			continue
		}
		out = append(out, v)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

// Log implements tasks.Client.Log (5T.3.10): the run's View rule, and each line
// redacted by RedactRunView's rule (tasks.RedactLogAppended) for the caller's
// checker, so no caller of the client, not only GET /runs/{id}/log, can read a
// line's user-identifying text without core:users.view.
//
// A caller with no resolved identity (who == nil: a kernel-internal call, or an
// executor built without a Principal) sees the lines as stored, the same way
// mayView treats it. That is the one place this differs from RedactLogAppended,
// which blanks for a nil checker because a stream subscriber with no checker is
// an unwired entry; here nil means in-process, which is trusted.
func (e *executor) Log(ctx context.Context, id tasks.RunID, q tasks.PageQuery) iter.Seq2[tasks.LogLine, error] {
	return func(yield func(tasks.LogLine, error) bool) {
		if _, err := e.Get(ctx, id); err != nil {
			yield(tasks.LogLine{}, err)
			return
		}
		_, who := e.caller(ctx)
		q.Page = tasks.PageLog
		for p, err := range e.runs.Pages(ctx, id, q) {
			line := p.Log
			if err == nil && who != nil {
				r := tasks.RedactLogAppended(who, tasks.NewLogAppended(id, line))
				line = tasks.LogLine{At: r.At, Level: r.Level, Message: r.Message, Fields: r.Fields}
			}
			if !yield(line, err) || err != nil {
				return
			}
		}
	}
}

// ErrKindCountsUnsupported is VisibleCounts' refusal when the executor's RunStore
// does not implement tasks.KindCounter.
var ErrKindCountsUnsupported = errors.New("executor: the run store has no per-kind census (tasks.KindCounter), so the census cannot be limited to the runs the caller may view")

// VisibleCounts returns x's run census as a caller sees it: the runs in each
// state that the caller may view, so the counts never name a run that Get,
// Runs and Timeline hide (a View-gated kind's runs, a kind with no usable
// snapshot). It is a func because tasks.Client has no counts method and is not
// widened for one: the kernel hands it to taskhttp.Deps.Counts, as it hands
// Schedules(x) to the scheduler. For an x this package did not build the func
// refuses (closed).
//
// Visibility is decided once per kind, from the store's per-kind census, never
// once per run: a table of any size costs one pass over two keys-only indexes
// and one permission check for each kind that has a run.
func VisibleCounts(x tasks.Executor) func(ctx context.Context) (map[tasks.RunState]int64, error) {
	e, ok := x.(*executor)
	if !ok {
		return func(context.Context) (map[tasks.RunState]int64, error) {
			return nil, errors.New("executor: VisibleCounts of an executor this package did not build")
		}
	}
	return e.visibleCounts
}

func (e *executor) visibleCounts(ctx context.Context) (map[tasks.RunState]int64, error) {
	_, who := e.caller(ctx)
	kc, ok := e.runs.(tasks.KindCounter)
	if !ok {
		// Fail closed: without a per-kind census the only answer is the raw
		// total, which counts runs the caller may not view.
		return nil, ErrKindCountsUnsupported
	}
	byKind, err := kc.CountsByKind(ctx)
	if err != nil {
		return nil, err
	}
	v := e.viewer(ctx, who)
	out := map[tasks.RunState]int64{}
	for kind, byState := range byKind {
		if !v.may(kind) || e.hiddenBackground(who, kind, nil) {
			continue
		}
		for st, n := range byState {
			out[st] += n
		}
	}
	return out, nil
}

// PauseState implements tasks.Client.PauseState.
func (e *executor) PauseState(ctx context.Context) (tasks.Pause, bool, error) {
	return e.opts.Stores.Pause.Get(ctx)
}

// Pause implements tasks.Client.Pause (core:tasks.manage).
func (e *executor) Pause(ctx context.Context, reason string) error {
	actor, who := e.caller(ctx)
	if who != nil && !who.Has(scopeTasksManage) {
		return fmt.Errorf("%w: pause", tasks.ErrNotPermitted)
	}
	return e.PauseAs(reason, actor)
}

// Unpause implements tasks.Client.Unpause (core:tasks.manage).
func (e *executor) Unpause(ctx context.Context) error {
	actor, who := e.caller(ctx)
	if who != nil && !who.Has(scopeTasksManage) {
		return fmt.Errorf("%w: unpause", tasks.ErrNotPermitted)
	}
	return e.UnpauseAs(actor)
}

// PauseAs stages the pause marker inside WriteRuns, then closes the
// in-process gate: dispatch stops and items park before their clock.
func (e *executor) PauseAs(reason string, by tasks.Actor) error {
	p := &tasks.Pause{Reason: reason, By: by, At: e.now()}
	if err := e.write(context.Background(), func(ctx context.Context, b *storage.Batch) error {
		return e.opts.Stores.Pause.Set(ctx, b, p)
	}); err != nil {
		return err
	}
	e.setPaused(true)
	return nil
}

// UnpauseAs clears the marker and opens the gate.
func (e *executor) UnpauseAs(by tasks.Actor) error {
	if err := e.write(context.Background(), func(ctx context.Context, b *storage.Batch) error {
		return e.opts.Stores.Pause.Set(ctx, b, nil)
	}); err != nil {
		return err
	}
	e.setPaused(false)
	e.log.Info("task executor unpaused", "by", by.UserID+by.System)
	e.wakeDispatcher()
	return nil
}

// Cancel implements tasks.Client.Cancel: the kind's Perms.Manage AND its
// Perms.Cancel (omitted: Perms.Start), through mayControl. Neither the run's
// own actor nor core:tasks.manage alone is enough (owner ruling 2026-11-22).
func (e *executor) Cancel(ctx context.Context, id tasks.RunID) error {
	actor, who := e.caller(ctx)
	if who != nil {
		rec, err := e.runs.Get(ctx, id)
		if err != nil {
			return err
		}
		if !e.moduleMayAct(who, rec, actor) || !e.mayCancel(rec, who) {
			return fmt.Errorf("%w: cancel %s", tasks.ErrNotPermitted, id)
		}
	}
	return e.cancel(ctx, id, actor, who)
}

// mayControl is the one gate of cancel, discard, decide and approve for a
// caller with a checker (owner ruling 2026-11-22): the kind's Perms.Manage AND
// the operation's own requirement req, which each operation resolves for itself
// (cancelRequirement, decideRequirement, or Perms.Approve alone for approve).
// It fails closed on a kind with no definition, on a zero Manage (registration
// refuses one, so this is the second line) and on a zero req. The four
// operations share it so that none can drift from the others.
func mayControl(who rbac.Checker, d *def, req rbac.Requirement) bool {
	if d == nil || d.c.Perms.Manage.IsZero() || req.IsZero() {
		return false
	}
	return who.Satisfies(d.c.Perms.Manage) && who.Satisfies(req)
}

// cancelRequirement is the operation requirement of cancel and discard:
// Perms.Cancel, omitted Perms.Start.
func cancelRequirement(p tasks.Permissions) rbac.Requirement {
	if p.Cancel.IsZero() {
		return p.Start
	}
	return p.Cancel
}

// decideRequirement is the operation requirement of decide: Perms.Approve,
// omitted Perms.Start. Approve has no Start fallback.
func decideRequirement(p tasks.Permissions) rbac.Requirement {
	if p.Approve.IsZero() {
		return p.Start
	}
	return p.Approve
}

// mayCancelKind is mayControl for cancel and discard of a run of kind: the
// kind's Perms.Manage AND its Perms.Cancel (omitted: Perms.Start). A kind with no
// definition here (its module is disabled) is out. It is the whole rule now that
// the kind-independent arms (the run's own actor, core:tasks.manage alone) are
// retired (owner ruling 2026-11-22), so reachOf's per-kind verdict and a direct
// cancel cannot disagree about who is admitted.
//
// A Background kind (tasks.Common.Background, the outbox relay) also needs
// core:system.manage: it is core plumbing, hidden from the job lists, and only
// an admin troubleshooting it may stop it through the API (owner, 2026-12-16).
// Its own schedule starts a new run within a minute of a cancel, so that cancel
// is also the restart. The kernel's own CancelAs (who nil) never reaches this
// rule.
func (e *executor) mayCancelKind(kind tasks.Kind, who rbac.Checker) bool {
	d := e.defs[kind]
	if d == nil {
		return false
	}
	if d.c.Background && !who.Satisfies(rbac.Need(scopeSystemManage)) {
		return false
	}
	return mayControl(who, d, cancelRequirement(d.c.Perms))
}

// mayCancel is mayCancelKind for cancel and discard of rec.
func (e *executor) mayCancel(rec tasks.RunRecord, who rbac.Checker) bool {
	return e.mayCancelKind(rec.Kind, who)
}

// CancelAs cancels a run (5T.3.6). A run that is not executing in this
// process ends canceled at once; an executing one goes stopping{cancel},
// its context is canceled with tasks.ErrCanceled and its supervisor
// abandons it after the contract's grace. A run stopping for a quiesce or a
// shutdown (a stop that would resume it later) is turned into a cancel; one
// already stopping for a cancel, the watchdog or its timeout is answered
// nil; a terminal one is not found (HEAD's repeat-cancel rule,
// cancel_persisted_test.go). A held run is refused (ErrHeld).
func (e *executor) CancelAs(ctx context.Context, id tasks.RunID, by tasks.Actor) error {
	return e.cancel(ctx, id, by, nil)
}

// cancel is CancelAs and Cancel's body. who is the caller's checker, nil for a
// kernel-internal CancelAs: it decides which descendants the cancel may take
// down with the run (cancelDescendants). The permission to cancel the named run
// itself was checked by the caller of cancel.
func (e *executor) cancel(ctx context.Context, id tasks.RunID, by tasks.Actor, who rbac.Checker) error {
	rec, err := e.runs.Get(ctx, id)
	if err != nil {
		return err
	}
	if e.held(rec.Kind) {
		return fmt.Errorf("%w: %s", ErrHeld, id)
	}
	return e.stop(ctx, id, by, e.reachOf(rec, who), reasonCancel, tasks.ErrCanceled)
}

// reachOf is the verdict a cancel records on the run it cancels, and the limit of
// that cancel's own cascade: which kinds of descendant its caller may cancel, by
// the rule a direct cancel of such a run applies (mayCancelKind: the kind's
// Perms.Manage AND its Perms.Cancel). A kernel-internal cancel (who nil) is
// limited by no checker and records All. Otherwise the per-kind rule is evaluated
// once per registered kind; there is no kind-independent arm that gives All to a
// caller with a checker (the run's own actor and core:tasks.manage alone were
// retired by the owner ruling of 2026-11-22, F5-18 M1). A kind of a disabled
// module has no definition to read its Perms from, so a caller never covers it
// (fail closed): the dispatch guard and the boot pass leave such a child alone
// when the module comes back.
//
// The verdict is stored with the cancel, not recomputed later, because the
// dispatch guard and the boot pass have no caller to ask. A live repeat of the
// cancel does not inherit it: its cascade is the stored verdict narrowed by the
// repeat caller's own (narrowReach).
func (e *executor) reachOf(rec tasks.RunRecord, who rbac.Checker) *tasks.CancelReach {
	r := &tasks.CancelReach{Actor: rec.Actor}
	if who == nil {
		r.All = true
		return r
	}
	for k := range e.defs {
		if e.mayCancelKind(k, who) {
			r.Kinds = append(r.Kinds, k)
		}
	}
	slices.Sort(r.Kinds)
	return r
}

// stop is cancel's core, shared with the watchdog (reason watchdog) and the
// dispatch guard. reach is the verdict of the caller of this stop: stopOne stores
// it on the run when the stop is the run's first cancel, and it narrows a repeat
// cancel's cascade (below). A cancel also reaches the run's descendants
// (cancelDescendants, F5-18 C6): a run that is canceled takes the runs it enqueued
// with it, as HEAD's cancel stopped the work the run had started. It does so after
// the run's own stop, never before: a parent whose child is canceled first could
// see the child's canceled outcome from rc.Await and enqueue the next one before
// its own context ends.
//
// Only a cancel cascades, and only a cancel stores a verdict (the watchdog and the
// timeout pass none), so the stored verdict is the record that a run was stopped
// by a cancel: a cancel call that finds the run already stopping for the watchdog
// or its timeout answers nil and ends nothing beneath it, as the watchdog's own
// stop would not.
//
// The cascade is limited to the stored verdict narrowed by this caller's (narrowReach),
// never to the stored verdict alone: a repeat of the cancel (a second request while
// the first is still stopping the run, or one that finishes a cascade that failed)
// may end only what both the original canceler and this caller could cancel. It
// must not lend the first caller's authority to the second.
//
// The cascade runs on a context detached from the caller's (WithoutCancel): the
// run's own stop has committed by then, so a caller that gave up (a request that
// was abandoned) must not leave the children running with nothing left to stop
// them. A cascade that still fails (a store error) is reported, and a repeat
// cancel finishes it: of a run still stopping (stopOne answers nil) and of one a
// cancel already ended (stopOne answers "not found", which is still the answer
// when the cascade has nothing to report, HEAD's repeat-cancel rule). A run that
// ended any other way (the watchdog, its timeout) is not cascaded from.
func (e *executor) stop(ctx context.Context, id tasks.RunID, by tasks.Actor, reach *tasks.CancelReach, reason string, cause error) error {
	err := e.stopOne(ctx, id, by, reach, reason, cause)
	if reason != reasonCancel {
		return err
	}
	if err != nil && !errors.Is(err, tasks.ErrRunNotFound) {
		return err
	}
	ctx = context.WithoutCancel(ctx) // the stop committed: a caller that gave up must not lose the cascade
	rec, gerr := e.runs.Get(ctx, id)
	if gerr != nil {
		if err != nil {
			return err // the run is gone: HEAD's answer
		}
		return gerr
	}
	if rec.CancelReach == nil {
		return err // never stopped by a cancel (the watchdog, a timeout), or a record from before the verdict: nothing to cascade
	}
	if err != nil && !canceledByCancel(rec) {
		return err
	}
	if cerr := e.cancelDescendants(ctx, id, by, narrowReach(rec.CancelReach, reach), rec.CancelReach); cerr != nil {
		return cerr
	}
	return err
}

// narrowReach is the verdict both a and b give: the kinds in both, for the actor
// they share. All narrows to the other; a missing verdict, or two for different
// actors, gives none (fail closed).
func narrowReach(a, b *tasks.CancelReach) *tasks.CancelReach {
	switch {
	case a == nil || b == nil || a.Actor != b.Actor:
		return nil
	case a.All:
		return b
	case b.All:
		return a
	}
	out := &tasks.CancelReach{Actor: a.Actor}
	for _, k := range a.Kinds {
		if _, ok := slices.BinarySearch(b.Kinds, k); ok {
			out.Kinds = append(out.Kinds, k)
		}
	}
	return out
}

// stopOne is stop for one run: the in-process attempt is looked up inside the
// move, from the same fresh read the CAS is staged against, so a run that goes
// live between Cancel's call and its write is still stopped (attemptFor).
func (e *executor) stopOne(ctx context.Context, id tasks.RunID, by tasks.Actor, reach *tasks.CancelReach, reason string, cause error) error {
	actor := &by
	if by == (tasks.Actor{}) {
		actor = nil
	}
	var target *attempt // the attempt the committed move put in stopping
	_, err := e.move(ctx, id, func(cur tasks.RunRecord) (tasks.RunRecord, tasks.RunEvent, error) {
		target = nil
		if cur.State.Terminal() {
			return cur, tasks.RunEvent{}, fmt.Errorf("%w: %s is %s", tasks.ErrRunNotFound, id, cur.State)
		}
		next := cur
		if reach != nil {
			next.CancelReach = reach
		}
		ev := tasks.RunEvent{Event: "cancel", Reason: reason, Actor: actor}
		if cur.State == tasks.StateStopping && reason == reasonCancel && e.noAttempt(cur.ID) {
			// A stopping row nothing in this process is executing (its attempt
			// ended and its own end was refused, or the row was left so): no
			// attempt will ever finish it, so a cancel ends it here. Answering
			// errAlreadyStopping would leave the row stopping until the next boot.
			next.State, next.Reason, next.Finished = tasks.StateCanceled, reasonCancel, e.now()
			next.Error = e.heldText(cur.ID)
			return next, ev, nil
		}
		if cur.State == tasks.StateStopping {
			// A cancel is final: it overrides a stop that would resume the
			// run later. Any other stop already ends the run.
			if reason != reasonCancel || (cur.Reason != reasonQuiesce && cur.Reason != reasonShutdown) {
				return cur, tasks.RunEvent{}, errAlreadyStopping
			}
			target = e.attemptFor(cur)
			next.Reason = reasonCancel
			return next, ev, nil
		}
		if target = e.attemptFor(cur); target != nil {
			next.State, next.Reason = tasks.StateStopping, reason
			return next, ev, nil
		}
		next.State, next.Reason, next.Finished = tasks.StateCanceled, reason, e.now()
		next.Error = e.heldText(cur.ID) // a held end's text, so the cancel keeps what the run could not store
		return next, ev, nil
	}, nil)
	if errors.Is(err, errAlreadyStopping) {
		return nil
	}
	if err == nil {
		reportActed(ctx)
	}
	if err != nil || target == nil {
		return err
	}
	e.mu.Lock()
	if target.stopping == "" || reason == reasonCancel {
		target.stopping = reason // a cancel replaces a quiesce or shutdown already under way
	}
	if target.stopCause == nil {
		target.stopCause = cause
	}
	live := target.live
	e.mu.Unlock()
	if live {
		target.cancel(cause)
	} // else startAttempt applies stopCause as the attempt goes live, and the body never starts
	return nil
}

// attemptFor is the in-process attempt executing cur, read at each staging
// of a stop: a live attempt of cur's attempt and fence, or a claim whose
// queued->running commit is cur but whose attempt has not started yet (the
// dispatcher claims only queued runs, so a registered, not-yet-live attempt
// of a running record made that commit). nil for a zombie, a claim still in
// flight (cur is queued: the stop's CAS and the claim's both want queued, so
// one of them loses) and a run not executing in this process.
func (e *executor) attemptFor(cur tasks.RunRecord) *attempt {
	if cur.State != tasks.StateRunning && cur.State != tasks.StateStopping {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	a := e.running[cur.ID]
	switch {
	case a == nil || a.zombie || a.exited:
		return nil
	case a.live:
		if a.n == cur.Attempt && a.fence == cur.FenceEpoch {
			return a
		}
		return nil
	case cur.State == tasks.StateRunning:
		return a
	}
	return nil
}

// noAttempt reports that no attempt of id is registered in this process, not
// even a zombie (an abandoned attempt stays registered until its goroutine
// returns, and its row is its own abandon's to end).
func (e *executor) noAttempt(id tasks.RunID) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.running[id] == nil
}

var errAlreadyStopping = errors.New("executor: run is already stopping")

// Decide implements tasks.Client.Decide: the kind's Perms.Manage AND its
// Perms.Approve if set, else Perms.Start, through mayControl (the
// verified-method half is the HTTP route's, F2-05). As
// with Approve, a call with no caller identity (no Principal, or a context
// it resolves to no one) is refused: a decision is always a person's.
// Kernel-internal callers that carry the actor themselves use DecideAs.
func (e *executor) Decide(ctx context.Context, id tasks.RunID, d tasks.Decision) error {
	rec, err := e.runs.Get(ctx, id)
	if err != nil {
		return err
	}
	if e.held(rec.Kind) {
		return fmt.Errorf("%w: %s", ErrHeld, id)
	}
	def := e.defs[rec.Kind]
	if def == nil {
		return fmt.Errorf("%w: %s", ErrUnknownKind, rec.Kind)
	}
	actor, who := e.caller(ctx)
	if who == nil {
		return fmt.Errorf("%w: decide %s: no caller identity", tasks.ErrNotPermitted, id)
	}
	if !e.moduleMayAct(who, rec, actor) || !mayControl(who, def, decideRequirement(def.c.Perms)) {
		return fmt.Errorf("%w: decide %s", tasks.ErrNotPermitted, id)
	}
	return e.DecideAs(ctx, id, d, actor)
}

// A decision continues the original starter's authority; the decider grants
// nothing. The run goes back to queued (or ends) with the Actor, Origin, Grants
// and checked lists it was started with, and the decider's own part is the check
// Decide makes above, against the kind's Approve else Start at decision time (a
// principal who held it when the run paused and has lost it since is refused).
// The restored case, a run carried through a restore, is not this rule's and is
// left to the restore sweep (todo.d RESTORE-SWEEP-CHECKED-LISTS).
//
// DecideAs answers a run awaiting a decision (ResumeAsk): Resume re-queues
// it to continue from its checkpoint (a full attempt), Finish re-queues it
// to run only its Finish (Batch) or AfterApply (Fixer) over the stored
// ledger without resuming (finishOnly, finish.go), Drop ends it
// interrupted_dropped.
//
// Finish is refused with ErrNotFinishable, before any write, for a kind
// that is neither a Batch nor a Fixer (HEAD's CanFinishWithoutResuming,
// registry/finish.go:34-44, which has no "succeed now" for a plain task
// either: its "finish" would be a full run, Retry under another name).
func (e *executor) DecideAs(ctx context.Context, id tasks.RunID, d tasks.Decision, by tasks.Actor) error {
	rec, err := e.runs.Get(ctx, id)
	if err != nil {
		return err
	}
	if e.held(rec.Kind) {
		return fmt.Errorf("%w: %s", ErrHeld, id)
	}
	if d == tasks.DecideFinish {
		def := e.defs[rec.Kind]
		switch {
		case def == nil:
			return fmt.Errorf("%w: %s", ErrUnknownKind, rec.Kind)
		case def.batch == nil && def.fixer == nil:
			return fmt.Errorf("%w: %s is a %s run of %s", ErrNotFinishable, id, def.shape, rec.Kind)
		}
	}
	actor := by
	_, err = e.move(ctx, id, func(cur tasks.RunRecord) (tasks.RunRecord, tasks.RunEvent, error) {
		if cur.State != tasks.StateAwaitingDecision {
			return cur, tasks.RunEvent{}, fmt.Errorf("%w: %s is %s", ErrNotAwaitingDecision, id, cur.State)
		}
		next := cur
		ev := tasks.RunEvent{Event: "decide", Actor: &actor}
		switch d {
		case tasks.DecideResume:
			// An explicit resume is a full attempt: it clears a finish-only
			// marker (HEAD: every entry into queued but decide_finish and
			// wait_cleared does, pebble_store_ops_v3.go:1080-1085).
			next.State, next.Reason, next.FinishOnly = tasks.StateQueued, "", false
			ev.Reason = "resume"
		case tasks.DecideFinish:
			// Back to queued under the same run ID with the marker set: the
			// next attempt is dispatched like any other (fresh lease and
			// fence) and runs only Finish (attempt.runFinishOnly).
			next.State, next.Reason, next.FinishOnly = tasks.StateQueued, "", true
			ev.Reason = "finish"
		case tasks.DecideDrop:
			next.State, next.Reason, next.Finished = tasks.StateInterruptedDropped, "decided_drop", e.now()
			ev.Reason = "drop"
		default:
			return cur, tasks.RunEvent{}, fmt.Errorf("executor: unknown decision %d", d)
		}
		return next, ev, nil
	}, nil)
	return err
}

// Approve answers a Fixer plan (5T.3.7). A plan is decided once: the
// decision is a move on the plan run (an approve or reject event), so two
// answers to one plan serialise on the plan's record and the second is
// refused (tasks.ErrPlanDecided, or tasks.ErrPlanRejected for a rejected plan). An
// approval starts the Live apply run of the same kind with the plan's
// params, PlanRef set and an approval record naming the plan and the
// approved row IDs, in the same batch as the decision. The apply run is
// always a new run: it never folds into a queued run (stageStart), so it
// shares no state with Start and takes no startMu. Rows must belong to the
// plan, which must be a succeeded Preview run within MaxPlanAge.
//
// Approve and reject fail closed: they need a caller identity (a
// Principal that resolves, with a checker) holding the kind's Perms.Manage
// AND its Perms.Approve (mayControl), which definition validation requires
// whenever Approval is set. A call with no
// identity is refused, never treated as kernel-internal. The apply run is
// a start, so the approver also needs Perms.Start (permitStart).
func (e *executor) Approve(ctx context.Context, id tasks.RunID, req tasks.ApproveRequest) error {
	_, err := e.approve(ctx, id, req)
	return err
}

// approve is Approve, returning the apply run an approval started (zero for
// a rejection).
func (e *executor) approve(ctx context.Context, id tasks.RunID, req tasks.ApproveRequest) (tasks.RunRef, error) {
	plan, err := e.runs.Get(ctx, id)
	if err != nil {
		return tasks.RunRef{}, err
	}
	if e.held(plan.Kind) {
		return tasks.RunRef{}, fmt.Errorf("%w: %s", ErrHeld, id)
	}
	d := e.defs[plan.Kind]
	if d == nil || d.c.Approval == nil {
		return tasks.RunRef{}, fmt.Errorf("%w: %s's kind takes no approval", tasks.ErrPlanInvalid, id)
	}
	actor, who := e.caller(ctx)
	if who == nil {
		return tasks.RunRef{}, fmt.Errorf("%w: approve %s: no caller identity", tasks.ErrNotPermitted, id)
	}
	if !mayControl(who, d, d.c.Perms.Approve) {
		return tasks.RunRef{}, fmt.Errorf("%w: approve %s", tasks.ErrNotPermitted, id)
	}
	if err := e.checkPlan(ctx, d, id); err != nil {
		return tasks.RunRef{}, err
	}
	var by *tasks.Actor
	if actor != (tasks.Actor{}) {
		by = &actor
	}
	decide := func(event string) editFunc {
		return func(cur tasks.RunRecord) (tasks.RunRecord, tasks.RunEvent, error) {
			if err := e.undecided(ctx, cur.ID); err != nil {
				return cur, tasks.RunEvent{}, err
			}
			return cur, tasks.RunEvent{Event: event, Reason: req.Reason, Actor: by}, nil
		}
	}
	if req.Reject {
		_, err := e.move(ctx, id, decide(eventReject), nil)
		return tasks.RunRef{}, err
	}
	if after, ok := strings.CutPrefix(plan.Origin, recordedRoute); ok {
		// Defence in depth (design task-start-app-corequirement 6.4): P7 makes
		// RouteStarts and Approval exclusive, so no route-started plan should
		// exist. One that does (a seeded or stale row) is never applied on the
		// planner's grants, the arm's Req, or Start plus the floor.
		return tasks.RunRef{}, fmt.Errorf("%w: approve %s: the plan was started through route arm %q, and a route-started plan is never applied", tasks.ErrNotPermitted, id, after)
	}
	inPlan, err := e.planRows(ctx, id)
	if err != nil {
		return tasks.RunRef{}, err
	}
	rows := slices.Clone(req.Rows)
	slices.Sort(rows)
	rows = slices.Compact(rows)
	for _, r := range rows {
		if _, ok := inPlan[r]; !ok {
			return tasks.RunRef{}, fmt.Errorf("%w: %s", tasks.ErrRowNotInPlan, r)
		}
	}
	start := tasks.StartRequest{Mode: tasks.ModeRequestLive, Params: plan.Params, PlanRef: id, Actor: actor, Trigger: tasks.TriggerManual, Window: req.Window}
	prep, err := e.prepare(ctx, plan.Kind, start, starter{who: who}, modeApprove)
	if err != nil {
		return tasks.RunRef{}, err
	}
	raw, err := json.Marshal(approvalRecord{Plan: id, Rows: rows})
	if err != nil {
		return tasks.RunRef{}, err
	}
	env, err := json.Marshal(ckptEnvelope{A: 1, V: raw})
	if err != nil {
		return tasks.RunRef{}, err
	}
	var applied tasks.RunRef
	_, err = e.move(ctx, id, decide(eventApprove), func(ctx context.Context, b *storage.Batch, _ tasks.RunRecord) error {
		ref, err := e.stageStart(ctx, b, prep)
		if err != nil {
			return err
		}
		if ref.Existing {
			return fmt.Errorf("executor: approve of %s reached existing run %s; an apply run is always new", id, ref.ID)
		}
		applied = ref
		return e.runs.SaveCheckpoint(ctx, b, ref.ID, ckptApproved, env)
	})
	if err != nil {
		return tasks.RunRef{}, err
	}
	e.wakeDispatcher()
	return applied, nil
}

// approvalRecord is an apply run's core.approved value: the plan it
// approves and the approved row IDs. The apply run applies the rows only
// while Plan is its own PlanRef.
type approvalRecord struct {
	Plan tasks.RunID `json:"plan"`
	Rows []string    `json:"rows"`
}

// Discard implements tasks.Client.Discard: Cancel's permission rule (Manage
// AND Cancel, mayCancel); a run
// that is not terminal, or whose goroutine still lives here, is ErrRunActive.
func (e *executor) Discard(ctx context.Context, id tasks.RunID) error {
	rec, err := e.runs.Get(ctx, id)
	if err != nil {
		return err
	}
	if e.held(rec.Kind) {
		return fmt.Errorf("%w: %s", ErrHeld, id)
	}
	if actor, who := e.caller(ctx); who != nil && (!e.moduleMayAct(who, rec, actor) || !e.mayCancel(rec, who)) {
		return fmt.Errorf("%w: discard %s", tasks.ErrNotPermitted, id)
	}
	e.mu.Lock()
	_, live := e.running[id]
	e.mu.Unlock()
	if live {
		return fmt.Errorf("%w: %s is held by a live worker", tasks.ErrRunActive, id)
	}
	return e.write(ctx, func(ctx context.Context, b *storage.Batch) error {
		return e.runs.Delete(ctx, b, id)
	})
}

// Checkpoints applies the same view and from-zero rules as Checkpoint.
func (e *executor) Checkpoints(ctx context.Context, id tasks.RunID, prefix string) iter.Seq2[[]byte, error] {
	return func(yield func([]byte, error) bool) {
		if _, err := e.Get(ctx, id); err != nil {
			yield(nil, err)
			return
		}
		if err := tasks.ValidateCheckpointName(prefix); err != nil || strings.HasPrefix("core.", prefix) {
			yield(nil, tasks.ErrReservedCheckpoint)
			return
		}
		scanner, ok := e.runs.(interface {
			ScanCheckpoints(context.Context, tasks.RunID, string) iter.Seq2[[]byte, error]
		})
		if !ok {
			yield(nil, fmt.Errorf("executor: checkpoint scans unavailable"))
			return
		}
		marker, found, err := e.runs.Checkpoint(ctx, id, ckptZero)
		if err != nil {
			yield(nil, err)
			return
		}
		var zeroFrom int
		if found {
			if err := json.Unmarshal(unwrapData(marker), &zeroFrom); err != nil {
				yield(nil, err)
				return
			}
		}
		for raw, err := range scanner.ScanCheckpoints(ctx, id, prefix) {
			if err != nil {
				yield(nil, err)
				return
			}
			data, attempt, _ := unwrapCkpt(raw)
			if attempt >= zeroFrom && !yield(data, nil) {
				return
			}
		}
	}
}

// RowsBySubject implements tasks.SubjectRows: the store's index with the
// view rule of Get, a hidden run's rows skipped.
func (e *executor) RowsBySubject(ctx context.Context, q tasks.SubjectRowQuery) iter.Seq2[tasks.RunRow, error] {
	idx, ok := e.runs.(tasks.SubjectIndex)
	if !ok {
		return func(yield func(tasks.RunRow, error) bool) { yield(tasks.RunRow{}, tasks.ErrSubjectIndexIncomplete) }
	}
	return idx.RowsBySubject(ctx, q, func(rec tasks.RunRecord) (bool, error) {
		_, err := e.Get(ctx, rec.ID)
		if errors.Is(err, tasks.ErrRunNotFound) {
			return false, nil
		}
		return err == nil, err
	})
}
