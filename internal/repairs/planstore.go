// file: internal/repairs/planstore.go
// guid: 8885f927-1097-4448-a36b-4a903c887c6d

package repairs

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// Where a plan's rows live.
//
// A plan used to be one JSON value inside the plan operation's own result:
// about 39 MB for the retired-versions fixer (51,000 rows of about 760 bytes). Every reader of an operation row
// (GetOperationV2, the /system/status poll, the boot scan, the diagnostics
// bundle) decoded all of it, the v3 mirror stored it a second time, and every
// page click in the lane decoded it again.
//
// Now the operation's result is the summary alone (PlanResult without Rows), a
// few hundred bytes, and the rows are stored under the plan op's id through
// database.OpRowStore: one key per row holding the row, and one small key per
// row holding what a page needs to filter and count it (its class, skip kind
// and owner flag). Page scans only those small keys and reads the rows of the
// page it returns; Select reads only the rows an apply names.
//
// NAMESPACE. A plan's rows are stored under PlanRowPrefix, and SavePlan and
// ClearPlanRows replace that namespace only (ReplaceOpRowsPrefix), so a plan
// never deletes another kind of row kept under the same operation id (a
// result's class lists, database.ClassListRowPrefix). A row's stored id is
// PlanRowPrefix + its RowID; the readers strip it.
//
// CUT-OVER, NO BACKWARD COMPATIBILITY. A plan stored the old way carries no
// RowStore marker (rows inside its operation row), and one stored before the
// namespace carries the marker "op_rows.v1" (rows under their bare RowID).
// LoadPlan refuses both with ErrPlanLegacyFormat: run the plan again. Their rows
// stay where they are until the operation is deleted; nothing rewrites them.

// PlanRowPrefix begins the stored id of every plan row.
const PlanRowPrefix = "plan/"

// PlanRowStoreV2 is the PlanResult.RowStore of a plan whose rows SavePlan wrote
// beside the operation under PlanRowPrefix.
const PlanRowStoreV2 = "op_rows.v2"

// PlanPrunedPrefix begins the stored id of the marker PrunePlan leaves.
const PlanPrunedPrefix = "plan-pruned/"

// planPrunedMarkerID is the one marker row of a pruned plan.
const planPrunedMarkerID = PlanPrunedPrefix + "marker"

// PlanNeedsRerun reports whether err means the stored plan cannot be read
// (any of ErrPlanLegacyFormat, ErrPlanRowsIncomplete, ErrPlanRowsUnreadable,
// ErrPlanSummaryUnreadable, ErrPlanPruned)
// and the only remedy is to run the plan again. The HTTP layer answers all of
// them with one 409 and one code so the lane can offer exactly that.
func PlanNeedsRerun(err error) bool {
	return errors.Is(err, ErrPlanLegacyFormat) ||
		errors.Is(err, ErrPlanRowsIncomplete) ||
		errors.Is(err, ErrPlanRowsUnreadable) ||
		errors.Is(err, ErrPlanSummaryUnreadable) ||
		errors.Is(err, ErrPlanPruned)
}

// Errors of reading a stored plan's rows.
var (
	// ErrPlanLegacyFormat: the plan was stored before plans kept their rows
	// under their own PlanRowPrefix (inside the operation's result, or beside
	// it under bare ids), so its rows are not where LoadPlan looks.
	ErrPlanLegacyFormat = errors.New("repairs: this plan was stored in an older row layout, which is no longer read; run the plan again")
	// ErrPlanRowsIncomplete: the rows found under the plan op's id are not the
	// rows its summary says it has.
	ErrPlanRowsIncomplete = errors.New("repairs: the stored plan rows do not match the plan summary; run the plan again")
	// ErrPlanRowsUnreadable: a stored row, or the index entry that describes
	// it, cannot be decoded. Like ErrPlanRowsIncomplete the stored rows are not
	// the plan the summary describes, and the remedy is the same.
	ErrPlanRowsUnreadable = errors.New("repairs: a stored plan row cannot be read; run the plan again")
	// ErrPlanSummaryUnreadable: the plan operation's stored record (a torn
	// value, a time that does not parse) or its stored summary (its result)
	// does not decode, so nothing about the plan can be trusted.
	ErrPlanSummaryUnreadable = errors.New("repairs: the stored plan summary cannot be read; run the plan again")
	// ErrPlanPruned: the plan's rows were deleted on purpose (PrunePlan) because
	// a newer trial, started by an apply to refresh it, replaced it. A tab that
	// still shows the old trial is told so rather than that its rows are damaged.
	ErrPlanPruned = errors.New("repairs: this trial was replaced by a newer one after an apply, and its rows were removed; re-run the trial")
	// ErrNoPlanRowStore: the store behind the plan operations cannot keep plan rows.
	ErrNoPlanRowStore = errors.New("repairs: the operation store cannot keep plan rows")
)

// PlanRowStoreOf resolves the plan row store out of the operation store, looking
// through any decorator that opted in to unwrapping.
func PlanRowStoreOf(store any) (database.OpRowStore, error) {
	rs, ok := database.AsCapability[database.OpRowStore](store)
	if !ok {
		return nil, ErrNoPlanRowStore
	}
	return rs, nil
}

// storedRows reads the rows of a plan that LoadPlan loaded.
type storedRows struct {
	rs   database.OpRowStore
	opID string
}

// SavePlan writes p.Rows under the plan op's id and marks p as stored there
// (p.RowStore). The caller then stores p as the operation's result, which
// carries the summary only. Every row is written before this returns, so a
// completed operation whose summary says PlanRowStoreV2 has all of its rows.
//
// On a failure it clears whatever it wrote and leaves p unmarked; a caller
// whose later write of the summary fails calls ClearPlanRows itself.
func SavePlan(rs database.OpRowStore, opID string, p *PlanResult) error {
	if rs == nil || opID == "" {
		return fmt.Errorf("repairs: save plan: %w", ErrNoPlanRowStore)
	}
	err := rs.ReplaceOpRowsPrefix(opID, PlanRowPrefix, len(p.Rows), func(i int) (database.OpRow, error) {
		row := &p.Rows[i]
		data, err := json.Marshal(row)
		if err != nil {
			return database.OpRow{}, fmt.Errorf("encode row %q: %w", row.RowID, err)
		}
		return database.OpRow{ID: PlanRowPrefix + row.RowID, Index: encodeRowIndex(row), Data: data}, nil
	})
	if err != nil {
		_ = ClearPlanRows(rs, opID)
		return fmt.Errorf("repairs: save plan %s: %w", opID, err)
	}
	p.RowStore = PlanRowStoreV2
	return nil
}

// ClearPlanRows deletes the plan rows stored under a plan op's id (the rows of
// any other kind stored under it stay).
func ClearPlanRows(rs database.OpRowStore, opID string) error {
	return rs.ReplaceOpRowsPrefix(opID, PlanRowPrefix, 0, nil)
}

// PrunePlan deletes the rows of a completed plan whose trial a newer one has
// replaced, and leaves a marker so LoadPlan answers ErrPlanPruned (a clear
// "re-run the trial") to anyone still holding its op id. The marker goes first:
// a failure part-way leaves a plan that is refused but still holds rows, never
// one that looks intact and is missing them. The plan operation's own record
// stays; it is the summary a pointer or the activity view may still show.
func PrunePlan(rs database.OpRowStore, opID string) error {
	if rs == nil || opID == "" {
		return fmt.Errorf("repairs: prune plan: %w", ErrNoPlanRowStore)
	}
	err := rs.ReplaceOpRowsPrefix(opID, PlanPrunedPrefix, 1, func(int) (database.OpRow, error) {
		return database.OpRow{ID: planPrunedMarkerID, Data: []byte("1")}, nil
	})
	if err != nil {
		return fmt.Errorf("repairs: prune plan %s: mark: %w", opID, err)
	}
	if err := ClearPlanRows(rs, opID); err != nil {
		return fmt.Errorf("repairs: prune plan %s: %w", opID, err)
	}
	return nil
}

// planPruned reports whether PrunePlan marked the plan.
func planPruned(rs database.OpRowStore, opID string) (bool, error) {
	got, err := rs.GetOpRows(opID, []string{planPrunedMarkerID})
	if err != nil {
		return false, fmt.Errorf("repairs: read plan %s prune marker: %w", opID, err)
	}
	return len(got) == 1 && got[0] != nil, nil
}

// A row's index entry is "class NUL skip-kind NUL 0|1 NUL flags" (the third
// field the owner flag, the last the row's Flags joined by commas). Class,
// skip kind and flags are fixer-defined identifiers, never NUL.
func encodeRowIndex(r *Row) []byte {
	owner := "0"
	if r.OwnerApplicable {
		owner = "1"
	}
	return []byte(r.Class + "\x00" + r.Skipped + "\x00" + owner + "\x00" + strings.Join(r.Flags, ","))
}

// rowRef is what Page needs of a row: its id, class, skip kind, owner flag and
// Flags.
type rowRef struct {
	id, class, skipped string
	owner              bool
	flags              []string
}

func (r *rowRef) hasFlag(f string) bool { return slices.Contains(r.flags, f) }

func (r *rowRef) applicable() bool { return r.skipped == "" }

func decodeRowIndex(id string, ix []byte) (rowRef, error) {
	parts := strings.Split(string(ix), "\x00")
	if len(parts) != 4 {
		return rowRef{}, fmt.Errorf("%w: row %q has a malformed index entry", ErrPlanRowsUnreadable, id)
	}
	ref := rowRef{id: id, class: parts[0], skipped: parts[1], owner: parts[2] == "1"}
	if parts[3] != "" {
		ref.flags = strings.Split(parts[3], ",")
	}
	return ref, nil
}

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

// refs returns one rowRef per row of the plan, in RowID order: from the Rows in
// memory, or from the stored plan's index (small keys only, no row is read).
func (p *PlanResult) refs() ([]rowRef, error) {
	if p.stored == nil {
		out := make([]rowRef, len(p.Rows))
		for i := range p.Rows {
			r := &p.Rows[i]
			out[i] = rowRef{id: r.RowID, class: r.Class, skipped: r.Skipped, owner: r.OwnerApplicable, flags: r.Flags}
		}
		return out, nil
	}
	out := make([]rowRef, 0, p.Total)
	err := p.stored.rs.ScanOpRowIndex(p.stored.opID, func(id string, ix []byte) error {
		id, ok := strings.CutPrefix(id, PlanRowPrefix)
		if !ok {
			return nil // another kind of row stored under the plan op's id
		}
		ref, err := decodeRowIndex(id, ix)
		if err != nil {
			return err
		}
		out = append(out, ref)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("repairs: read plan %s index: %w", p.stored.opID, err)
	}
	if len(out) != p.Total {
		return nil, fmt.Errorf("%w: %s holds %d rows, its summary says %d", ErrPlanRowsIncomplete, p.stored.opID, len(out), p.Total)
	}
	return out, nil
}

// Without is the plan as someone who may not see the books hidden reports
// sees it: the rows that touch none of them, tallied again. It reads every row
// of a stored plan, since the index does not name a row's books.
func (p *PlanResult) Without(hidden func(bookID string) bool) (*PlanResult, error) {
	visible := func(r Row) bool {
		return !slices.ContainsFunc(r.BookIDs, hidden) &&
			!slices.ContainsFunc(r.Members, func(m RowMember) bool { return hidden(m.BookID) })
	}
	rows := []Row{}
	if p.stored == nil {
		for _, r := range p.Rows {
			if visible(r) {
				rows = append(rows, r)
			}
		}
		return tallyPlan(p.FixerID, p.Params, p.PlannedAt, rows), nil
	}
	refs, err := p.refs()
	if err != nil {
		return nil, err
	}
	for chunk := range slices.Chunk(refs, 1000) {
		ids := make([]string, len(chunk))
		for i := range chunk {
			ids[i] = chunk[i].id
		}
		read, err := p.stored.readRows(ids)
		if err != nil {
			return nil, err
		}
		if len(read) != len(ids) {
			return nil, fmt.Errorf("%w: %s holds %d of the %d rows its index lists", ErrPlanRowsIncomplete, p.stored.opID, len(read), len(ids))
		}
		for _, r := range read {
			if visible(r) {
				rows = append(rows, r)
			}
		}
	}
	return tallyPlan(p.FixerID, p.Params, p.PlannedAt, rows), nil
}

// Select returns a copy of the plan holding only the rows named in ids (those
// the plan has, in the order the plan lists them for an in-memory plan and in
// the order of ids for a stored one); an unknown id is simply absent. A stored
// plan reads exactly those rows.
func (p *PlanResult) Select(ids []string) (*PlanResult, error) {
	out := *p
	out.stored = nil
	out.Rows = []Row{}
	if p.stored == nil {
		want := make(map[string]bool, len(ids))
		for _, id := range ids {
			want[id] = true
		}
		for i := range p.Rows {
			if want[p.Rows[i].RowID] {
				out.Rows = append(out.Rows, p.Rows[i])
			}
		}
		return &out, nil
	}
	rows, err := p.stored.readRows(ids)
	if err != nil {
		return nil, err
	}
	out.Rows = rows
	return &out, nil
}

// readRows reads the rows with these ids, skipping one that has none.
func (s *storedRows) readRows(ids []string) ([]Row, error) {
	stored := make([]string, len(ids))
	for i, id := range ids {
		stored[i] = PlanRowPrefix + id
	}
	datas, err := s.rs.GetOpRows(s.opID, stored)
	if err != nil {
		return nil, fmt.Errorf("repairs: read plan %s rows: %w", s.opID, err)
	}
	rows := make([]Row, 0, len(ids))
	seen := make(map[string]bool, len(ids))
	for i, data := range datas {
		if data == nil || seen[ids[i]] {
			continue
		}
		seen[ids[i]] = true
		row, err := decodeRow(ids[i], data)
		if err != nil {
			return nil, err
		}
		rows = append(rows, row)
	}
	return rows, nil
}
