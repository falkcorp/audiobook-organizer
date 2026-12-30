// file: internal/repairs/kinds.go
// guid: 0f3a6c1e-2b7d-4d58-9a41-6c8e5b2d7f13

package repairs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/books/taskmanage"
	"github.com/falkcorp/mediacore/backup"
	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
)

// This file is the native-shell half of the repairs framework (05-tasks
// §5T.8.2): every Fixer becomes a tasks.Fixer definition of kind
// books.repairs.<fixer-id>, run by the executor's fixer runner.
//
// What the executor owns, and this file therefore does not do: the plan rows (stored as tasks.Row), the approval, the per-run
// applied marks, the checkpoint of an interrupted apply, the worker pool and
// the exclusive refs of the rows. What stays in this file is what only the
// fixers know: how a row is planned, re-evaluated and written, and the
// framework guards that withhold a row.
//
// The mapping of a repairs.Row to a tasks.Row is PlanRowOf, and it is the one
// mapping: the plan stage stores it, the apply stage re-derives it from a fresh
// Replan and compares fingerprints, and F5-16's import of HEAD's stored plan
// rows calls the same function, so an imported row fingerprints exactly as the
// row a native plan would have stored.

// KindPrefix is the kind of every converted fixer up to its id: the kind of the
// fixer "duplicate-copies" is "books.repairs.duplicate-copies".
const KindPrefix = "books.repairs."

// ApplyConcurrencyKey is the ConcurrencyKey of every converted kind's apply
// (Live) runs: one apply of any repairs kind at a time, HEAD's rule that two
// repairs.apply operations never run at once.
const ApplyConcurrencyKey tasks.Key = "books.repairs.apply"

// PlanConcurrencyKey is the key every converted kind's plan (Preview) runs
// hold instead (tasks.Effects.PreviewReads): a plan writes nothing (the
// Fixer contract, measured per fixer by TestFixerPlans_WriteNothing in
// internal/plugins/maintenance), so it claims no write set and no longer
// queues behind an apply, nor holds one up; an apply re-evaluates every row
// it applies and refuses one that changed since its plan. Plans still run one
// at a time among themselves, as HEAD kept them on a key of their own.
const PlanConcurrencyKey tasks.Key = "books.repairs.plan"

// PlannedRows reads the rows of the plan an apply run was started against.
// The executor's Load callback is handed the run and a row id only, not the
// planned row, and a fixer's Replan needs the row as it was planned (its State,
// its fingerprint), so the shell asks for it here. The kernel owns the
// implementation (F5-18): a run's plan_ref names the plan run whose rows
// these are.
type PlannedRows interface {
	// PlanOf is the id of the plan run the apply run applies.
	PlanOf(ctx context.Context, applyRun tasks.RunID) (plan string, err error)
	// PlannedRow is the stored State of one planned row of that plan, as
	// PlanRowOf stored it (HEAD's stored row bytes, byte for byte); found is
	// false when the plan holds no such row.
	PlannedRow(ctx context.Context, applyRun tasks.RunID, rowID string) (state json.RawMessage, found bool, err error)
}

// KindDeps is what the definitions need from the app besides the fixers.
type KindDeps struct {
	RestorePoints     backup.RestorePoints
	RestoreThresholds func() taskkit.Thresholds
	// Guard, Tags and Series are the framework guards' readers (PlanDeps).
	// Without a Guard a plan or an apply fails: a row the guard cannot see is
	// not applicable.
	Guard  GuardReader
	Tags   GuardTagReader
	Series SeriesNamer
	// NewWriter builds the run's repairs.Writer, the only write path handed to
	// a fixer. It is called once per apply run, on the first row, with the run
	// the writes belong to.
	NewWriter func(ctx context.Context, run tasks.RunID, f Fixer) (*Writer, error)
	// PlanRows reads the planned rows of an apply run's plan (PlannedRows).
	PlanRows PlannedRows
	// Client reads another apply run's view, for Writer.ProvenanceOf. Without it
	// that call reports the run as not found.
	Client func() tasks.Client
	// BindStores puts the fixer stores (WithStores) on a context. The fixers
	// read their stores from the context, never from what they captured
	// (conversion rule 3), so this is what hands them the shell's. Required:
	// without it a plan and an apply are refused, because a fixer that finds no
	// stores on its context reads the legacy plugin's own, which the native
	// shell must never do. (The fallback is for the v2 repairs operations,
	// which do not go through this file.)
	BindStores func(ctx context.Context) context.Context
	// Scopes resolves a HEAD permission atom to the native scopes it needs
	// (books' atom table, which repairs cannot import). An atom it does not
	// know leaves the kind without a Start requirement, which the constructor
	// reports: a kind whose gate cannot be resolved is not registrable.
	Scopes func(atom auth.Permission) ([]rbac.Permission, bool)
	// StandDownKey is the concurrency key the library scan runs under. An
	// apply holds a stand-down of it for its writes. Required for a live apply of any fixer that
	// writes library rows (every fixer but a NoScanStandDown one): empty, such
	// an apply is refused, never run without the stand-down.
	StandDownKey tasks.Key
	// OwnerGrants holds the owner's own clicks (owner_grant.go). Nil applies no
	// owner row.
	OwnerGrants *OwnerGrants
	// Concurrency is the apply and guard worker count; 0 means
	// defaultApplyConcurrency.
	Concurrency int
}

// Kinds returns one tasks.Fixer definition per fixer, kind KindPrefix+ID.
func Kinds(fixers []Fixer, deps KindDeps) []tasks.Definition {
	out := make([]tasks.Definition, 0, len(fixers))
	for _, f := range fixers {
		out = append(out, newKind(f, deps).definition())
	}
	return out
}

// Kinds returns the registry's fixers as definitions, in the lane's order.
func (r *Registry) Kinds(deps KindDeps) []tasks.Definition { return Kinds(r.List(), deps) }

// repairKind is one fixer's native definition and the per-run state its
// callbacks share.
type repairKind struct {
	f    Fixer
	deps KindDeps
	conc int
	// runs holds the state of every apply run that has loaded a row, by run
	// id: its writer, its scope, the rows evaluated and waiting for their
	// Apply. An entry lives until its run's context ends.
	runs sync.Map // tasks.RunID -> *runSlot
}

// defaultApplyConcurrency is how many rows an apply works on at once: the
// fixers are I/O-bound (point reads and ffprobe header reads).
const defaultApplyConcurrency = 4

func newKind(f Fixer, deps KindDeps) *repairKind {
	conc := deps.Concurrency
	if conc <= 0 {
		conc = defaultApplyConcurrency
	}
	return &repairKind{f: f, deps: deps, conc: conc}
}

// candidate is the C of the fixer definition. In a plan it is a row the fixer
// planned and no guard has seen; in an apply it is the row as it was planned
// (read from the stored plan by Load), tied to its run. The executor passes the
// same type to Evaluate at plan and at apply and says nothing of which it is,
// so the candidate says.
type candidate struct {
	row Row
	run *runState // nil in a plan
}

// definition builds the tasks.Fixer for the kind.
func (k *repairKind) definition() tasks.Definition {
	f := k.f
	return tasks.Fixer(tasks.Kind(KindPrefix+f.ID()), tasks.FixerSpec[json.RawMessage, candidate]{
		Common:     k.common(),
		Candidates: k.candidates,
		Load:       k.load,
		Evaluate:   k.evaluate,
		Apply:      k.apply,
		AfterApply: k.afterApply,
		BeginApply: func(rc *tasks.RC) (string, func(int, int, int, bool) any) {
			if SkipsScanStandDown(f) {
				return "", nil
			}
			point := taskkit.RunPoint(rc, k.deps.RestorePoints, nil)
			return point.Name, func(applied, skipped, failed int, stopped bool) any {
				o := taskkit.Outcome{Attempted: applied + skipped + failed, Failed: failed, Written: applied}
				if stopped {
					o.Err = errors.New("apply stopped")
				}
				if offer := point.Finish(k.deps.RestoreThresholds, o); offer != nil {
					rc.Progress().Summary(offer.Reason + ". Restore available")
					return offer
				}
				return nil
			}
		},
		Parallelism: tasks.Fixed(k.conc, "I/O-bound: point reads and ffprobe header reads"),
		// Guards stay empty on purpose: the executor drops a planned row a
		// Guard refuses, where HEAD's plan keeps it, listed and skipped. The
		// framework guards run inside Evaluate instead, and hold the row.
		//
		// Dynamic book locks serialize rows that overlap, including books
		// discovered after planning. No partition key is needed.
	})
}

func (k *repairKind) common() tasks.Common {
	f := k.f
	c := tasks.Common{
		Title:          f.Title(),
		Help:           f.Description(),
		Effects:        fixerEffects(f).PreviewReads(),
		Resume:         tasks.ResumeContinue,
		Timeout:        6 * time.Hour,
		Priority:       tasks.PriorityNormal,
		ConcurrencyKey: ApplyConcurrencyKey,
		PreviewKey:     PlanConcurrencyKey,
		Approval:       &tasks.Approval{PlanRequired: true},
	}
	if aa, ok := f.(AfterApplier); ok {
		c.Enqueues = aa.FollowUpKinds()
	}
	// A kind whose fixer atoms or whose route gate do not resolve is left with
	// no Perms, which Problems reports as a missing Start: it fails closed
	// rather than registering with the default viewer rule.
	if req, view := k.requirement(), k.viewRequirement(); !req.IsZero() && !view.IsZero() {
		c.Perms = tasks.Permissions{Start: req, Approve: req, View: view, Manage: taskmanage.Requirement()}
	}
	return c
}

// fixerEffects is f's kind's write set. The single Write the apply makes per
// row (see apply) is a "books" write.
//
// Per item, for every fixer: the row's books, and every row keyed by one of
// them. A fixer writes a book through Writer.Modify, which is the store's
// ModifyBook: the book row, the stale stamp on the book's candidate row when
// the write changes its search identity (metadata_cache) and the
// identification rows it stages (indexes), all in one batch
// (internal/maintenance/resources, THE RULE). Every such write is of a book the
// row's item holds (lockedReplan, and the Writer's tracker check refuses any
// other), and a book's lock covers its rows of both (internal/booklock), so all
// three are PerItem.
//
// Kind-wide: what the fixer says it writes beyond those (Fixer.Writes): the
// rows of the Writer methods it calls, which the run's Writer holds it to
// (ErrUndeclaredWrite), and what it writes through its own stores. Each fixer
// declares only what it touches, so a run of it waits only for the runs that
// write the same resources.
func fixerEffects(f Fixer) tasks.Effects {
	perItem := make([]entity.Ref, 0, len(perItemResources))
	for _, r := range perItemResources {
		perItem = append(perItem, tasks.Res("books", string(r)))
	}
	writes := slices.Clone(perItem)
	for _, r := range f.Writes() {
		ref := tasks.Res("books", string(r))
		if !slices.Contains(writes, ref) {
			writes = append(writes, ref)
		}
	}
	return tasks.Writes(writes...).PerItem(perItem...)
}

// RouteGate is the permission HEAD's Repairs run-read routes demand before the
// fixer check runs (opsv3's GET /api/v3/ops/runs and its siblings are
// pAtom("library.view"), legacy_manifest.go). It is one constant for both
// places a Repairs run's read rule is written: the live definition's
// Perms.View here and the stamp books records for the kind's imported runs
// (books' fixerView), so the two cannot name different gates.
const RouteGate = auth.PermLibraryView

// requirement is RequiredPermissions(f) as one AllOf over the native scopes
// of every atom. A zero Requirement when an atom does not resolve.
func (k *repairKind) requirement() rbac.Requirement {
	return k.requirementOf(RequiredPermissions(k.f))
}

// viewRequirement is the rule a run of this kind is READ under: HEAD passed
// two checks to read a Repairs run, the route's gate (RouteGate) and then the
// fixer's own check (opaccess), and core's run-read routes have a floor of
// "signed in" only, so the route half is part of the kind's rule or a holder
// of the fixer's atoms without library.view reads every fixer's runs. A live
// definition decides before any stored snapshot (the executor's decide), so
// this is the rule that applies once the kind is registered. The gate comes
// first and AllOf drops duplicates, which is the order and the set books'
// fixerView stamps. Start and Approve stay the fixer's check.
func (k *repairKind) viewRequirement() rbac.Requirement {
	return k.requirementOf(append([]auth.Permission{RouteGate}, RequiredPermissions(k.f)...))
}

// requirementOf is atoms as one AllOf over their native scopes: the zero
// Requirement when Scopes is unset or an atom does not resolve.
func (k *repairKind) requirementOf(atoms []auth.Permission) rbac.Requirement {
	if k.deps.Scopes == nil {
		return rbac.Requirement{}
	}
	var scopes []rbac.Permission
	for _, atom := range atoms {
		s, ok := k.deps.Scopes(atom)
		if !ok || len(s) == 0 {
			return rbac.Requirement{}
		}
		scopes = append(scopes, s...)
	}
	return rbac.AllOf(scopes...)
}

// bind puts the fixer stores on ctx. Every entry that reaches a fixer checks
// requireBind first (candidates, load), so BindStores is set here; a nil one
// would hand the fixer a context with no stores and let it fall back to the
// legacy plugin's own.
func (k *repairKind) bind(ctx context.Context) context.Context {
	if k.deps.BindStores == nil {
		return ctx
	}
	return k.deps.BindStores(ctx)
}

// requireBind refuses a plan or an apply when the shell has no stores to hand
// the fixers (KindDeps.BindStores).
func (k *repairKind) requireBind(what string) error {
	if k.deps.BindStores == nil {
		return fmt.Errorf("repairs: %s %s: no fixer stores to bind; refusing to run on the plugin's own", what, k.f.ID())
	}
	return nil
}

// --- plan ---

// candidates is the plan: the fixer's own Plan over the whole library, the
// row checks (checkPlanRows), and the rows as the items the executor evaluates
// (each through the framework guards, in evaluate) on its worker pool.
func (k *repairKind) candidates(rc *tasks.RC, params json.RawMessage) (tasks.Source[candidate], error) {
	f := k.f
	if k.deps.Guard == nil {
		return tasks.Source[candidate]{}, fmt.Errorf("repairs: plan %s: no guard reader", f.ID())
	}
	if err := k.requireBind("plan"); err != nil {
		return tasks.Source[candidate]{}, err
	}
	rows, err := f.Plan(k.bind(rc.Context()), params, newRCReporter(rc))
	if err != nil {
		return tasks.Source[candidate]{}, fmt.Errorf("repairs: plan %s: %w", f.ID(), err)
	}
	rows, err = checkPlanRows(f, rows)
	if err != nil {
		return tasks.Source[candidate]{}, err
	}
	slices.SortFunc(rows, func(a, b Row) int { return strings.Compare(a.RowID, b.RowID) })
	items := make([]candidate, len(rows))
	for i := range rows {
		items[i] = candidate{row: rows[i]}
	}
	return tasks.Source[candidate]{
		Items: items,
		Key:   func(c candidate) string { return c.row.RowID },
		Order: tasks.Snapshot,
		Total: tasks.Known(int64(len(items))),
	}, nil
}

// --- apply ---

// load is the apply's read of one row: the row as the plan stored it. A row
// the plan does not hold is gone (the executor skips it).
func (k *repairKind) load(rc *tasks.RC, params json.RawMessage, rowID string) (c candidate, found bool, err error) {
	defer func() {
		if err != nil {
			// Not logged per row: runState logs a refused run once.
			saveRowOutcome(rc, RowResult{RowID: rowID, Outcome: outcomeOfError(err), Error: err.Error()})
		}
	}()
	if k.deps.PlanRows == nil {
		return candidate{}, false, fmt.Errorf("repairs: apply %s: no plan row reader", k.f.ID())
	}
	if err := k.requireBind("apply"); err != nil {
		return candidate{}, false, err
	}
	ctx := rc.Context()
	state, found, err := k.deps.PlanRows.PlannedRow(ctx, rc.RunID(), rowID)
	if err != nil {
		return candidate{}, false, fmt.Errorf("repairs: apply %s: read planned row %q: %w", k.f.ID(), rowID, err)
	}
	if !found {
		return candidate{}, false, nil
	}
	planned, err := decodePlannedRow(rowID, state)
	if err != nil {
		return candidate{}, false, err
	}
	rs, err := k.runState(rc)
	if err != nil {
		return candidate{}, false, err
	}
	return candidate{row: planned, run: rs}, true, nil
}

// decodePlannedRow reads a stored row. It is HEAD's decodeRow: the stored
// State of a native plan row and the bytes HEAD stored are the same JSON.
func decodePlannedRow(id string, state json.RawMessage) (Row, error) {
	return decodeRow(id, state)
}

// evaluate is the one callback the executor runs at plan and at apply.
//
// Plan: the fixer's row goes through the framework guards and is stored
// as PlanRowOf(row).
//
// Apply: the row is re-evaluated from scratch: guards on the planned row, the
// fixer's Replan, then the checks on what it returned. The executor compares the fingerprint of what
// is returned with the planned row's and applies only on equal; every refusal
// here therefore returns a row whose fingerprint cannot equal the planned one
// (refusedRow), so the executor skips it as changed since the plan and never
// reaches Apply. A row that passes is kept for apply, which needs its Detail.
func (k *repairKind) evaluate(ic *tasks.ItemRC, params json.RawMessage, c candidate) (tasks.Row, error) {
	if c.run == nil {
		return k.evaluatePlan(ic, c.row)
	}
	return k.evaluateApply(ic, params, c)
}

func (k *repairKind) evaluatePlan(ic *tasks.ItemRC, row Row) (tasks.Row, error) {
	if k.deps.Guard == nil {
		return tasks.Row{}, fmt.Errorf("repairs: plan %s: no guard reader", k.f.ID())
	}
	// One resolver per row here, not per run: the executor's items share no
	// state a plan could hang one on. The per-folder memo is an optimisation,
	// not a guard.
	guardPlanRow(k.f, k.deps.Guard, k.deps.Tags, k.deps.Series, NewPathResolver(), &row)
	if err := settlePlanRow(&row); err != nil {
		return tasks.Row{}, fmt.Errorf("repairs: plan %s: row %q: %w", k.f.ID(), row.RowID, err)
	}
	mapped, err := PlanRowOf(row)
	// Subjects become fixed ExclusiveRefs in the executor. A nested Hold
	// could never expand beyond them. Keep BookIDs in State and acquire
	// all refs dynamically in lockedReplan instead.
	mapped.Subjects = nil
	return mapped, err
}

func (k *repairKind) evaluateApply(ic *tasks.ItemRC, params json.RawMessage, c candidate) (row tasks.Row, err error) {
	f, rs, planned := k.f, c.run, c.row
	returned := false
	defer rs.settleError(ic, planned.RowID, &returned, &err)
	row, err = k.evaluateApplyRow(ic, params, f, rs, planned)
	returned = true
	return row, err
}

func (k *repairKind) evaluateApplyRow(ic *tasks.ItemRC, params json.RawMessage, f Fixer, rs *runState, planned Row) (tasks.Row, error) {
	// The run state's scope and stand-down are held while this row is in
	// flight (see runState.enter): a run that was stopped finishes the row it
	// is inside before they end.
	leave, ok := rs.enter()
	if !ok {
		return tasks.Row{}, fmt.Errorf("repairs: apply %s: row %q: the run has ended", f.ID(), planned.RowID)
	}
	defer leave()
	owner := rs.ownerRow(planned.RowID)
	ctx := rs.bindRow(ic.Context(), planned.RowID)
	refuseAs := func(r RowResult) (tasks.Row, error) {
		r.RowID = planned.RowID
		rs.settle(ic, r)
		why := r.Error
		if r.Skipped != "" {
			why = r.Skipped + ": " + why
		}
		return refusedRow(planned, r.Outcome, why)
	}
	refuse := func(outcome, why string) (tasks.Row, error) {
		return refuseAs(RowResult{Outcome: outcome, Error: why})
	}
	if k.deps.Guard == nil {
		return tasks.Row{}, fmt.Errorf("repairs: apply %s: no guard reader", f.ID())
	}
	if IsPlanOnly(f) {
		return refuse("not_applicable", ErrPlanOnly.Error())
	}
	deps := replanDeps{guard: k.deps.Guard, tags: k.deps.Tags, series: k.deps.Series, paths: rs.paths}
	fresh, release, stop := lockedReplan(ctx, &rs.tracker, f, params, planned, deps, owner, newItemReporter(ic, rs.run))
	if release == nil {
		switch stop.Outcome {
		case OutcomeGuarded, OutcomeChangedSincePlan:
			return refuseAs(stop)
		case OutcomeRetryLater:
			return tasks.Row{}, fmt.Errorf("%w: %s", ErrRetryLater, stop.Error)
		default:
			return tasks.Row{}, errors.New(stop.Error)
		}
	}
	defer func() {
		if release != nil {
			release()
		}
	}()
	// A transient hold (RetryLater) changes the fingerprint without the row
	// changing: when the row's fingerprint with the hold cleared is the
	// planned one, the row is retry_later, kept out of the marks and tried
	// again by the next run of the plan. An empty RetryFingerprint never
	// matches: fail closed, the row is changed since the plan.
	if fresh.Skipped != "" && fresh.RetryLater && fresh.RetryFingerprint != "" &&
		fresh.RetryFingerprint == planned.Fingerprint {
		held := fresh
		held.Fingerprint = planned.Fingerprint
		rs.keep(heldRow{row: held, refuse: fmt.Errorf("%w: %s", ErrRetryLater, changedWhy(fresh))})
		return k.applyRow(held, rs)
	}
	if fresh.Fingerprint != planned.Fingerprint {
		// The executor compares and skips. The reason is the fixer's
		// (changedWhy).
		rs.settle(ic, RowResult{RowID: planned.RowID, Outcome: OutcomeChangedSincePlan, Skipped: fresh.Skipped, Error: changedWhy(fresh)})
		return PlanRowOf(fresh)
	}
	switch {
	case owner && (fresh.Applicable() || !fresh.OwnerApplicable):
		return refuse(OutcomeOwnerRefused, "the row is no longer one the owner may apply")
	case !owner && planned.OwnerApplicable && rs.ownerWhy != "":
		return refuse(OutcomeOwnerRefused, rs.ownerWhy)
	case !owner && !fresh.Applicable():
		return refuseAs(RowResult{Outcome: OutcomeNotApplicable, Skipped: fresh.Skipped, Error: fresh.SkipReason})
	}
	// The books the apply may write under books/itunes/** are the ones the
	// plan showed; Inputs carry them, so a difference is a changed fingerprint
	// and was returned above. Checked here as well so it cannot depend on the
	// mapping.
	if !sameIDSet(planned.OwnerITunesDatabaseOnly, fresh.OwnerITunesDatabaseOnly) {
		return refuse(OutcomeChangedSincePlan, "the iTunes-library books the row writes differ from the plan's")
	}
	// A book the re-plan added to the row must pass the guard too.
	if extra := newIDs(planned.BookIDs, fresh.BookIDs); len(extra) > 0 {
		if kind, why, err := GuardRowBooksFor(f, k.deps.Guard, k.deps.Tags, k.deps.Series, rs.paths, fresh, extra, owner); err != nil {
			return refuseAs(RowResult{Outcome: OutcomeGuarded, Skipped: SkipGuardUnreadable, Error: err.Error()})
		} else if kind != "" {
			return refuseAs(RowResult{Outcome: OutcomeGuarded, Skipped: kind, Error: why})
		}
	}
	row, err := k.applyRow(fresh, rs)
	if err != nil {
		return tasks.Row{}, err
	}
	// Only transfer the hold if the executor will call Apply. It skips
	// mismatched fingerprints, and this kind has no executor guards.
	prior, err := PlanRowOf(planned)
	if err != nil {
		return tasks.Row{}, err
	}
	if row.Fingerprint() == prior.Fingerprint() {
		rs.keep(heldRow{row: fresh, release: release})
		release = nil
	}
	return row, nil
}

// applyRow is the tasks.Row an apply's Evaluate returns for a row it kept: the
// row's mapping, marked with its run so Apply finds the kept row.
func (k *repairKind) applyRow(r Row, rs *runState) (tasks.Row, error) {
	row, err := PlanRowOf(r)
	if err != nil {
		return tasks.Row{}, err
	}
	return withRun(row, rs.run)
}

// apply writes one row the executor found unchanged, through the run's
// repairs.Writer, as one gated write of the run's tasks.Writer. The write is
// fenced when the run is stopped. The executor routes a Preview run to the plan
// and never applies in it, so this callback runs Live only; were the Writer
// ever to answer tasks.ErrPreview, the gate records the intent and the fixer is
// not called.
func (k *repairKind) apply(ic *tasks.ItemRC, w tasks.Writer, params json.RawMessage, row tasks.Row) (err error) {
	f := k.f
	rs := k.runStateOf(row)
	if rs == nil {
		return fmt.Errorf("repairs: apply %s: row %q was not evaluated by this run; refusing to write it", f.ID(), row.ID)
	}
	returned := false
	defer rs.settleError(ic, row.ID, &returned, &err)
	err = k.applyHeld(ic, w, f, rs, row)
	returned = true
	return err
}

// applyHeld is apply for a row of a run whose state is known.
func (k *repairKind) applyHeld(ic *tasks.ItemRC, w tasks.Writer, f Fixer, rs *runState, row tasks.Row) error {
	held, ok := rs.take(row.ID)
	if !ok {
		return fmt.Errorf("repairs: apply %s: row %q has no fresh evaluation; refusing to write it", f.ID(), row.ID)
	}
	if held.release != nil {
		defer held.release()
	}
	if held.refuse != nil {
		return held.refuse
	}
	if IsPlanOnly(f) {
		return ErrPlanOnly
	}
	leave, ok := rs.enter()
	if !ok {
		return fmt.Errorf("repairs: apply %s: row %q: the run has ended; refusing to write it", f.ID(), row.ID)
	}
	defer leave()
	ctx := rs.bindRow(ic.Context(), row.ID)
	subject := tasks.ResID("books", "books", row.ID)
	if len(held.row.BookIDs) > 0 {
		subject = tasks.ResID("books", "books", held.row.BookIDs[0])
	}
	err := w.Do(ctx, tasks.Write{
		Name:     "books.repairs." + f.ID(),
		Resource: tasks.Res("books", string(bookres.Books)),
		Subject:  subject,
	}, func(ctx context.Context) ([]tasks.Change, error) {
		// The repairs.Writer journals what it writes itself (history rows,
		// the operation journal), so the changes are not also reported here.
		if rs.ownerRow(row.ID) {
			// Who applied the owner-only row, before the fixer's first write:
			// without the note nothing is written.
			if err := journalOwnerApply(rs.writer, rs.owner, held.row); err != nil {
				return nil, fmt.Errorf("owner audit note not journaled; nothing written: %w", err)
			}
		}
		return nil, f.Apply(ctx, rs.writer, held.row)
	})
	return mapApplyError(err)
}

// mapApplyError makes a fixer's Apply error say what the executor's writer
// says: a fenced write is tasks.ErrFenced and a row that changed under the
// fixer's own lock is tasks.ErrChangedSincePlan. The original error stays in
// the chain (errors.Is on the repairs sentinels still holds), so the fixer's
// account of how far the row got is not lost.
func mapApplyError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, tasks.ErrPreview), errors.Is(err, tasks.ErrFenced), errors.Is(err, tasks.ErrChangedSincePlan):
		return err
	case errors.Is(err, ErrChangedSincePlan):
		return fmt.Errorf("%w: %w", tasks.ErrChangedSincePlan, err)
	default:
		return err
	}
}

// afterApply hands an AfterApplier fixer the books of the rows the run applied,
// once, after every row settled (AfterApplier). A failure is logged and
// fails nothing: the rows are written, and the follow-up is only owed.
func (k *repairKind) afterApply(rc *tasks.RC, applied []string) error {
	f := k.f
	rs := k.runStateOfRun(rc.RunID())
	defer func() {
		if rs != nil {
			rs.release()
		}
	}()
	aa, ok := f.(AfterApplier)
	if !ok || len(applied) == 0 || rc.Mode() != tasks.ModeLive {
		return nil
	}
	if k.deps.PlanRows == nil {
		return fmt.Errorf("repairs: apply %s: no plan row reader for the follow-up", f.ID())
	}
	if err := k.requireBind("apply"); err != nil {
		return err
	}
	if rs != nil {
		// The follow-up runs inside the run's scope, so the run state stays
		// until it returns; one that has already ended is not used.
		if leave, ok := rs.enter(); ok {
			defer leave()
		} else {
			rs = nil
		}
	}
	ctx := rc.Context()
	var (
		mu   sync.Mutex
		seen = map[string]bool{}
		ids  []string
	)
	// Reading one stored row per applied row is a store read per item over
	// what can be thousands of rows: a bounded pool, not a loop.
	_, err := tasks.ForEach(ctx, tasks.Fixed(k.conc, "stored plan row point reads"), applied,
		func(ctx context.Context, id string) error {
			state, found, err := k.deps.PlanRows.PlannedRow(ctx, rc.RunID(), id)
			if err != nil {
				return err
			}
			if !found {
				return nil
			}
			row, err := decodePlannedRow(id, state)
			if err != nil {
				return err
			}
			mu.Lock()
			defer mu.Unlock()
			for _, b := range row.BookIDs {
				if !seen[b] {
					seen[b] = true
					ids = append(ids, b)
				}
			}
			return nil
		}, tasks.ItemsOptions[string]{OnError: tasks.Collect})
	if err != nil {
		rc.Log().Warn("repairs follow-up not started: the applied rows' books could not be read",
			"fixer", f.ID(), "rows", len(applied), "err", err)
		return nil
	}
	if len(ids) == 0 {
		return nil
	}
	slices.Sort(ids)
	bound := k.bind(ctx)
	if rs != nil {
		bound = rs.bind(bound)
	}
	declared := aa.FollowUpKinds()
	start := func(kind tasks.Kind, params any) (tasks.RunID, error) {
		if !slices.Contains(declared, kind) {
			return "", fmt.Errorf("repairs: %s starts %s and does not name it in FollowUpKinds", f.ID(), kind)
		}
		ref, err := rc.Enqueue(kind, params)
		return ref.ID, err
	}
	followUp, err := aa.AfterApply(bound, start, ids)
	if err != nil {
		rc.Log().Warn("repairs follow-up for applied books not started", "fixer", f.ID(), "books", len(ids), "err", err)
		return nil
	}
	if followUp != "" {
		rc.Log().Info("repairs follow-up started", "fixer", f.ID(), "books", len(ids), "follow_up", followUp)
	}
	return nil
}

// --- per-run state ---

// heldRow is a row an apply's Evaluate passed (or held back as retry_later)
// and its Apply has not taken yet.
type heldRow struct {
	release func()
	row     Row
	refuse  error // non-nil: Apply answers it and writes nothing
}

// runState is one apply run's state in one kind.
type runState struct {
	tracker booklock.Tracker
	k       *repairKind
	rc      *tasks.RC
	run     tasks.RunID
	writer  *Writer
	paths   *PathResolver
	scope   context.Context // the fixer's ApplyScoped context, or nil
	endFn   func()          // ends the fixer's scope
	slot    *runSlot        // where k.runs keeps this state
	hold    tasks.Hold      // the library-scan stand-down, or nil
	// owner is the owner's approval this run redeemed (one row), or nil;
	// ownerWhy is why a grant that was there was refused.
	owner    *OwnerGrant
	ownerWhy string
	once     sync.Once // finish

	// life guards the state's end of life: callbacks that are inside a row
	// (enter .. leave) keep it alive, and release only takes effect once the
	// last of them has left.
	life     sync.Mutex
	inflight int
	closing  bool

	mu   sync.Mutex
	rows map[string]heldRow
}

// runState returns the state of rc's run, building it on the first row: the
// writer, the fixer's ApplyScoped scope (once per run, not per row) and, for a Live run of a fixer that writes
// library rows, the scan stand-down. It ends when the run's context ends, once
// the rows still in flight have left (or, sooner, in afterApply).
//
// The slot of a run whose attempt has ended (its context is done) is not
// reused: a resumed attempt of the same run builds its own state, with its own
// writer, fence and stand-down, while the earlier attempt's state finishes
// ending behind it.
func (k *repairKind) runState(rc *tasks.RC) (*runState, error) {
	run := rc.RunID()
	ctx := rc.Context()
	var slot *runSlot
	for {
		v, loaded := k.runs.LoadOrStore(run, &runSlot{ctx: ctx})
		slot = v.(*runSlot)
		if loaded && ctx.Err() == nil && slot.ctx.Err() != nil {
			k.runs.CompareAndSwap(run, slot, &runSlot{ctx: ctx})
			continue
		}
		break
	}
	// Every worker that loads a row of the run comes here at once: the first
	// builds the state (BeginApply, the writer, the stand-down) and the others
	// wait for it, so each of those happens once per run.
	slot.once.Do(func() {
		defer slot.done.Store(true)
		slot.rs, slot.err = k.newRunState(rc)
		if slot.err != nil {
			// A refused build is kept for the attempt: every row of it answers
			// the same error without asking again (a refusal that took the
			// stand-down would otherwise knock on it once per row), and the
			// refusal is logged once, here, not once per row. The executor
			// still records one failure per row, with that error. A resumed
			// attempt has its own context, so it replaces this slot (above) and
			// builds again; the slot leaves the map when the attempt ends.
			rc.Log().Error("repairs: the apply run state was refused; every row of this attempt fails with the same error",
				"fixer", k.f.ID(), "err", slot.err)
			context.AfterFunc(ctx, func() { k.runs.CompareAndDelete(run, slot) })
			return
		}
		slot.rs.slot = slot
		context.AfterFunc(ctx, slot.rs.release)
	})
	return slot.rs, slot.err
}

// runSlot is one run attempt's place in repairKind.runs: filled once.
type runSlot struct {
	ctx  context.Context // the attempt's context
	once sync.Once
	done atomic.Bool // rs and err are set
	rs   *runState
	err  error
}

func (k *repairKind) newRunState(rc *tasks.RC) (*runState, error) {
	f := k.f
	rs := &runState{k: k, rc: rc, run: rc.RunID(), paths: NewPathResolver(), rows: map[string]heldRow{}}
	ctx := k.bind(rc.Context())
	live := rc.Mode() == tasks.ModeLive
	if live {
		if k.deps.NewWriter == nil {
			return nil, fmt.Errorf("repairs: apply %s: no writer", f.ID())
		}
		w, err := k.deps.NewWriter(ctx, rc.RunID(), f)
		if err != nil {
			return nil, fmt.Errorf("repairs: apply %s: writer: %w", f.ID(), err)
		}
		if w == nil {
			return nil, fmt.Errorf("repairs: apply %s: no writer", f.ID())
		}
		// A BookTagsOnly fixer skipped the framework guard on the promise that
		// it writes book tags only; a NoScanStandDown fixer writes no library
		// row at all. The writer enforces both.
		if AllowsBookTagsOnly(f) {
			w.restrictToTags()
		}
		// The kind declared what f's Writes lists and nothing more; the
		// writer refuses a write of anything else.
		w.declare(f.Writes())
		tick := rc.Progress().Tick
		w.setFence(runFence(rc.Context(), tick))
		w.WithLiveness(tick)
		prov := ApplyProvenance{ActorUserID: rc.Actor().UserID}
		if plan, perr := k.deps.PlanRows.PlanOf(ctx, rc.RunID()); perr != nil {
			// A label's provenance never fails a run (HEAD's rule), but a
			// record with no plan op is not silent: the failure is logged
			// (the error is the store's, it carries no row text).
			rc.Log().Warn("repairs: the plan op of the apply was not read; its records will not name it",
				"fixer", f.ID(), "err", perr)
		} else {
			prov.PlanOpID = plan
			rs.owner, rs.ownerWhy = k.deps.OwnerGrants.Redeem(ctx, OwnerRedeemer{Run: rc.RunID(), PlanRun: plan,
				FixerID: f.ID(), ActorUserID: prov.ActorUserID})
			if rs.ownerWhy != "" {
				rc.Log().Warn("repairs: the owner's approval of this apply was refused; its owner row is not applied",
					"fixer", f.ID(), "why", rs.ownerWhy)
			}
		}
		w.setProvenance(prov)
		w.runs = k.deps.Client
		if SkipsScanStandDown(f) {
			w.restrictToNothing()
		} else if k.deps.StandDownKey == "" {
			// No key means no stand-down, which is a library scan writing
			// under an apply: refused, as an unreadable guard is.
			return nil, fmt.Errorf("repairs: apply %s: no scan stand-down key; a live apply of a fixer that writes library rows does not run without one", f.ID())
		} else {
			hold, err := rc.StandDown(k.deps.StandDownKey)
			if err != nil {
				return nil, fmt.Errorf("repairs: apply %s: scan stand-down: %w", f.ID(), err)
			}
			rs.hold = hold
		}
		w.trackBooks(f.ID(), &rs.tracker)
		rs.writer = w
	}
	if sc, ok := f.(ApplyScoped); ok {
		scoped, end := sc.BeginApply(ctx, !live)
		rs.scope, rs.endFn = scoped, end
	}
	return rs, nil
}

// runStateOf finds the state of the run a row came out of evaluate for: the
// run's id rides in the State of the row evaluate returned (withRun), which is
// the row the executor hands to Apply and is stored nowhere.
func (k *repairKind) runStateOf(row tasks.Row) *runState {
	var s applyState
	if json.Unmarshal(row.State, &s) != nil || s.Run == "" {
		return nil
	}
	return k.runStateOfRun(s.Run)
}

// applyState is the State of a row evaluate returns at apply.
type applyState struct {
	Run tasks.RunID `json:"run"`
}

// withRun marks a row evaluate returns at apply with its run.
func withRun(row tasks.Row, run tasks.RunID) (tasks.Row, error) {
	b, err := json.Marshal(applyState{Run: run})
	if err != nil {
		return tasks.Row{}, err
	}
	row.State = b
	return row, nil
}

func (k *repairKind) runStateOfRun(run tasks.RunID) *runState {
	if v, ok := k.runs.Load(run); ok {
		if slot := v.(*runSlot); slot.done.Load() && slot.err == nil {
			return slot.rs
		}
	}
	return nil
}

// keep records a row evaluate passed for apply to take.
func (rs *runState) keep(h heldRow) {
	rs.mu.Lock()
	rs.rows[h.row.RowID] = h
	rs.mu.Unlock()
}

// take removes and returns the row kept for id: a row is applied at most once
// per evaluation.
func (rs *runState) take(id string) (heldRow, bool) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	h, ok := rs.rows[id]
	delete(rs.rows, id)
	return h, ok
}

// bind returns ctx with the fixer's stores and, when the fixer has one, its
// ApplyScoped scope: the scope's values, behind ctx's own.
func (rs *runState) bind(ctx context.Context) context.Context {
	ctx = rs.k.bind(ctx)
	if rs.scope == nil {
		return ctx
	}
	return scopedContext{Context: ctx, scope: rs.scope}
}

// ownerRow reports whether id is the one row the owner approved for this run.
func (rs *runState) ownerRow(id string) bool { return rs.owner != nil && rs.owner.RowID == id }

// bindRow is bind for a callback on the row id: it carries the owner's approval
// when the row has it (OwnerApplyFor).
func (rs *runState) bindRow(ctx context.Context, id string) context.Context {
	ctx = rs.bind(ctx)
	if rs.ownerRow(id) {
		ctx = WithOwnerApply(ctx, id)
	}
	return ctx
}

// enter marks a callback as inside a row of the run. It reports false once the
// run state has been asked to end, when its scope may already be gone and the
// callback must not use it. leave must be called when the callback is done.
func (rs *runState) enter() (leave func(), ok bool) {
	rs.life.Lock()
	defer rs.life.Unlock()
	if rs.closing {
		return nil, false
	}
	rs.inflight++
	return rs.leave, true
}

func (rs *runState) leave() {
	rs.life.Lock()
	rs.inflight--
	last := rs.closing && rs.inflight == 0
	rs.life.Unlock()
	if last {
		rs.finish()
	}
}

// release asks the run state to end: the fixer's scope, the stand-down and the
// kept rows go once no callback is inside a row, which is at once when none is
// and otherwise when the last one leaves (the stand-down outlives the last
// write). Safe to call more than once.
//
// TestRepairsKinds_RunEndWaitsForRowsInFlight is the test of the "otherwise":
// a row held inside Apply keeps the scope and the stand-down alive past the
// run's context, and the last leave ends them.
func (rs *runState) release() {
	rs.life.Lock()
	rs.closing = true
	idle := rs.inflight == 0
	rs.life.Unlock()
	if idle {
		rs.finish()
	}
}

// finish ends everything the run state holds, once.
func (rs *runState) finish() {
	rs.once.Do(func() {
		rs.k.runs.CompareAndDelete(rs.run, rs.slot)
		if rs.endFn != nil {
			rs.endFn()
		}
		if rs.hold != nil {
			rs.hold.Release()
		}
		rs.mu.Lock()
		for _, h := range rs.rows {
			if h.release != nil {
				h.release()
			}
		}
		rs.rows = map[string]heldRow{}
		rs.mu.Unlock()
	})
}

// scopedContext is an item's context with the values an ApplyScoped fixer's
// BeginApply put on the run's context. The item's own values win (its
// cancellation, deadline and lock holds are the item's), the scope's fill in
// what the item's context does not carry.
type scopedContext struct {
	context.Context
	scope context.Context
}

func (c scopedContext) Value(key any) any {
	if v := c.Context.Value(key); v != nil {
		return v
	}
	return c.scope.Value(key)
}

// --- the tasks.Row mapping ---

// Keys of the Inputs a row's fingerprint is made of.
const (
	inputFingerprint = "fingerprint"
	inputOwnerDBOnly = "owner_itunes_database_only"
	inputRefused     = "refused"
)

// PlanRowOf is the tasks.Row of a repairs.Row. Its State is the row's own JSON
// (what HEAD stores under a plan, byte for byte: the apply's Replan gets back
// the planned row from it), its Inputs are what the apply re-checks (the
// fixer's fingerprint, and the set of books an owner apply may write under
// books/itunes/**), and its Hold is the row's skip kind. F5-16's import of
// HEAD's stored rows must use this function.
func PlanRowOf(r Row) (tasks.Row, error) {
	// The wire format promises book_ids is an array, never null (see
	// PlanResult.normalize): the stored State says [] for a row built with none.
	if r.BookIDs == nil {
		r.BookIDs = []string{}
	}
	state, err := json.Marshal(r)
	if err != nil {
		return tasks.Row{}, fmt.Errorf("repairs: row %q does not encode: %w", r.RowID, err)
	}
	subjects := make([]entity.Ref, 0, len(r.BookIDs))
	for _, id := range r.BookIDs {
		subjects = append(subjects, tasks.ResID("books", "books", id))
	}
	owner := slices.Clone(r.OwnerITunesDatabaseOnly)
	slices.Sort(owner)
	return tasks.Row{
		ID:       r.RowID,
		Subjects: subjects,
		Title:    r.Title,
		Current:  r.Current,
		Proposed: r.Proposed,
		Reason:   r.Reason,
		Risk:     taskRisk(r.Risk),
		Class:    r.Class,
		Evidence: r.Evidence,
		Inputs: map[string]string{
			inputFingerprint: r.Fingerprint,
			inputOwnerDBOnly: strings.Join(owner, ","),
		},
		Hold:      r.Skipped,
		Retry:     r.RetryLater,
		OwnerOnly: r.OwnerApplicable,
		State:     state,
	}, nil
}

// taskRisk maps a fixer's risk word to the executor's grade. A word it does not
// know is graded medium, never low.
func taskRisk(risk string) tasks.Risk {
	if risk == RiskLow {
		return tasks.RiskLow
	}
	return tasks.RiskMedium
}

// refusedRow is the row an apply's Evaluate returns for a row it will not let
// the executor apply: planned's own mapping with an input no planned row has,
// so its fingerprint differs from the planned one for certain and the executor
// skips the row as changed since the plan (it never reaches apply).
func refusedRow(planned Row, outcome, why string) (tasks.Row, error) {
	row, err := PlanRowOf(planned)
	if err != nil {
		return tasks.Row{}, err
	}
	row.Hold = outcome
	row.Inputs[inputRefused] = outcome + ": " + why
	return row, nil
}
