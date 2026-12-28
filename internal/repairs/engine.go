// file: internal/repairs/engine.go
// guid: 9b3e7f40-2d15-4a86-9c1f-6e0a4d8b7c25

package repairs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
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
	// applied. Not settled: a resumed apply checks the row again.
	OutcomeCanceledSkip = "canceled_skipped"
	// OutcomeRetryLater: the fixer wrote nothing because a check could not
	// be answered right now (ErrRetryLater). Not settled: a resumed apply,
	// or a new apply of the same plan, tries the row again.
	OutcomeRetryLater = "retry_later"
)

// tallyPlan is the summary of a plan's settled rows (RowID order).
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

// checkPlanRows checks the rows a fixer planned: never nil, and every row has
// an id no other row has.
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

// guardPlanRow is a plan's guard step for one row: the framework guards run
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

// settlePlanRow is a plan's last step over a guarded row: a fixer marks only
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
// non-null). A plan run calls it, and LoadPlan again for plans stored before it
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

// replanDeps is what lockedReplan needs besides the fixer and the row.
type replanDeps struct {
	guard  GuardReader
	tags   GuardTagReader // nil skips the tag check
	series SeriesNamer
	paths  *PathResolver // the run's guard resolver
}

// AfterApplier is implemented by a fixer with follow-up work for the books
// its rows wrote (maintenance.author-named-series enqueues one metadata
// candidate fetch for them). A Live run calls it once, after every row has
// settled, while it still holds the scan stand-down, so it must only START
// work, such as enqueueing an operation, never do slow work inline. bookIDs
// are the books of the applied rows, sorted and unique. It returns what it
// started (an operation id), which the run logs.
type AfterApplier interface {
	AfterApply(ctx context.Context, bookIDs []string) (string, error)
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
