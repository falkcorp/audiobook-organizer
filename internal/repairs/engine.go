// file: internal/repairs/engine.go
// guid: 9b3e7f40-2d15-4a86-9c1f-6e0a4d8b7c25

package repairs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/mediacore/tasks"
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
// non-null).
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
	ErrNotAPlan        = errors.New("repairs: operation is not a repairs.plan run")
	ErrPlanOtherFixer  = errors.New("repairs: plan belongs to another fixer")
	ErrPlanNotComplete = errors.New("repairs: plan operation has not completed")
	// ErrUnknownFilter: Page was asked for a filter it does not know.
	ErrUnknownFilter = errors.New("repairs: unknown filter")
)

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
func (p *PlanResult) Page(planOpID, filter, class string, offset, limit int) (*RowsPage, error) {
	return p.SortedPage(planOpID, filter, class, RowSort{}, offset, limit)
}

// SortedPage is Page with the matching rows in the order sort names, so a page
// is a slice of the whole sorted list. A zero sort is RowID order.
func (p *PlanResult) SortedPage(planOpID, filter, class string, sort RowSort, offset, limit int) (*RowsPage, error) {
	if err := sort.validate(); err != nil {
		return nil, err
	}
	inScope := func(r *Row) bool { return true }
	switch filter {
	case FilterAll:
	case FilterApplicable:
		inScope = func(r *Row) bool { return r.Applicable() }
	case FilterSkipped:
		inScope = func(r *Row) bool { return !r.Applicable() }
	case FilterOwnerApplicable:
		inScope = func(r *Row) bool { return r.OwnerApplicable && !r.Applicable() }
	default:
		if flag, ok := strings.CutPrefix(filter, FilterFlagPrefix); ok {
			if flag == "" {
				return nil, fmt.Errorf("%w %q (a flag filter names the flag)", ErrUnknownFilter, filter)
			}
			inScope = func(r *Row) bool { return slices.Contains(r.Flags, flag) }
			break
		}
		kind, ok := strings.CutPrefix(filter, FilterSkippedKindPrefix)
		if !ok || kind == "" {
			return nil, fmt.Errorf("%w %q (want applicable, skipped, owner_applicable, skipped:<kind> or flag:<flag>)", ErrUnknownFilter, filter)
		}
		inScope = func(r *Row) bool { return r.Skipped == kind }
	}
	var match []int // indexes into p.Rows
	var inFilter, kindsInClass map[string]int
	var applicableInClass *int
	if class != "" {
		kindsInClass = map[string]int{}
		applicableInClass = new(int)
	}
	for i := range p.Rows {
		r := &p.Rows[i]
		if class != "" && r.Class == class {
			if r.Applicable() {
				*applicableInClass++
			} else {
				kindsInClass[r.Skipped]++
			}
		}
		if !inScope(r) {
			continue
		}
		if c := r.Class; c != "" {
			if inFilter == nil {
				inFilter = map[string]int{}
			}
			inFilter[c]++
		}
		if class != "" && r.Class != class {
			continue
		}
		match = append(match, i)
	}
	if sort.Key != "" && offset < len(match) {
		p.sortMatches(match, sort, isSkippedFilter(filter))
	}
	if offset < 0 {
		offset = 0
	}
	out := &RowsPage{PlanOpID: planOpID, FixerID: p.FixerID, PlannedAt: p.PlannedAt, Filter: filter,
		Class: class, Offset: offset, Limit: limit, Total: len(match), Applicable: p.Applicable,
		SkippedByKind: p.SkippedByKind, OwnerApplicable: p.OwnerApplicable, ByClass: p.ByClass, ByFlag: p.ByFlag, ByClassInFilter: inFilter,
		SkippedByKindInClass: kindsInClass, ApplicableInClass: applicableInClass, Rows: []Row{}}
	if offset < len(match) {
		for _, i := range match[offset:min(offset+limit, len(match))] {
			out.Rows = append(out.Rows, p.Rows[i])
		}
	}
	return out, nil
}

// ApplyParams are the stored params of a repairs.apply operation from before
// applies were runs of the fixer's own kind. Fixers still read them to say
// which plan and fixer an old write came from.
type ApplyParams struct {
	FixerID  string `json:"fixer_id"`
	PlanOpID string `json:"plan_op_id"`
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
// work, through start, never do slow work inline. bookIDs are the books of the
// applied rows, sorted and unique. It returns the run it started, which the
// apply logs; "" is none.
type AfterApplier interface {
	AfterApply(ctx context.Context, start StartFollowUp, bookIDs []string) (tasks.RunID, error)
	// FollowUpKinds is every kind AfterApply starts. The fixer's kind declares
	// them (Common.Enqueues): start refuses any other.
	FollowUpKinds() []tasks.Kind
}

// StartFollowUp starts a child of the apply run (tasks.RC.Enqueue): it runs as
// the apply's actor, and canceling the apply cancels it.
type StartFollowUp func(kind tasks.Kind, params any) (tasks.RunID, error)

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
