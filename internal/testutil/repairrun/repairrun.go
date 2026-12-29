// file: internal/testutil/repairrun/repairrun.go
// guid: 0bcf3261-694f-4334-8fd9-35822f99909b

// Package repairrun drives a repairs fixer through its native task kind in a
// test: Plan runs the kind's Candidates and Evaluate, Apply its Load, Evaluate,
// Apply and AfterApply, in the order core's executor calls them. The approval,
// the queueing, the run store and the restore points are core's own and not
// here.
package repairrun

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/tasks/taskstest"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

// Deps is what a run needs besides the fixer.
type Deps struct {
	Guard  repairs.GuardReader
	Tags   repairs.GuardTagReader
	Series repairs.SeriesNamer
	// Writer is the apply's write path.
	Writer *repairs.Writer
	// Concurrency is the number of rows an apply works on at once; 0 is the
	// kind's own.
	Concurrency int
	// OpID is the apply run's id.
	OpID string
	// ActorUserID is the user the apply runs for.
	ActorUserID string
	// BindStores puts the fixer's stores on the context; nil leaves the fixer
	// on its plugin's own.
	BindStores func(context.Context) context.Context
	// StandDown answers the apply's scan stand-down; nil grants it.
	StandDown func(tasks.Key) (tasks.Hold, error)
	// Beat is asked before every write of the apply; false stops the run
	// there, as a cancel, a timeout or a shutdown does: that write and every
	// later one is refused with tasks.ErrFenced. nil never stops it.
	Beat func() bool
	// Enqueue starts the run's child runs (its follow-up); nil refuses them.
	Enqueue func(tasks.Kind, any) (tasks.RunRef, error)
	// Log is the run's logger, where a fixer's Reporter.Log goes; nil drops it.
	Log *slog.Logger
	// Client answers for the other runs a fixer asks about (KindDeps.Client).
	Client func() tasks.Client

	// grants holds the owner's click of an ApplyAsOwner run.
	grants *repairs.OwnerGrants
}

// fencedCtx is a run's context that asks beat each time it is asked whether
// the run was stopped, which is what the Writer's fence does before a write.
type fencedCtx struct {
	context.Context
	stop context.CancelFunc
	beat func() bool
}

func (c fencedCtx) Err() error {
	if err := c.Context.Err(); err != nil {
		return err
	}
	if !c.beat() {
		c.stop()
	}
	return c.Context.Err()
}

type spec = tasks.FixerSpec[any, any]

func kind(f repairs.Fixer, d Deps, rows repairs.PlannedRows) (*spec, tasks.Kind, func(json.RawMessage) (any, error), error) {
	bind := d.BindStores
	if bind == nil {
		bind = func(ctx context.Context) context.Context { return ctx }
	}
	def := repairs.Kinds([]repairs.Fixer{f}, repairs.KindDeps{
		Guard: d.Guard, Tags: d.Tags, Series: d.Series, PlanRows: rows, Client: d.Client, BindStores: bind, Concurrency: d.Concurrency,
		NewWriter: func(context.Context, tasks.RunID, repairs.Fixer) (*repairs.Writer, error) { return d.Writer, nil },
		Scopes: func(a auth.Permission) ([]rbac.Permission, bool) {
			return []rbac.Permission{rbac.Permission("test:" + string(a))}, true
		},
		StandDownKey: "books.library.scan",
		OwnerGrants:  d.grants,
	})[0]
	r, ok := def.(interface {
		ExecutorRunners() (func(json.RawMessage) (any, error), *tasks.TaskSpec[any, json.RawMessage], *tasks.BatchSpec[any, any, json.RawMessage], *spec)
	})
	if !ok {
		return nil, "", nil, fmt.Errorf("repairrun: %T has no ExecutorRunners", def)
	}
	decode, _, _, fs := r.ExecutorRunners()
	return fs, def.Kind(), decode, nil
}

// Plan is a Preview run of f's kind over params.
func Plan(ctx context.Context, f repairs.Fixer, params json.RawMessage, d Deps) (*repairs.PlanResult, error) {
	fs, kd, decode, err := kind(f, d, nil)
	if err != nil {
		return nil, err
	}
	p, err := decode(params)
	if err != nil {
		return nil, err
	}
	rc := tasks.NewRC(&run{FakeRun: taskstest.NewFakeRun(ctx, kd), id: "plan-run", mode: tasks.ModePreview, log: d.Log})
	src, err := fs.Candidates(rc, p)
	if err != nil {
		return nil, err
	}
	var (
		mu     sync.Mutex
		stored []tasks.Row
	)
	res, err := tasks.RunItems(rc, fs.Parallelism, src.Items, func(ic *tasks.ItemRC, c any) error {
		row, err := fs.Evaluate(ic, p, c)
		if err != nil {
			return err
		}
		row.ID = repairs.NativePlanRowPrefix + row.ID
		mu.Lock()
		defer mu.Unlock()
		stored = append(stored, row)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if res.Failed > 0 {
		return nil, fmt.Errorf("repairrun: %d rows not planned", res.Failed)
	}
	return repairs.PlanFromRows(f.ID(), params, time.Now(), stored)
}

// Apply is a Live run of f's kind over the rows ids of plan, which it knows as
// planID. The result says per row what the run decided, with the reason the
// executor only logs; an id the plan holds back is not_applicable, as core's
// approval never hands it to the run.
func Apply(ctx context.Context, f repairs.Fixer, plan *repairs.PlanResult, planID string, ids []string, d Deps) (*repairs.ApplyResult, error) {
	res := &repairs.ApplyResult{FixerID: f.ID(), PlanOpID: planID, Requested: len(ids), ByOutcome: map[string]int{}, Rows: []repairs.RowResult{}}
	chosen := plan.Select(ids)
	rows := &plannedRows{plan: planID, rows: map[string]tasks.Row{}}
	var (
		mu      sync.Mutex
		applied []string
		todo    []string
	)
	record := func(r repairs.RowResult) {
		mu.Lock()
		defer mu.Unlock()
		res.Rows = append(res.Rows, r)
		res.ByOutcome[r.Outcome]++
		switch r.Outcome {
		case repairs.OutcomeApplied:
			res.Applied++
			applied = append(applied, r.RowID)
		case repairs.OutcomeChangedSincePlan:
			res.ChangedSincePlan++
		case repairs.OutcomePartial:
			res.Partial++
		case repairs.OutcomeFailed:
			res.Failed++
		case repairs.OutcomeRetryLater:
			res.RetryLater++
		}
	}
	for _, r := range chosen.Rows {
		if !r.Applicable() && (d.grants == nil || !r.OwnerApplicable) {
			record(repairs.RowResult{RowID: r.RowID, Outcome: repairs.OutcomeNotApplicable, Skipped: r.Skipped})
			continue
		}
		row, err := repairs.PlanRowOf(r)
		if err != nil {
			return res, err
		}
		row.Subjects = nil // as the kind stores them
		rows.rows[r.RowID] = row
		todo = append(todo, r.RowID)
	}
	for _, id := range ids {
		if _, ok := rows.rows[id]; !ok && !slices.ContainsFunc(res.Rows, func(r repairs.RowResult) bool { return r.RowID == id }) {
			res.NotInPlan = append(res.NotInPlan, id)
		}
	}
	slices.Sort(todo)

	fs, kd, decode, err := kind(f, d, rows)
	if err != nil {
		return res, err
	}
	p, err := decode(plan.Params)
	if err != nil {
		return res, err
	}
	runCtx, end := context.WithCancel(ctx)
	defer end()
	host := &run{FakeRun: taskstest.NewFakeRun(runCtx, kd), id: tasks.RunID(d.OpID), mode: tasks.ModeLive, actor: d.ActorUserID, standDown: d.StandDown, enqueue: d.Enqueue, log: d.Log}
	items := tasks.NewRC(host)
	// The kind builds the run's Writer from the RC its Load gets, so only that
	// one is fenced: the item loop asks its own context whether it was stopped,
	// and those questions are not beats.
	rc := items
	if d.Beat != nil {
		own := *host
		own.FakeRun = taskstest.NewFakeRun(fencedCtx{Context: runCtx, stop: end, beat: d.Beat}, kd)
		rc = tasks.NewRC(&own)
	}
	_, runErr := tasks.RunItems(items, fs.Parallelism, todo, func(ic *tasks.ItemRC, id string) error {
		out := repairs.RowResult{RowID: id}
		c, ok, err := fs.Load(rc, p, id)
		if err == nil && !ok {
			err = errors.New("gone")
		}
		var row tasks.Row
		if err == nil {
			row, err = fs.Evaluate(ic, p, c)
		}
		switch {
		case err != nil:
			out.Outcome, out.Error = outcomeOf(runCtx, err), err.Error()
		case row.Fingerprint() != rows.rows[id].Fingerprint():
			out = refusal(id, row)
		default:
			if err = fs.Apply(ic, writer{}, p, row); err != nil {
				out.Outcome, out.Error = outcomeOf(runCtx, err), err.Error()
			} else {
				out.Outcome = repairs.OutcomeApplied
			}
		}
		record(out)
		return err
	}, tasks.ItemsOptions[string]{OnError: tasks.Collect})
	for _, id := range todo {
		if !slices.ContainsFunc(res.Rows, func(r repairs.RowResult) bool { return r.RowID == id }) {
			record(repairs.RowResult{RowID: id, Outcome: repairs.OutcomeCanceledSkip})
		}
	}
	slices.SortFunc(res.Rows, func(a, b repairs.RowResult) int { return strings.Compare(a.RowID, b.RowID) })
	if w := d.Writer; w != nil {
		defer func() {
			res.BookWrites, res.HistoryRows, res.HistoryFailed, res.JournalRows = w.Writes(), w.HistoryRows(), w.HistoryFailed(), w.Journaled()
		}()
	}
	if err := runCtx.Err(); err != nil {
		return res, err
	}
	// A failed row fails that row only (tasks.Collect), as in the executor.
	if runErr != nil && res.Failed+res.Partial+res.RetryLater+res.ChangedSincePlan+res.ByOutcome[repairs.OutcomeCanceledSkip] == 0 {
		return res, runErr
	}
	slices.Sort(applied)
	return res, fs.AfterApply(rc, applied)
}

// outcomeOf names what a row's error means.
func outcomeOf(ctx context.Context, err error) string {
	switch {
	case ctx.Err() != nil, errors.Is(err, tasks.ErrFenced):
		return repairs.OutcomeCanceledSkip
	case errors.Is(err, repairs.ErrPartiallyApplied):
		return repairs.OutcomePartial
	case errors.Is(err, repairs.ErrRetryLater):
		return repairs.OutcomeRetryLater
	case errors.Is(err, tasks.ErrChangedSincePlan):
		return repairs.OutcomeChangedSincePlan
	}
	return repairs.OutcomeFailed
}

// refusal reads why a re-evaluated row was not applied: the outcome a refused
// row carries, or the fresh row's own hold.
func refusal(id string, row tasks.Row) repairs.RowResult {
	out := repairs.RowResult{RowID: id, Outcome: repairs.OutcomeChangedSincePlan}
	if why, ok := row.Inputs["refused"]; ok {
		out.Outcome, out.Error, _ = strings.Cut(why, ": ")
		out.Skipped, _, _ = strings.Cut(out.Error, ": ")
		return out
	}
	var fresh repairs.Row
	if json.Unmarshal(row.State, &fresh) == nil {
		out.Skipped, out.Error = fresh.Skipped, fresh.SkipReason
		if out.Error == "" {
			out.Error = fresh.Reason
		}
	}
	return out
}

type plannedRows struct {
	plan string
	rows map[string]tasks.Row
}

func (p *plannedRows) PlanOf(context.Context, tasks.RunID) (string, error) { return p.plan, nil }
func (p *plannedRows) PlannedRow(_ context.Context, _ tasks.RunID, id string) (json.RawMessage, bool, error) {
	r, ok := p.rows[id]
	return r.State, ok, nil
}

type run struct {
	*taskstest.FakeRun
	id        tasks.RunID
	mode      tasks.Mode
	actor     string
	standDown func(tasks.Key) (tasks.Hold, error)
	enqueue   func(tasks.Kind, any) (tasks.RunRef, error)
	log       *slog.Logger
}

func (r *run) Log() *slog.Logger {
	if r.log != nil {
		return r.log
	}
	return r.FakeRun.Log()
}

func (r *run) RunID() tasks.RunID { return r.id }
func (r *run) Mode() tasks.Mode   { return r.mode }
func (r *run) Actor() tasks.Actor { return tasks.Actor{UserID: r.actor} }
func (r *run) Enqueue(k tasks.Kind, params any, opts ...tasks.StartOption) (tasks.RunRef, error) {
	if r.enqueue != nil {
		return r.enqueue(k, params)
	}
	return r.FakeRun.Enqueue(k, params, opts...)
}
func (r *run) StandDown(k tasks.Key) (tasks.Hold, error) {
	if r.standDown != nil {
		return r.standDown(k)
	}
	return hold{}, nil
}

// quiet is a fixer's reporter with nobody listening.
type quiet struct{}

func (quiet) UpdateProgress(int, int, string) error      { return nil }
func (quiet) SetCurrentItem(string)                      {}
func (quiet) Log(slog.Level, string, ...slog.Attr) error { return nil }

type hold struct{}

func (hold) Release()     {}
func (hold) Renew() error { return nil }

// writer is the run's gate with nothing to refuse.
type writer struct{ tasks.Writer }

func (writer) Do(ctx context.Context, _ tasks.Write, fn func(context.Context) ([]tasks.Change, error)) error {
	_, err := fn(ctx)
	return err
}

// ownerEmail is the configured owner_email of an ApplyAsOwner run.
const ownerEmail = "owner@example.test"

// ApplyAsOwner is one Live run per row of ids, each under the owner's own click
// on that row by d.ActorUserID, as POST /repairs/:fixer/owner-apply starts it.
// A row the plan does not mark owner-applicable starts no run there and is
// OutcomeOwnerRefused here.
func ApplyAsOwner(ctx context.Context, f repairs.Fixer, plan *repairs.PlanResult, planID string, ids []string, d Deps) (*repairs.ApplyResult, error) {
	res := &repairs.ApplyResult{FixerID: f.ID(), PlanOpID: planID, Requested: len(ids), ByOutcome: map[string]int{}, Rows: []repairs.RowResult{}}
	for _, row := range plan.Select(ids).Rows {
		if row.Applicable() || !row.OwnerApplicable {
			res.Rows = append(res.Rows, repairs.RowResult{RowID: row.RowID, Outcome: repairs.OutcomeOwnerRefused, Skipped: row.Skipped})
			res.ByOutcome[repairs.OutcomeOwnerRefused]++
			continue
		}
		d.grants = repairs.NewOwnerGrants(func() string { return ownerEmail })
		grant, err := d.grants.Issue(repairs.OwnerGrant{UserID: d.ActorUserID, OwnerEmail: ownerEmail, FixerID: f.ID(), PlanRun: planID, RowID: row.RowID})
		if err != nil {
			return res, err
		}
		grant.Bind(tasks.RunID(d.OpID))
		one, err := Apply(ctx, f, plan, planID, []string{row.RowID}, d)
		for _, r := range one.Rows {
			r.OwnerUserID = d.ActorUserID
			res.Rows = append(res.Rows, r)
			res.ByOutcome[r.Outcome]++
		}
		res.Applied += one.Applied
		if err != nil {
			return res, err
		}
	}
	return res, nil
}

// AttachDetail puts the in-memory Row.Detail of f's own rows on res's. A run
// stores its rows without it, so a test that looks at one asks for it here.
func AttachDetail(ctx context.Context, f repairs.Fixer, res *repairs.PlanResult) error {
	rows, err := f.Plan(ctx, res.Params, quiet{})
	if err != nil {
		return err
	}
	detail := make(map[string]any, len(rows))
	for _, r := range rows {
		detail[r.RowID] = r.Detail
	}
	for i := range res.Rows {
		res.Rows[i].Detail = detail[res.Rows[i].RowID]
	}
	return nil
}
