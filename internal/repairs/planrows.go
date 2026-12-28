// file: internal/repairs/planrows.go
// guid: 8885f927-1097-4448-a36b-4a903c887c6d

package repairs

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
)

// ErrPlanRowsUnreadable: a stored row of the plan run cannot be decoded, so the
// plan cannot be trusted; run it again.
var ErrPlanRowsUnreadable = errors.New("repairs: a stored plan row cannot be read; run the plan again")

// PlanNeedsRerun reports whether err means the stored plan cannot be read and
// the only remedy is to run it again. The HTTP layer answers that with a 409
// and a code of its own, so the lane can offer exactly that.
func PlanNeedsRerun(err error) bool { return errors.Is(err, ErrPlanRowsUnreadable) }

// Without is the plan as someone who may not see the books hidden reports
// sees it: the rows that touch none of them, tallied again.
func (p *PlanResult) Without(hidden func(bookID string) bool) *PlanResult {
	rows := []Row{}
	for _, r := range p.Rows {
		if !slices.ContainsFunc(r.BookIDs, hidden) &&
			!slices.ContainsFunc(r.Members, func(m RowMember) bool { return hidden(m.BookID) }) {
			rows = append(rows, r)
		}
	}
	return tallyPlan(p.FixerID, p.Params, p.PlannedAt, rows)
}

// Select is a copy of the plan holding only the rows named in ids, in the
// plan's order; an unknown id is simply absent.
func (p *PlanResult) Select(ids []string) *PlanResult {
	want := make(map[string]bool, len(ids))
	for _, id := range ids {
		want[id] = true
	}
	out := *p
	out.Rows = []Row{}
	for _, r := range p.Rows {
		if want[r.RowID] {
			out.Rows = append(out.Rows, r)
		}
	}
	return &out
}

// decodeRow is the row stored as data under id.
func decodeRow(id string, data []byte) (Row, error) {
	var r Row
	if err := json.Unmarshal(data, &r); err != nil {
		return Row{}, fmt.Errorf("%w: decode row %q: %w", ErrPlanRowsUnreadable, id, err)
	}
	if r.BookIDs == nil {
		r.BookIDs = []string{}
	}
	return r, nil
}
