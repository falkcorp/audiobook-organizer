// file: internal/repairs/native_runs.go
// guid: 9d2f4b6a-7c31-4e85-b0a9-3f6e1d8c5a27

package repairs

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/falkcorp/mediacore/tasks"
)

// This file reads the native shell's runs (kinds.go) back in the shapes the
// Repairs lane's routes answer with, so the lane keeps its wire format when
// its plan and apply run on core's executor (F5-18 step 4a): a plan run's
// stored rows become a PlanResult that pages like a stored HEAD plan, and an
// apply run's marks become an ApplyResult.

// NativePlanRowPrefix is the prefix core's executor stores a Fixer plan's rows
// under: a row the definition named "r1" is stored as "plan:r1". A stored row
// outside it is not the plan's.
const NativePlanRowPrefix = "plan:"

// PlanFromRows is the plan of a native plan run of fixerID: its stored rows
// (as PlanRowOf stored them, read in any order) decoded back to the fixer's
// rows and tallied. The result holds its rows in
// memory, so Page and Select work on it.
func PlanFromRows(fixerID string, params json.RawMessage, plannedAt time.Time, stored []tasks.Row) (*PlanResult, error) {
	rows := make([]Row, 0, len(stored))
	for _, s := range stored {
		id, ok := strings.CutPrefix(s.ID, NativePlanRowPrefix)
		if !ok {
			continue
		}
		r, err := decodeRow(id, s.State)
		if err != nil {
			return nil, err
		}
		if r.RowID != id {
			return nil, fmt.Errorf("%w: stored row %q holds row %q", ErrPlanRowsUnreadable, id, r.RowID)
		}
		rows = append(rows, r)
	}
	slices.SortFunc(rows, func(a, b Row) int { return strings.Compare(a.RowID, b.RowID) })
	return tallyPlan(fixerID, params, plannedAt, rows), nil
}

// NativeApply is what the lane recorded when it started a native apply run,
// and what the run's end says, for NativeApplyResult.
type NativeApply struct {
	FixerID   string
	PlanRun   string
	Requested []string
	// State is the apply run's state; Marked is the set of rows it applied
	// (its applied-row marks).
	State  tasks.RunState
	Marked map[string]bool
	// Outcomes is what the run recorded about the rows it did not apply, by
	// row id (RowOutcomes). A run from before they were recorded has none.
	Outcomes map[string]RowResult
	// ReplanRun is the plan run the lane started to refresh the trial, and
	// ReplanError why none started.
	ReplanRun   string
	ReplanError string
	// OwnerUserID is the owner whose own click the run applies, or "".
	OwnerUserID string
}

// NativeApplyResult is the ApplyResult of a native apply run. A row the run
// marked was applied; a row it recorded an outcome for (row_outcomes.go) is
// reported with that outcome and its reason. A requested row with neither is
// reported by how the run ended: changed_since_plan when it succeeded,
// canceled_skipped when it was canceled, failed when it failed, and nothing
// while it runs.
func NativeApplyResult(a NativeApply) *ApplyResult {
	res := &ApplyResult{FixerID: a.FixerID, PlanOpID: a.PlanRun, Requested: len(a.Requested),
		ByOutcome: map[string]int{}, Rows: []RowResult{}, ReplanOpID: a.ReplanRun, ReplanError: a.ReplanError, OwnerUserID: a.OwnerUserID}
	unmarked := ""
	switch {
	case a.State == tasks.StateSucceeded:
		unmarked = OutcomeChangedSincePlan
	case a.State == tasks.StateCanceled:
		unmarked = OutcomeCanceledSkip
	case a.State.Terminal():
		unmarked = OutcomeFailed
	}
	for _, id := range a.Requested {
		row := RowResult{Outcome: unmarked}
		if a.Marked[id] {
			row.Outcome = OutcomeApplied
		} else if said, ok := a.Outcomes[id]; ok {
			row = said
		}
		if row.Outcome == "" {
			continue
		}
		row.RowID, row.OwnerUserID = id, a.OwnerUserID
		res.Rows = append(res.Rows, row)
		res.ByOutcome[row.Outcome]++
		switch row.Outcome {
		case OutcomeApplied:
			res.Applied++
		case OutcomeChangedSincePlan:
			res.ChangedSincePlan++
		case OutcomeFailed:
			res.Failed++
		case OutcomePartial:
			res.Partial++
		case OutcomeRetryLater:
			res.RetryLater++
		}
	}
	return res
}
