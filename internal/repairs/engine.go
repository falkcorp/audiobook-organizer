// file: internal/repairs/engine.go
// guid: 9b3e7f40-2d15-4a86-9c1f-6e0a4d8b7c25

package repairs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/falkcorp/mediacore/backup"

	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metrics"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opswriter"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
)

// Op ids of the two framework operations.
const (
	PlanOpID  = "repairs.plan"
	ApplyOpID = "repairs.apply"
)

// SkipGuardUnreadable marks a row whose books could not be read for the
// guard. Fail closed: a row the guard cannot see is not applicable.
const SkipGuardUnreadable = "skipped_guard_unreadable"

// Apply outcomes of one row.
const (
	OutcomeApplied          = "applied"
	OutcomeWouldApply       = "would_apply"
	OutcomeChangedSincePlan = "changed_since_plan"
	// OutcomePartial: the fixer wrote part of the row before finding a
	// change (for the vg fixer: the winner is crowned, some demotions are
	// not). The row is NOT unchanged; re-plan it.
	OutcomePartial       = "partially_applied"
	OutcomeGuarded       = "skipped_guard"
	OutcomeNotApplicable = "not_applicable"
	OutcomeFailed        = "failed"
	OutcomeAborted       = "aborted_standdown_lost"
	// OutcomeCanceledSkip: the apply was canceled (or timed out, or was
	// stopped by the watchdog or a shutdown) before this row started, or the
	// run's fence refused one of the row's writes, so it was not (fully)
	// applied. Like OutcomeAborted it is not checkpointed and not
	// settled: a resumed apply checks the row again.
	OutcomeCanceledSkip = "canceled_skipped"
	// OutcomeRetryLater: the fixer wrote nothing because a check could not
	// be answered right now (ErrRetryLater). Not settled: a resumed apply,
	// or a new apply of the same plan, tries the row again.
	OutcomeRetryLater = "retry_later"
)

// ErrStandDownLost aborts an apply whose scan stand-down lease lapsed: the
// scanner has resumed, so further writes would race it.
var ErrStandDownLost = errors.New("repairs: scan stand-down lease lost; remaining rows not written")

// PlanDeps is what RunPlan needs besides the fixer.
type PlanDeps struct {
	Guard GuardReader
	// Tags reads each book's tags for the guard (a franchise: tag holds the
	// book). nil skips the tag check; production always sets it.
	Tags   GuardTagReader
	Series SeriesNamer
	// Concurrency of the guard pass; 0 means runtime.NumCPU().
	Concurrency int
}

// RunPlan runs f.Plan, then the framework guards over every applicable row
// (reading each row's books and files; a read failure marks the row
// SkipGuardUnreadable), sorts the rows by id and tallies them. Read-only:
// it takes no stand-down and runs during a library.scan.
func RunPlan(ctx context.Context, f Fixer, params json.RawMessage, deps PlanDeps, reporter Reporter) (*PlanResult, error) {
	// Per-fixer wall time. operation_duration_seconds{type="repairs.plan"} pools
	// every fixer under one label; this is the series that tells them apart.
	defer func(start time.Time) {
		metrics.ObserveFixerDuration(f.ID(), metrics.FixerPhasePlan, time.Since(start))
	}(time.Now())
	if deps.Guard == nil {
		return nil, fmt.Errorf("repairs: plan %s: no guard reader", f.ID())
	}
	rows, err := f.Plan(ctx, params, reporter)
	if err != nil {
		return nil, fmt.Errorf("repairs: plan %s: %w", f.ID(), err)
	}
	rows, err = checkPlanRows(f, rows)
	if err != nil {
		return nil, err
	}
	// The guard runs over every applicable row and over every owner row
	// (skipped, but one the owner may apply): a guard the fixer's own check
	// cannot see (a franchise tag) withdraws the owner's Apply rather than
	// show a button the apply would refuse.
	idx := make([]int, 0, len(rows))
	for i := range rows {
		if rows[i].Applicable() || rows[i].OwnerApplicable {
			idx = append(idx, i)
		}
	}
	conc := deps.Concurrency
	if conc <= 0 {
		conc = runtime.NumCPU()
	}
	var done atomic.Int64
	// One resolver for the run: the guard's symlink resolution is memoized
	// per folder across every row.
	paths := NewPathResolver()
	// Each worker writes only rows[i] for its own i: no two workers share a
	// row, so the slice needs no lock.
	gerr := taskkit.RunItems(ctx, reporter, idx, func(_ context.Context, i int) error {
		defer done.Add(1)
		guardPlanRow(f, deps.Guard, deps.Tags, deps.Series, paths, &rows[i])
		return nil
	}, taskkit.ItemsOptions{
		Concurrency: conc,
		ErrMode:     taskkit.ErrModeCollect,
		// Label runs inside the workers: it reads only the atomic.
		Label: func(_, total int) string { return fmt.Sprintf("Guarding rows %d/%d", done.Load(), total) },
	})
	if gerr != nil {
		return nil, fmt.Errorf("repairs: plan %s: guard pass: %w", f.ID(), gerr)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].RowID < rows[j].RowID })
	for i := range rows {
		if ferr := settlePlanRow(&rows[i]); ferr != nil {
			return nil, fmt.Errorf("repairs: plan %s: row %q: %w", f.ID(), rows[i].RowID, ferr)
		}
	}
	res := tallyPlan(f.ID(), params, time.Now().UTC(), rows)
	return res, nil
}

// tallyPlan is the summary of a plan's settled rows (RowID order): RunPlan's,
// and PlanFromRows' for a native plan run, so both count alike.
func tallyPlan(fixerID string, params json.RawMessage, plannedAt time.Time, rows []Row) *PlanResult {
	res := &PlanResult{FixerID: fixerID, Params: params, PlannedAt: plannedAt, Total: len(rows),
		SkippedByKind: map[string]int{}, Rows: rows}
	for i := range rows {
		if rows[i].Applicable() {
			res.Applicable++
		} else {
			res.SkippedByKind[rows[i].Skipped]++
			if rows[i].OwnerApplicable {
				res.OwnerApplicable++
			}
		}
		if c := rows[i].Class; c != "" {
			if res.ByClass == nil {
				res.ByClass = map[string]int{}
			}
			res.ByClass[c]++
		}
		for _, fl := range rows[i].Flags {
			if res.ByFlag == nil {
				res.ByFlag = map[string]int{}
			}
			res.ByFlag[fl]++
		}
	}
	res.normalize()
	return res
}

// checkPlanRows is RunPlan's check of the rows a fixer planned: never nil, and
// every row has an id no other row has. The native shell (kinds.go) makes the
// same check, so a plan reads the same rows in either engine.
func checkPlanRows(f Fixer, rows []Row) ([]Row, error) {
	// The wire format promises book_ids and rows are arrays, never null: a
	// fixer that returns no rows, or builds a row without BookIDs, would
	// otherwise marshal null and break the lane's iteration over them.
	if rows == nil {
		rows = []Row{}
	}
	seen := make(map[string]bool, len(rows))
	for i := range rows {
		if rows[i].RowID == "" || seen[rows[i].RowID] {
			return nil, fmt.Errorf("repairs: plan %s: empty or duplicate row id %q", f.ID(), rows[i].RowID)
		}
		seen[rows[i].RowID] = true
	}
	return rows, nil
}

// guardPlanRow is RunPlan's guard step for one row: the framework guards run
// over every book of an applicable row, and over every owner row (skipped, but
// one the owner may apply). The row is changed in place; a book the guard
// cannot read holds it (SkipGuardUnreadable, fail closed). Safe for concurrent
// use over distinct rows.
func guardPlanRow(f Fixer, g GuardReader, tags GuardTagReader, series SeriesNamer, paths *PathResolver, row *Row) {
	if !row.Applicable() && !row.OwnerApplicable {
		return
	}
	// An owner row's OwnerITunesDatabaseOnly books get the one lifted
	// check (GuardRowBooksFor); an applicable row gets none.
	kind, why, err := GuardRowBooksFor(f, g, tags, series, paths, *row, nil, true)
	if err != nil {
		kind, why = SkipGuardUnreadable, err.Error()
	}
	switch {
	case kind == "":
	case !row.Applicable():
		// An owner row: it stays skipped as the fixer said, and loses
		// the owner's Apply with the guard's reason.
		row.OwnerApplicable, row.OwnerApplyReason = false, ""
		row.SkipReason += "; not owner-applicable: " + why
		row.Holds = append(row.Holds, RowHold{Kind: kind, Why: why})
	default:
		row.Skipped, row.SkipReason = kind, why
		row.Holds = append(row.Holds, RowHold{Kind: kind, Why: why})
	}
}

// settlePlanRow is RunPlan's last step over a guarded row: a fixer marks only
// skipped rows owner-applicable, so an applicable row loses the mark, and the
// row's flags are sorted and de-duplicated.
func settlePlanRow(row *Row) error {
	if row.Applicable() {
		row.OwnerApplicable, row.OwnerApplyReason = false, ""
	}
	flags, err := normalizeFlags(row.Flags)
	if err != nil {
		return err
	}
	row.Flags = flags
	return nil
}

// normalizeFlags sorts and de-duplicates a row's flags and refuses a name the
// row index or the "flag:<name>" filter could not carry (empty, or holding a
// NUL, comma or whitespace). A nil result means no flags.
func normalizeFlags(flags []string) ([]string, error) {
	if len(flags) == 0 {
		return nil, nil
	}
	out := slices.Clone(flags)
	slices.Sort(out)
	out = slices.Compact(out)
	for _, fl := range out {
		if fl == "" || strings.ContainsFunc(fl, func(r rune) bool { return r == 0 || r == ',' || unicode.IsSpace(r) }) {
			return nil, fmt.Errorf("invalid row flag %q (want a non-empty name without NUL, comma or whitespace)", fl)
		}
	}
	return out, nil
}

// normalize makes every always-present collection of the plan non-nil, so it
// marshals as [] / {} rather than null (the generated TypeScript types them
// non-null). RunPlan calls it, and LoadPlan again for plans stored before it
// existed.
func (p *PlanResult) normalize() {
	if p.Rows == nil {
		p.Rows = []Row{}
	}
	if p.SkippedByKind == nil {
		p.SkippedByKind = map[string]int{}
	}
	for i := range p.Rows {
		if p.Rows[i].BookIDs == nil {
			p.Rows[i].BookIDs = []string{}
		}
	}
}

// OpReader reads a stored operation row.
type OpReader interface {
	GetOperationV2(id string) (*database.OperationV2Row, error)
}

// Plan-loading errors, so the HTTP layer can map them to status codes.
var (
	ErrPlanNotFound    = errors.New("repairs: plan operation not found")
	ErrNotAPlan        = errors.New("repairs: operation is not a repairs.plan run")
	ErrPlanOtherFixer  = errors.New("repairs: plan belongs to another fixer")
	ErrPlanNotComplete = errors.New("repairs: plan operation has not completed")
	// ErrUnknownFilter: Page was asked for a filter it does not know.
	ErrUnknownFilter = errors.New("repairs: unknown filter")
)

// LoadPlan reads a completed repairs.plan op's stored summary, checks that it
// belongs to fixerID and was stored in the current format, and returns the plan
// with its rows still in the store: Page reads a page of them, Select the rows
// an apply names. It never decodes more than the summary. A plan stored the
// old way (rows inside the op result) is ErrPlanLegacyFormat.
func LoadPlan(r OpReader, rs database.OpRowStore, planOpID, fixerID string) (*PlanResult, error) {
	row, err := r.GetOperationV2(planOpID)
	if errors.Is(err, database.ErrOpRecordUndecodable) {
		// The stored record itself is damaged (a torn write, a time that does
		// not parse), so the plan cannot be read: run it again, as for a
		// summary that does not decode. This answers the rerun 409 even when
		// the record was another fixer's or not a plan at all: its type and
		// fixer cannot be read from bytes that do not decode.
		return nil, fmt.Errorf("%w: plan op %s: %w", ErrPlanSummaryUnreadable, planOpID, err)
	}
	if err != nil {
		return nil, fmt.Errorf("repairs: read plan op %s: %w", planOpID, err)
	}
	if row == nil {
		return nil, fmt.Errorf("%w: %s", ErrPlanNotFound, planOpID)
	}
	if row.DefID != PlanOpID {
		return nil, fmt.Errorf("%w: %s is %s", ErrNotAPlan, planOpID, row.DefID)
	}
	if row.Status != "completed" || row.ResultData == nil {
		return nil, fmt.Errorf("%w: %s is %s", ErrPlanNotComplete, planOpID, row.Status)
	}
	var plan PlanResult
	if err := json.Unmarshal([]byte(*row.ResultData), &plan); err != nil {
		return nil, fmt.Errorf("%w: plan op %s: %w", ErrPlanSummaryUnreadable, planOpID, err)
	}
	if plan.FixerID != fixerID {
		return nil, fmt.Errorf("%w: %s was planned for %s", ErrPlanOtherFixer, planOpID, plan.FixerID)
	}
	if plan.RowStore != PlanRowStoreV2 {
		return nil, fmt.Errorf("%w: %s", ErrPlanLegacyFormat, planOpID)
	}
	if rs == nil {
		return nil, ErrNoPlanRowStore
	}
	if pruned, err := planPruned(rs, planOpID); err != nil {
		return nil, err
	} else if pruned {
		return nil, fmt.Errorf("%w: %s", ErrPlanPruned, planOpID)
	}
	plan.stored = &storedRows{rs: rs, opID: planOpID}
	plan.normalize()
	return &plan, nil
}

// Page filters.
const (
	FilterAll        = ""
	FilterApplicable = "applicable"
	FilterSkipped    = "skipped"
	// FilterSkippedKindPrefix + a skip kind ("skipped:fragment") pages only
	// the skipped rows of that kind, so each per-kind count the lane shows
	// opens the rows behind it.
	FilterSkippedKindPrefix = FilterSkipped + ":"
	// FilterOwnerApplicable pages the rows the owner may apply himself
	// (Row.OwnerApplicable).
	FilterOwnerApplicable = "owner_applicable"
	// FilterFlagPrefix + a flag ("flag:combine_undo_aware") pages the rows
	// carrying that Row.Flags entry, whatever their class or skip kind.
	FilterFlagPrefix = "flag:"
)

// Page returns rows [offset, offset+limit) of the plan's rows matching
// filter (all, applicable, skipped, or "skipped:<kind>" for the skipped rows
// of one kind) and, when class is not empty, of that Row.Class. An unknown
// filter is an error. Rows is never nil.
//
// Filtering, counting and slicing run over the rows' index entries only
// (refs); a stored plan then reads just the rows of the returned page.
func (p *PlanResult) Page(planOpID, filter, class string, offset, limit int) (*RowsPage, error) {
	return p.SortedPage(planOpID, filter, class, RowSort{}, offset, limit)
}

// SortedPage is Page with the matching rows in the order sort names, so a page
// is a slice of the whole sorted list. A zero sort is RowID order. Sorting a
// stored plan reads every matching row, not only the page's.
func (p *PlanResult) SortedPage(planOpID, filter, class string, sort RowSort, offset, limit int) (*RowsPage, error) {
	if err := sort.validate(); err != nil {
		return nil, err
	}
	inScope := func(r *rowRef) bool { return true }
	switch filter {
	case FilterAll:
	case FilterApplicable:
		inScope = func(r *rowRef) bool { return r.applicable() }
	case FilterSkipped:
		inScope = func(r *rowRef) bool { return !r.applicable() }
	case FilterOwnerApplicable:
		inScope = func(r *rowRef) bool { return r.owner && !r.applicable() }
	default:
		if flag, ok := strings.CutPrefix(filter, FilterFlagPrefix); ok {
			if flag == "" {
				return nil, fmt.Errorf("%w %q (a flag filter names the flag)", ErrUnknownFilter, filter)
			}
			inScope = func(r *rowRef) bool { return r.hasFlag(flag) }
			break
		}
		kind, ok := strings.CutPrefix(filter, FilterSkippedKindPrefix)
		if !ok || kind == "" {
			return nil, fmt.Errorf("%w %q (want applicable, skipped, owner_applicable, skipped:<kind> or flag:<flag>)", ErrUnknownFilter, filter)
		}
		inScope = func(r *rowRef) bool { return r.skipped == kind }
	}
	refs, err := p.refs()
	if err != nil {
		return nil, err
	}
	var match []int // indexes into refs
	var inFilter, kindsInClass map[string]int
	var applicableInClass *int
	if class != "" {
		kindsInClass = map[string]int{}
		applicableInClass = new(int)
	}
	for i := range refs {
		if class != "" && refs[i].class == class {
			if refs[i].applicable() {
				*applicableInClass++
			} else {
				kindsInClass[refs[i].skipped]++
			}
		}
		if !inScope(&refs[i]) {
			continue
		}
		if c := refs[i].class; c != "" {
			if inFilter == nil {
				inFilter = map[string]int{}
			}
			inFilter[c]++
		}
		if class != "" && refs[i].class != class {
			continue
		}
		match = append(match, i)
	}
	if sort.Key != "" && offset < len(match) {
		if err := p.sortMatches(refs, match, sort, isSkippedFilter(filter)); err != nil {
			return nil, err
		}
	}
	if offset < 0 {
		offset = 0
	}
	out := &RowsPage{PlanOpID: planOpID, FixerID: p.FixerID, PlannedAt: p.PlannedAt, Filter: filter,
		Class: class, Offset: offset, Limit: limit, Total: len(match), Applicable: p.Applicable,
		SkippedByKind: p.SkippedByKind, OwnerApplicable: p.OwnerApplicable, ByClass: p.ByClass, ByFlag: p.ByFlag, ByClassInFilter: inFilter,
		SkippedByKindInClass: kindsInClass, ApplicableInClass: applicableInClass, Rows: []Row{}}
	if offset < len(match) {
		end := min(offset+limit, len(match))
		page := match[offset:end]
		if p.stored == nil {
			for _, i := range page {
				out.Rows = append(out.Rows, p.Rows[i])
			}
		} else {
			ids := make([]string, len(page))
			for k, i := range page {
				ids[k] = refs[i].id
			}
			rows, err := p.stored.readRows(ids)
			if err != nil {
				return nil, err
			}
			if len(rows) != len(ids) {
				return nil, fmt.Errorf("%w: %s lacks %d of the %d rows its index lists for this page",
					ErrPlanRowsIncomplete, p.stored.opID, len(ids)-len(rows), len(ids))
			}
			out.Rows = rows
		}
	}
	return out, nil
}

// settledForResume reports whether a checkpointed outcome is final. An
// aborted, canceled-skip or retry_later row wrote nothing and is applied again
// on resume.
func settledForResume(outcome string) bool {
	return outcome != "" && outcome != OutcomeAborted && outcome != OutcomeCanceledSkip &&
		outcome != OutcomeWouldApply && outcome != OutcomeRetryLater
}

// ApplyParams are the params of repairs.apply. Only an explicit
// dry_run:false writes (owner rule 2026-09-25: an omitted mode is a preview).
type ApplyParams struct {
	FixerID  string   `json:"fixer_id"`
	PlanOpID string   `json:"plan_op_id"`
	RowIDs   []string `json:"row_ids"`
	DryRun   *bool    `json:"dry_run,omitempty"`
	DryRunC  *bool    `json:"dryRun,omitempty"`
	// Resume is the checkpoint of an interrupted run (set by the op through
	// the registry's checkpoint merge, never by a caller): the rows it had
	// already settled. A resumed run keeps those results and does not
	// re-apply them.
	Resume *ApplyCheckpoint `json:"resume,omitempty"`
	// OwnerApplyRowIDs are owner rows (Row.OwnerApplicable) the owner chose
	// to apply, and OwnerGrant the one-shot grant the Repairs handler minted
	// for them (owner.go). Neither is trusted on its own: the op takes the
	// grant from the process's grant store and refuses every owner row
	// without one (ResolveOwnerApproval).
	OwnerApplyRowIDs []string `json:"owner_apply_row_ids,omitempty"`
	OwnerGrant       string   `json:"owner_grant,omitempty"`
}

// ApplyCheckpoint is what repairs.apply checkpoints while it runs: every row
// settled so far, with its outcome. Merged back into the op's params as
// "resume" when the server restarts mid-apply (ResumeRestart).
type ApplyCheckpoint struct {
	Settled []RowResult `json:"settled"`
}

// ApplyDeps is what RunApply needs besides the fixer and the plan.
type ApplyDeps struct {
	tracker           *booklock.Tracker
	RestorePoints     backup.RestorePoints
	RestoreThresholds func() taskkit.Thresholds
	// paths is the run's guard resolver; RunApply sets it.
	paths *PathResolver

	Guard GuardReader
	// Tags: as PlanDeps.Tags.
	Tags   GuardTagReader
	Series SeriesNamer
	// StandDown may be nil only where there is no registry (tests, degraded
	// contexts); the writes then run with no interlock, as every other
	// apply op does in that case.
	StandDown StandDown
	// Writer is the only write path handed to the fixer.
	Writer *Writer
	// OpID keys the stand-down; required for a write.
	OpID string
	Wait WaitOptions
	// Concurrency of the per-partition workers; 0 means 4 (the fixers so far
	// are I/O-bound: point reads and ffprobe header reads).
	Concurrency int
	// Resumed is the checkpoint of an interrupted run of this same apply;
	// its settled rows are reported as they were and not re-applied.
	Resumed *ApplyCheckpoint
	// Checkpoint, when set, is called with every row settled so far after
	// each write-run row settles (throttled; see checkpointEvery). A dry run
	// never checkpoints.
	Checkpoint func(ApplyCheckpoint) error
	// Owner is the run's owner approval (ResolveOwnerApproval): the owner
	// rows it may apply, or why it may not. nil when none were requested.
	Owner *OwnerApproval
	// ActorUserID and ActorName are the user the apply op was enqueued for
	// (the op row's ActorUserID), "" when no user enqueued it. RunApply hands
	// them, with the plan op id, to the Writer (Writer.Provenance) so a fixer's
	// decision records say who ran the apply. They grant nothing.
	ActorUserID, ActorName string
}

// checkpointEvery / checkpointInterval throttle ApplyDeps.Checkpoint: a row
// whose settle was not yet checkpointed when the server stops is re-planned
// on resume, and a fixer's Replan recognises its own finished steps, so a
// lost checkpoint costs a re-check, not a double write. Variables so tests
// can checkpoint every row.
var (
	checkpointEvery    = 5
	checkpointInterval = 15 * time.Second
)

const defaultApplyConcurrency = 4

// RunApply applies rowIDs of plan through f.
//
// For each selected row, in order: renew the stand-down lease (hard abort
// when lost), re-run the framework guards on fresh reads, Replan the row and
// refuse it as changed_since_plan when its fingerprint differs from the
// stored plan's, renew the lease again, then hand the fresh row to f.Apply.
// While f.Apply runs, every write through deps.Writer renews the lease too
// (Writer.setLease), so a long row keeps it; a renewal that fails stops the
// row's writes there and the row is reported aborted_standdown_lost, with
// the fixer's error (which names the steps already written) in Error. A dry run (dryRun) stops before the lease and the write and
// reports would_apply; it takes no stand-down.
//
// CONCURRENCY: rows are partitioned so that rows sharing any book id land in
// the same partition (union-find over Row.BookIDs); partitions run on a
// bounded RunItems pool and each partition's rows run in order, so no two
// workers ever write the same book.
//
// On a lost lease the result is complete up to the abort (remaining rows are
// aborted_standdown_lost) and ErrStandDownLost is returned with it; the
// caller persists the result before returning the error.
func RunApply(ctx context.Context, f Fixer, plan *PlanResult, planOpID string, rowIDs []string,
	dryRun bool, deps ApplyDeps, reporter Reporter) (result *ApplyResult, runErr error) {
	defer func(start time.Time) {
		metrics.ObserveFixerDuration(f.ID(), metrics.FixerPhaseApply, time.Since(start))
	}(time.Now())
	res := &ApplyResult{FixerID: f.ID(), PlanOpID: planOpID, DryRun: dryRun, ByOutcome: map[string]int{},
		Rows: []RowResult{}}
	// A preview-only fixer never applies, dry run or not: the handler and the
	// apply op already refuse it, and this is the backstop for any caller that
	// reaches the engine another way.
	if IsPlanOnly(f) {
		return res, fmt.Errorf("repairs: apply %s: %w", f.ID(), ErrPlanOnly)
	}
	if deps.Guard == nil {
		return res, fmt.Errorf("repairs: apply %s: no guard reader", f.ID())
	}
	if !dryRun && deps.Writer == nil {
		return res, fmt.Errorf("repairs: apply %s: no writer", f.ID())
	}
	// A BookTagsOnly fixer skipped the framework guard on the promise that it
	// writes book tags only; its writer refuses anything else.
	if deps.Writer != nil && AllowsBookTagsOnly(f) {
		deps.Writer.restrictToTags()
	}
	// The kind declares what f's Writes lists and nothing more; the writer
	// refuses a write of anything else (ErrUndeclaredWrite).
	if deps.Writer != nil {
		deps.Writer.declare(f.Writes())
	}
	// One resolver for the run (the guard's per-folder symlink memo).
	deps.paths = NewPathResolver()
	// Owner rows (owner.go) come only from deps.Owner, the run's consumed
	// grant; a row named in both lists runs as an owner row.
	var ownerIDs []string
	if deps.Owner != nil {
		ownerIDs = normalizeIDs(deps.Owner.RowIDs)
		res.OwnerRows = len(ownerIDs)
		if deps.Owner.Refused == "" && deps.Resumed != nil {
			// ResolveOwnerApproval refuses a resumed run already; held here
			// too so no caller can hand RunApply a resume with a live grant.
			o := *deps.Owner
			o.Refused = "a resumed apply never applies owner rows; apply it again from Repairs"
			deps.Owner = &o
		}
		if deps.Owner.Refused == "" {
			res.OwnerUserID = deps.Owner.UserID
		}
	}
	isOwner := make(map[string]bool, len(ownerIDs))
	for _, id := range ownerIDs {
		isOwner[id] = true
	}
	ids := normalizeIDs(rowIDs)
	ids = slices.DeleteFunc(ids, func(id string) bool { return isOwner[id] })
	res.Requested = len(ids) + len(ownerIDs)
	if res.Requested == 0 {
		return res, fmt.Errorf("repairs: apply %s: no row_ids; pick them from the plan", f.ID())
	}
	var (
		mu      sync.Mutex
		results []RowResult
	)
	record := func(r RowResult) {
		mu.Lock()
		results = append(results, r)
		mu.Unlock()
	}
	resumed := map[string]bool{}
	if deps.Resumed != nil && !dryRun {
		for _, r := range deps.Resumed.Settled {
			if settledForResume(r.Outcome) && !resumed[r.RowID] {
				resumed[r.RowID] = true
				record(r)
			}
		}
	}
	// Only the rows the run names are read from the plan: a stored plan keeps
	// its rows beside the operation, and an apply of three rows must not decode
	// a 39 MB plan to find them. A row the plan does not hold is simply absent
	// from byID and reported in NotInPlan.
	chosen, err := plan.Select(append(slices.Clone(ids), ownerIDs...))
	if err != nil {
		return res, fmt.Errorf("repairs: apply %s: read plan rows: %w", f.ID(), err)
	}
	plan = chosen
	byID := make(map[string]*Row, len(plan.Rows))
	for i := range plan.Rows {
		byID[plan.Rows[i].RowID] = &plan.Rows[i]
	}
	var selected []Row
	for _, id := range ids {
		row, ok := byID[id]
		switch {
		case resumed[id]:
			// Settled before the restart; its result is already recorded.
		case !ok:
			res.NotInPlan = append(res.NotInPlan, id)
		case !row.Applicable():
			// An owner row named here (a bulk selection, "apply all") is
			// skipped like any other: only an owner grant applies it.
			record(RowResult{RowID: id, Outcome: OutcomeNotApplicable, Skipped: row.Skipped})
		default:
			selected = append(selected, *row)
		}
	}
	for _, id := range ownerIDs {
		row, ok := byID[id]
		switch {
		case resumed[id]:
		case !ok:
			res.NotInPlan = append(res.NotInPlan, id)
		case deps.Owner.Refused != "":
			record(RowResult{RowID: id, Outcome: OutcomeOwnerRefused, Skipped: row.Skipped, Error: deps.Owner.Refused})
		case row.Applicable() || !row.OwnerApplicable:
			record(RowResult{RowID: id, Outcome: OutcomeOwnerRefused, Skipped: row.Skipped,
				Error: "the plan does not list this row as one the owner may apply"})
		default:
			selected = append(selected, *row)
		}
	}

	holder, held := "", false
	// A NoScanStandDown fixer writes no library row, so it runs without the
	// stand-down and its Writer refuses every write. Its rows still go
	// through the framework guards and the fingerprint check below.
	noStandDown := SkipsScanStandDown(f)
	if noStandDown && deps.Writer != nil {
		deps.Writer.restrictToNothing()
	}
	if !dryRun && len(selected) > 0 && !noStandDown {
		if deps.StandDown != nil && deps.OpID == "" {
			return res, ErrNoHolderID
		}
		release, h, err := AcquireStandDownWaiting(ctx, deps.StandDown, deps.OpID, "repairs.apply "+f.ID(), reporter, deps.Wait)
		if err != nil {
			return res, err
		}
		defer release()
		holder, held = deps.OpID, h
		res.StandDownHeld = held
		point := taskkit.BeginPoint(ctx, deps.RestorePoints, deps.OpID, KindPrefix+f.ID())
		res.RestorePoint = point.Name
		defer func() {
			res.RestoreOffer = point.Finish(deps.RestoreThresholds, taskkit.Outcome{Attempted: res.Requested, Failed: res.Failed + res.Partial, Written: res.Applied + res.Partial, Err: runErr, Continue: result == nil})
		}()
	}

	// The run's write permit (registry fence): once the registry revokes it
	// (cancel, timeout, watchdog kill, quiesce, shutdown, abandonment, lost
	// lease) every Writer write is refused, so a run that does not stop when
	// asked cannot keep writing. Installed whether or not a stand-down is
	// held. Without a registry the ctx carries the zero Fence, never revoked.
	deps.tracker = &booklock.Tracker{}
	if deps.Writer != nil {
		deps.Writer.trackBooks(f.ID(), deps.tracker)
		defer deps.Writer.bookCheck.Store(nil)
		deps.Writer.setFence(opswriter.FenceFromContext(ctx).Check)
		defer deps.Writer.setFence(nil)
		deps.Writer.setProvenance(ApplyProvenance{PlanOpID: planOpID, ActorUserID: deps.ActorUserID, ActorName: deps.ActorName})
		defer deps.Writer.setProvenance(ApplyProvenance{})
	}
	var lost atomic.Bool
	if held && deps.Writer != nil {
		// The writes inside a row are the row's progress: each one renews
		// the lease (see Writer.setLease for why a row-start beat alone lost
		// a 315-book row in prod).
		deps.Writer.setLease(func() bool {
			if StandDownLost(deps.StandDown, holder, held) {
				lost.Store(true)
				return false
			}
			return true
		})
		defer deps.Writer.setLease(nil)
		// A fenced write tells a lost lease from a cancel with this
		// non-renewing check, so a stopped run never renews (Writer.beat).
		deps.Writer.setLeaseValid(func() bool {
			return deps.StandDown == nil || deps.StandDown.ScanStandDownValid(holder)
		})
		defer deps.Writer.setLeaseValid(nil)
		deps.Writer.lockRenewEvery = deps.Wait.LockRenewEvery
	}
	var done atomic.Int64
	// Checkpoint state: the rows settled since the last checkpoint and when
	// it was written. Guarded by mu, like results.
	sinceCP, lastCP := 0, time.Now()
	settle := func(r RowResult) {
		mu.Lock()
		results = append(results, r)
		if dryRun || deps.Checkpoint == nil || r.Outcome == OutcomeAborted || r.Outcome == OutcomeCanceledSkip {
			mu.Unlock()
			return
		}
		sinceCP++
		if sinceCP < checkpointEvery && time.Since(lastCP) < checkpointInterval {
			mu.Unlock()
			return
		}
		cp := ApplyCheckpoint{Settled: append([]RowResult(nil), results...)}
		sinceCP, lastCP = 0, time.Now()
		// Written under mu so checkpoints land in order: a slower earlier one
		// can never overwrite a later one with fewer rows.
		if err := deps.Checkpoint(cp); err != nil && reporter != nil {
			_ = reporter.Log(slog.LevelWarn, fmt.Sprintf("repairs.apply: checkpoint not written (a restart re-checks these rows): %v", err))
		}
		mu.Unlock()
	}
	if sc, ok := f.(ApplyScoped); ok && len(selected) > 0 {
		var end func()
		ctx, end = sc.BeginApply(ctx, dryRun)
		defer end()
	}
	parts := partitionRows(selected)
	conc := deps.Concurrency
	if conc <= 0 {
		conc = defaultApplyConcurrency
	}
	runErr = taskkit.RunItems(ctx, reporter, parts, func(pctx context.Context, part []Row) error {
		for _, planned := range part {
			// Cancel is checked before EVERY row, not only between partitions:
			// a partition can be hundreds of rows, and the 2026-10-01 apply
			// kept retiring books after Cancel until a restart. The row in
			// flight finishes (its writes are fenced once the registry
			// revokes); each later row is reported canceled_skipped, not
			// checkpointed, so a resume re-checks it.
			if err := pctx.Err(); err != nil {
				settle(RowResult{RowID: planned.RowID, Outcome: OutcomeCanceledSkip})
				continue
			}
			settle(applyOne(pctx, f, plan.Params, planned, isOwner[planned.RowID], dryRun, deps, holder, held, &lost, reporter))
			done.Add(1)
		}
		return nil
	}, taskkit.ItemsOptions{
		Concurrency: conc,
		ErrMode:     taskkit.ErrModeCollect,
		// Label runs inside the workers: it reads only the atomic.
		Label: func(_, _ int) string {
			return fmt.Sprintf("Rows %d/%d (%d settled before a restart)", done.Load(), len(selected), len(resumed))
		},
	})

	sort.Slice(results, func(i, j int) bool { return results[i].RowID < results[j].RowID })
	if results != nil { // never null on the wire; early returns keep the []RowResult{} above
		res.Rows = results
	}
	for _, r := range results {
		res.ByOutcome[r.Outcome]++
		switch r.Outcome {
		case OutcomeApplied:
			res.Applied++
		case OutcomeChangedSincePlan:
			res.ChangedSincePlan++
		case OutcomePartial:
			res.Partial++
		case OutcomeFailed:
			res.Failed++
		case OutcomeRetryLater:
			res.RetryLater++
		}
	}
	if res.OwnerUserID != "" && reporter != nil {
		applied := 0
		for _, r := range results {
			if r.OwnerUserID != "" && (r.Outcome == OutcomeApplied || r.Outcome == OutcomePartial) {
				applied++
			}
		}
		_ = reporter.Log(slog.LevelInfo, fmt.Sprintf("repairs.apply %s: owner apply by user %s (%s): %d of %d owner row(s) written",
			f.ID(), deps.Owner.UserID, deps.Owner.AuthMethod, applied, len(ownerIDs)))
	}
	if !dryRun && res.Applied+res.Partial > 0 {
		// Not ctx: a cancelled apply still leaves the books its finished
		// rows wrote, and their follow-up is owed all the same.
		runAfterApply(context.WithoutCancel(ctx), f, byID, results, res, reporter)
	}
	if deps.Writer != nil {
		res.BookWrites = deps.Writer.Writes()
		res.HistoryRows = deps.Writer.HistoryRows()
		res.HistoryFailed = deps.Writer.HistoryFailed()
		res.JournalRows = deps.Writer.Journaled()
	}
	if lost.Load() {
		res.Aborted = ErrStandDownLost.Error()
		return res, ErrStandDownLost
	}
	if runErr != nil {
		return res, runErr
	}
	return res, nil
}

func applyOne(ctx context.Context, f Fixer, params json.RawMessage, planned Row, owner, dryRun bool,
	deps ApplyDeps, holder string, held bool, lost *atomic.Bool, reporter Reporter) RowResult {
	out := RowResult{RowID: planned.RowID}
	if owner {
		out.OwnerUserID = deps.Owner.UserID
		// The owner's approval is on ctx for the fixer's Replan and Apply,
		// for this row alone (OwnerApplyFor).
		ctx = WithOwnerApply(ctx, planned.RowID)
	}
	abort := func() RowResult {
		out.Outcome = OutcomeAborted
		return out
	}
	if lost.Load() {
		return abort()
	}
	// Heartbeat: RunItems stamps op progress but does not renew the lease.
	// This beat covers the guards and Replan below; the Writer beats on every
	// write once Apply starts.
	if !dryRun && StandDownLost(deps.StandDown, holder, held) {
		lost.Store(true)
		return abort()
	}
	fresh, release, refusal := lockedReplan(ctx, deps.tracker, f, params, planned, deps, owner, reporter)
	if release == nil {
		refusal.OwnerUserID = out.OwnerUserID
		return refusal
	}
	defer release()
	// A transient hold (Row.RetryLater) changes the fingerprint without the
	// row changing, so it is compared by its RetryFingerprint (the row's
	// fingerprint with the hold cleared): equal to the plan's, nothing but
	// the hold differs and the row is retry_later (not settled; retried on
	// resume). Different, another input changed too: changed_since_plan
	// below, so a real change is never masked as transient. An empty
	// RetryFingerprint never matches, not even a planned row whose own
	// Fingerprint is empty (nothing makes a fixer set one): "" == "" would
	// report any hold on such a row retry_later whatever else changed.
	if fresh.Skipped != "" && fresh.RetryLater && fresh.RetryFingerprint != "" &&
		fresh.RetryFingerprint == planned.Fingerprint {
		out.Outcome, out.Skipped, out.Error = OutcomeRetryLater, fresh.Skipped, changedWhy(fresh)
		return out
	}
	if fresh.Fingerprint != planned.Fingerprint {
		// Carry why the re-plan differs, so the owner reads the cause (a
		// skip such as an incomplete file index, or what changed) rather
		// than a bare outcome.
		out.Outcome, out.Skipped, out.Error = OutcomeChangedSincePlan, fresh.Skipped, changedWhy(fresh)
		return out
	}
	switch {
	case owner && (fresh.Applicable() || !fresh.OwnerApplicable):
		// The fingerprint matched, but the re-plan no longer offers the row
		// to the owner.
		out.Outcome, out.Skipped, out.Error = OutcomeOwnerRefused, fresh.Skipped, "the row is no longer one the owner may apply"
		return out
	case !owner && !fresh.Applicable():
		out.Outcome, out.Skipped = OutcomeNotApplicable, fresh.Skipped
		return out
	}
	// The books the owner's apply may write under books/itunes/** are the
	// ones the owner was shown: a re-plan that lists others is a change.
	if !sameIDSet(planned.OwnerITunesDatabaseOnly, fresh.OwnerITunesDatabaseOnly) {
		out.Outcome, out.Skipped = OutcomeChangedSincePlan, fresh.Skipped
		out.Error = "the iTunes-library books the row writes differ from the plan's"
		return out
	}
	// A book the re-plan added to the row must pass the guard too.
	if extra := newIDs(planned.BookIDs, fresh.BookIDs); len(extra) > 0 {
		if kind, why, err := GuardRowBooksFor(f, deps.Guard, deps.Tags, deps.Series, deps.paths, fresh, extra, owner); err != nil {
			out.Outcome, out.Skipped, out.Error = OutcomeGuarded, SkipGuardUnreadable, err.Error()
			return out
		} else if kind != "" {
			out.Outcome, out.Skipped, out.Error = OutcomeGuarded, kind, why
			return out
		}
	}
	if dryRun {
		out.Outcome = OutcomeWouldApply
		return out
	}
	// Last check before the write: renew, so the guards' and Replan's time
	// is not charged against the row's writes, and refuse a lapsed lease.
	if StandDownLost(deps.StandDown, holder, held) {
		lost.Store(true)
		return abort()
	}
	if owner {
		// The audit note goes into the op journal before the fixer's first
		// write (ledger before write): who applied the owner-only row.
		if err := journalOwnerApply(deps, f.ID(), fresh); err != nil {
			if errors.Is(err, ErrRetryLater) {
				out.Outcome, out.Error = OutcomeRetryLater, err.Error()
				return out
			}
			out.Error = "owner audit note not journaled; nothing written: " + err.Error()
			if errors.Is(err, ErrStandDownLost) {
				lost.Store(true)
				out.Outcome = OutcomeAborted
				return out
			}
			if errors.Is(err, opswriter.ErrFenced) {
				out.Outcome = OutcomeCanceledSkip
				return out
			}
			out.Outcome = OutcomeFailed
			return out
		}
	}
	if err := f.Apply(ctx, deps.Writer, fresh); err != nil {
		out.Error = err.Error()
		switch {
		case errors.Is(err, ErrStandDownLost):
			// The Writer refused a write: the lease is gone. Checked before
			// partial on purpose. Aborted is not a settled outcome
			// (settledForResume), so a resumed apply re-runs the row, and
			// every fixer skips the steps a cut-off run already wrote. Error
			// keeps the fixer's account of how far the row got.
			lost.Store(true)
			out.Outcome = OutcomeAborted
		case errors.Is(err, opswriter.ErrFenced):
			// The run was stopped (cancel, timeout, watchdog, quiesce,
			// shutdown) and its fence refused a write mid-row. Checked before
			// partial for the same reason as the lease case: canceled_skipped
			// is not settled, so a resumed apply re-runs the row and the fixer
			// skips the steps already written. Error keeps how far it got.
			out.Outcome = OutcomeCanceledSkip
		case errors.Is(err, booklock.ErrNotHeld):
			out.Outcome = OutcomeRetryLater
		case errors.Is(err, ErrPartiallyApplied):
			out.Outcome = OutcomePartial
		case errors.Is(err, ErrRetryLater):
			out.Outcome = OutcomeRetryLater
		case errors.Is(err, ErrChangedSincePlan):
			out.Outcome = OutcomeChangedSincePlan
		default:
			out.Outcome = OutcomeFailed
		}
		return out
	}
	out.Outcome = OutcomeApplied
	return out
}

// AfterApplier is implemented by a fixer with follow-up work for the books
// its rows wrote (maintenance.author-named-series enqueues one metadata
// candidate fetch for them). RunApply calls it once per write run, after
// every row has settled -- also when the run was cancelled or lost its
// stand-down lease part-way, for the rows that wrote before that. The call
// itself runs while the apply still holds the scan stand-down (it is
// released when RunApply returns), so it must only START work, such as
// enqueueing an operation, never do slow work inline. bookIDs are the books
// of the rows whose outcome is applied or partially_applied, sorted and
// unique. It returns what it started (an operation id) for the apply result.
type AfterApplier interface {
	AfterApply(ctx context.Context, bookIDs []string) (string, error)
}

// runAfterApply hands an AfterApplier fixer the books of the applied rows. A
// failure is recorded on the result and logged; it fails no row.
func runAfterApply(ctx context.Context, f Fixer, byID map[string]*Row, results []RowResult, res *ApplyResult, reporter Reporter) {
	aa, ok := f.(AfterApplier)
	if !ok {
		return
	}
	seen := map[string]bool{}
	var ids []string
	for _, r := range results {
		row := byID[r.RowID]
		if (r.Outcome != OutcomeApplied && r.Outcome != OutcomePartial) || row == nil {
			continue
		}
		for _, id := range row.BookIDs {
			if !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
	}
	if len(ids) == 0 {
		return
	}
	sort.Strings(ids)
	followUp, err := aa.AfterApply(ctx, ids)
	res.FollowUp = followUp
	if err != nil {
		res.FollowUpError = err.Error()
		if reporter != nil {
			_ = reporter.Log(slog.LevelWarn, fmt.Sprintf("repairs.apply %s: follow-up for %d applied books not started: %v", f.ID(), len(ids), err))
		}
	}
}

// changedWhy is why a re-planned row no longer matches its plan: its skip
// reason when the re-plan skips it, or the reason of a row a fixer marked
// changed (Fingerprint "changed:..."); "" otherwise. A still-applicable row's
// Reason only describes the new plan, so it is not reported as an error.
func changedWhy(r Row) string {
	if r.SkipReason != "" {
		return r.SkipReason
	}
	if strings.HasPrefix(r.Fingerprint, "changed:") {
		return r.Reason
	}
	return ""
}

// partitionRows groups rows that share any book id (transitively) and keeps
// each group in plan order.
func partitionRows(rows []Row) [][]Row {
	parent := make([]int, len(rows))
	for i := range parent {
		parent[i] = i
	}
	find := func(i int) int {
		for parent[i] != i {
			parent[i] = parent[parent[i]]
			i = parent[i]
		}
		return i
	}
	owner := map[string]int{}
	for i := range rows {
		for _, b := range rows[i].BookIDs {
			if j, ok := owner[b]; ok {
				if ri, rj := find(i), find(j); ri != rj {
					parent[ri] = rj
				}
			} else {
				owner[b] = i
			}
		}
	}
	groups := map[int][]Row{}
	var order []int
	for i := range rows {
		r := find(i)
		if _, ok := groups[r]; !ok {
			order = append(order, r)
		}
		groups[r] = append(groups[r], rows[i])
	}
	out := make([][]Row, 0, len(order))
	for _, r := range order {
		out = append(out, groups[r])
	}
	return out
}

func normalizeIDs(ids []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, id := range ids {
		if id = strings.TrimSpace(id); id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// sameIDSet reports whether a and b hold the same ids.
func sameIDSet(a, b []string) bool {
	return len(newIDs(a, b)) == 0 && len(newIDs(b, a)) == 0
}

func newIDs(old, fresh []string) []string {
	have := make(map[string]bool, len(old))
	for _, id := range old {
		have[id] = true
	}
	var out []string
	for _, id := range fresh {
		if !have[id] {
			out = append(out, id)
		}
	}
	return out
}

// ownerApplyNote is the NewValue of an owner apply's audit note
// (undo.ChangeTypeRepairOwnerApply).
type ownerApplyNote struct {
	UserID     string `json:"user_id"`
	AuthMethod string `json:"auth_method"`
	FixerID    string `json:"fixer_id"`
	RowID      string `json:"row_id"`
	Reason     string `json:"reason,omitempty"`
}

// journalOwnerApply journals the owner's audit note for row on every book
// the owner apply writes (Row.OwnerWrites; every book of the row when the
// fixer named none).
func journalOwnerApply(deps ApplyDeps, fixerID string, row Row) error {
	if deps.Writer == nil {
		return errors.New("no writer")
	}
	v, err := json.Marshal(ownerApplyNote{UserID: deps.Owner.UserID, AuthMethod: deps.Owner.AuthMethod,
		FixerID: fixerID, RowID: row.RowID, Reason: row.OwnerApplyReason})
	if err != nil {
		return err
	}
	books := row.OwnerWrites
	if len(books) == 0 {
		books = row.BookIDs
	}
	if err := CheckBooks(deps.Writer, books...); err != nil {
		return err
	}
	for _, id := range books {
		if err := deps.Writer.Journal(id, undo.ChangeTypeRepairOwnerApply, "row:"+row.RowID, "", string(v)); err != nil {
			return err
		}
	}
	return nil
}
