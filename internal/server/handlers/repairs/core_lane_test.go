// file: internal/server/handlers/repairs/core_lane_test.go
// guid: 7f3b0e56-1a49-4c82-9d6e-4b2c8a5f1e93

package repairs

import (
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers/corerun"
)

const coreFixer = "version-group-primary-repair"

// fakeCore is a CoreLane over in-memory runs: Start makes a queued run,
// ApprovePlan a queued Live run of the plan's kind (refusing a second approval
// as core does).
type fakeCore struct {
	mu       sync.Mutex
	n        int
	runs     map[tasks.RunID]tasks.RunView
	params   map[tasks.RunID]json.RawMessage
	rows     map[tasks.RunID][]tasks.Row
	marks    map[tasks.RunID][]string
	outcomes map[tasks.RunID][]repairs.RowResult
	approved map[tasks.RunID][]string
	starts   []tasks.StartRequest
	rowsErr  error // what every row read fails with
	// existing, when set, answers every start with that run, as core does for
	// an identical request that is already queued or running.
	existing tasks.RunID
	// grants is the store an owner apply of the test's handler mints into.
	grants *repairs.OwnerGrants
}

func newFakeCore() *fakeCore {
	return &fakeCore{runs: map[tasks.RunID]tasks.RunView{}, params: map[tasks.RunID]json.RawMessage{},
		rows: map[tasks.RunID][]tasks.Row{}, marks: map[tasks.RunID][]string{}, outcomes: map[tasks.RunID][]repairs.RowResult{}, approved: map[tasks.RunID][]string{}}
}

func (f *fakeCore) newID() tasks.RunID {
	f.n++
	return tasks.RunID(fmt.Sprintf("run-%d", f.n))
}

// addPlan stores a succeeded plan run of fixerID with rows, as the executor
// stores a Fixer plan ("plan:" + Row.ID, State = PlanRowOf's).
func (f *fakeCore) addPlan(t *testing.T, fixerID string, rows []repairs.Row) tasks.RunID {
	t.Helper()
	f.mu.Lock()
	id := f.newID()
	f.mu.Unlock()
	f.addPlanAs(t, id, fixerID, time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC), rows)
	return id
}

// addPlanAs is addPlan with the run's id and start time.
func (f *fakeCore) addPlanAs(t *testing.T, id tasks.RunID, fixerID string, created time.Time, rows []repairs.Row) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.runs[id] = tasks.RunView{ID: id, Kind: coreKind(fixerID), Mode: tasks.ModePreview, State: tasks.StateSucceeded,
		Created: created, Finished: created.Add(5 * time.Minute)}
	f.params[id] = json.RawMessage(`{"limit":3}`)
	for _, r := range rows {
		tr, err := repairs.PlanRowOf(r)
		require.NoError(t, err)
		tr.ID = repairs.NativePlanRowPrefix + tr.ID
		f.rows[id] = append(f.rows[id], tr)
	}
}

func (f *fakeCore) Start(_ context.Context, kind tasks.Kind, req tasks.StartRequest) (tasks.RunRef, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.starts = append(f.starts, req)
	if f.existing != "" {
		return tasks.RunRef{ID: f.existing, Existing: true}, nil
	}
	id := f.newID()
	mode := tasks.ModeLive
	if req.Mode == tasks.ModeRequestPreview {
		mode = tasks.ModePreview
	}
	f.runs[id] = tasks.RunView{ID: id, Kind: kind, Mode: mode, State: tasks.StateQueued}
	f.params[id] = req.Params
	return tasks.RunRef{ID: id}, nil
}

func (f *fakeCore) Get(_ context.Context, id tasks.RunID) (tasks.RunView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.runs[id]
	if !ok {
		return v, tasks.ErrRunNotFound
	}
	return v, nil
}

func (f *fakeCore) ApprovePlan(_ context.Context, id tasks.RunID, a tasks.ApproveRequest) (tasks.RunRef, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	plan, ok := f.runs[id]
	if !ok {
		return tasks.RunRef{}, tasks.ErrRunNotFound
	}
	if _, done := f.approved[id]; done {
		return tasks.RunRef{}, tasks.ErrPlanDecided
	}
	in := map[string]bool{}
	for _, r := range f.rows[id] {
		in[r.ID[len(repairs.NativePlanRowPrefix):]] = true
	}
	for _, r := range a.Rows {
		if !in[r] {
			return tasks.RunRef{}, tasks.ErrRowNotInPlan
		}
	}
	f.approved[id] = a.Rows
	aid := f.newID()
	f.runs[aid] = tasks.RunView{ID: aid, Kind: plan.Kind, Mode: tasks.ModeLive, State: tasks.StateQueued, PlanRef: id}
	return tasks.RunRef{ID: aid}, nil
}

func (f *fakeCore) Rows(_ context.Context, id tasks.RunID) iter.Seq2[tasks.Row, error] {
	f.mu.Lock()
	rows := f.rows[id]
	f.mu.Unlock()
	return func(yield func(tasks.Row, error) bool) {
		if f.rowsErr != nil {
			yield(tasks.Row{}, f.rowsErr)
			return
		}
		for _, r := range rows {
			if !yield(r, nil) {
				return
			}
		}
	}
}

func (f *fakeCore) Marks(_ context.Context, id tasks.RunID) iter.Seq2[string, error] {
	f.mu.Lock()
	marks := f.marks[id]
	f.mu.Unlock()
	return func(yield func(string, error) bool) {
		for _, m := range marks {
			if !yield(m, nil) {
				return
			}
		}
	}
}

func (f *fakeCore) Outcomes(_ context.Context, id tasks.RunID) iter.Seq2[repairs.RowResult, error] {
	f.mu.Lock()
	outcomes := f.outcomes[id]
	f.mu.Unlock()
	return func(yield func(repairs.RowResult, error) bool) {
		for _, r := range outcomes {
			if !yield(r, nil) {
				return
			}
		}
	}
}

func (f *fakeCore) Params(_ context.Context, id tasks.RunID) (json.RawMessage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.params[id]
	if !ok {
		return nil, tasks.ErrRunNotFound
	}
	return p, nil
}

// finish ends run id in state st with marks applied.
func (f *fakeCore) finish(id tasks.RunID, st tasks.RunState, marks ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v := f.runs[id]
	v.State, v.Finished = st, time.Date(2026, 12, 6, 11, 0, 0, 0, time.UTC)
	f.runs[id] = v
	f.marks[id] = marks
}

func setupCore(t *testing.T) (*gin.Engine, *Handler, *fakeCore, *fakeSettings, tasks.RunID) {
	t.Helper()
	reg := repairs.NewRegistry()
	require.NoError(t, reg.Register(stubFixer{id: coreFixer, group: repairs.GroupVersions, rank: 1}))
	require.NoError(t, reg.Register(stubFixer{id: "other", group: repairs.GroupDuplicates, rank: 1}))
	core := newFakeCore()
	plan := core.addPlan(t, coreFixer, planRows(10))
	ops := newFakeSettings(map[string]string{repairs.LastPlanKey(coreFixer): string(plan)})
	h := New(reg, core, ops)
	r := gin.New()
	r.Use(callerWith(&database.User{ID: "u-editor", Username: "editor"}, auth.PermLibraryEditMetadata))
	g := r.Group("/api/v1")
	g.GET("/repairs", h.ListFixers)
	g.POST("/repairs/:fixer/plan", h.StartPlan)
	g.GET("/repairs/:fixer/plan/:op_id/rows", h.ListPlanRows)
	g.POST("/repairs/:fixer/apply", h.StartApply)
	g.POST("/repairs/:fixer/owner-apply", h.OwnerApply)
	return r, h, core, ops, plan
}

func TestCoreLane_StartPlanStartsAPreviewRun(t *testing.T) {
	r, _, core, ops, _ := setupCore(t)
	w := do(r, http.MethodPost, "/api/v1/repairs/"+coreFixer+"/plan", `{"limit":5}`)
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	got := data[StartedResponse](t, w)
	require.Equal(t, repairs.PlanOpID, got.DefID)
	v, err := core.Get(context.Background(), tasks.RunID(got.OperationID))
	require.NoError(t, err)
	require.Equal(t, coreKind(coreFixer), v.Kind)
	require.Equal(t, tasks.ModePreview, v.Mode)
	require.JSONEq(t, `{"limit":5}`, string(core.params[v.ID]))
	require.Equal(t, got.OperationID, ops.settings[repairs.LastPlanKey(coreFixer)])
}

func TestCoreLane_RowsPageThePlanRun(t *testing.T) {
	r, _, core, _, plan := setupCore(t)
	w := do(r, http.MethodGet, "/api/v1/repairs/"+coreFixer+"/plan/"+string(plan)+"/rows?filter=applicable&limit=3", "")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	page := data[repairs.RowsPage](t, w)
	require.Equal(t, 8, page.Total) // 10 rows, every fourth skipped
	require.Equal(t, 8, page.Applicable)
	require.Equal(t, map[string]int{repairs.SkipITunes: 2}, page.SkippedByKind)
	require.Len(t, page.Rows, 3)
	require.Equal(t, "vg-000", page.Rows[0].RowID)

	// Another fixer's plan, a run that is not a plan, and an unfinished plan.
	w = do(r, http.MethodGet, "/api/v1/repairs/other/plan/"+string(plan)+"/rows", "")
	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	live, _ := core.Start(context.Background(), coreKind(coreFixer), tasks.StartRequest{Mode: tasks.ModeRequestLive})
	w = do(r, http.MethodGet, "/api/v1/repairs/"+coreFixer+"/plan/"+string(live.ID)+"/rows", "")
	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	queued, _ := core.Start(context.Background(), coreKind(coreFixer), tasks.StartRequest{Mode: tasks.ModeRequestPreview})
	w = do(r, http.MethodGet, "/api/v1/repairs/"+coreFixer+"/plan/"+string(queued.ID)+"/rows", "")
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	w = do(r, http.MethodGet, "/api/v1/repairs/"+coreFixer+"/plan/run-none/rows", "")
	require.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
}

func TestCoreLane_ApplyApprovesThePlanAndRefreshesTheTrial(t *testing.T) {
	r, h, core, ops, plan := setupCore(t)
	body := `{"plan_op_id":"` + string(plan) + `","row_ids":["vg-000","vg-001"],"dry_run":false}`
	w := do(r, http.MethodPost, "/api/v1/repairs/"+coreFixer+"/apply", body)
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	got := data[StartedResponse](t, w)
	require.Equal(t, repairs.ApplyOpID, got.DefID)
	require.Equal(t, []string{"vg-000", "vg-001"}, core.approved[plan])
	apply := tasks.RunID(got.OperationID)
	require.Equal(t, plan, core.runs[apply].PlanRef)
	require.Equal(t, got.OperationID, ops.settings[repairs.LastApplyKey(coreFixer)])

	// The fresh trial: a preview with the plan's params, now the last plan.
	replan := tasks.RunID(ops.settings[repairs.LastPlanKey(coreFixer)])
	require.NotEqual(t, plan, replan)
	require.Equal(t, tasks.ModePreview, core.runs[replan].Mode)
	require.JSONEq(t, `{"limit":3}`, string(core.params[replan]))

	// A second apply of the same trial is a conflict the lane re-runs.
	w = do(r, http.MethodPost, "/api/v1/repairs/"+coreFixer+"/apply", body)
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), PlanNeedsRerunCode)

	// The result: vg-000 applied, vg-001 refused by the re-evaluation.
	core.finish(apply, tasks.StateSucceeded, "vg-000")
	res, ok := h.CoreApplyResult(context.Background(), string(apply))
	require.True(t, ok)
	require.Equal(t, string(plan), res.PlanOpID)
	require.Equal(t, string(replan), res.ReplanOpID)
	require.Equal(t, map[string]int{repairs.OutcomeApplied: 1, repairs.OutcomeChangedSincePlan: 1}, res.ByOutcome)
	require.Equal(t, []repairs.RowResult{{RowID: "vg-000", Outcome: repairs.OutcomeApplied},
		{RowID: "vg-001", Outcome: repairs.OutcomeChangedSincePlan}}, res.Rows)
	_, ok = h.CoreApplyResult(context.Background(), string(plan))
	require.False(t, ok, "a plan run has no apply result")

	// GET /repairs: the refresh is the last plan, flagged as one; the apply
	// carries its outcomes.
	w = do(r, http.MethodGet, "/api/v1/repairs", "")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	list := data[struct {
		Fixers []FixerInfo `json:"fixers"`
	}](t, w)
	var info FixerInfo
	for _, f := range list.Fixers {
		if f.ID == coreFixer {
			info = f
		}
	}
	require.NotNil(t, info.LastPlan)
	require.Equal(t, string(replan), info.LastPlan.OperationID)
	require.True(t, info.LastPlan.AfterApply)
	require.Equal(t, "queued", info.LastPlan.Status)
	require.NotNil(t, info.LastApply)
	require.Equal(t, "completed", info.LastApply.Status)
	require.Equal(t, map[string]int{repairs.OutcomeApplied: 1, repairs.OutcomeChangedSincePlan: 1}, info.LastApply.ByOutcome)
}

// A row whose repair failed is reported as failed with its reason, not as
// changed since the plan, and an applied row's mark wins over what an earlier
// attempt of the run recorded for it.
func TestCoreLane_ApplyReportsWhyARowWasNotApplied(t *testing.T) {
	r, h, core, ops, plan := setupCore(t)
	w := do(r, http.MethodPost, "/api/v1/repairs/"+coreFixer+"/apply",
		`{"plan_op_id":"`+string(plan)+`","row_ids":["vg-000","vg-001","vg-002","vg-004"],"dry_run":false}`)
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	apply := tasks.RunID(data[StartedResponse](t, w).OperationID)
	core.finish(apply, tasks.StateSucceeded, "vg-000")
	core.outcomes[apply] = []repairs.RowResult{
		{RowID: "vg-000", Outcome: repairs.OutcomeFailed, Error: "first attempt"},
		{RowID: "vg-001", Outcome: repairs.OutcomeFailed, Error: "permission denied"},
		{RowID: "vg-002", Outcome: repairs.OutcomePartial, Error: "after 1 step"},
	}
	want := []repairs.RowResult{
		{RowID: "vg-000", Outcome: repairs.OutcomeApplied},
		{RowID: "vg-001", Outcome: repairs.OutcomeFailed, Error: "permission denied"},
		{RowID: "vg-002", Outcome: repairs.OutcomePartial, Error: "after 1 step"},
		{RowID: "vg-004", Outcome: repairs.OutcomeChangedSincePlan},
	}
	res, ok := h.CoreApplyResult(context.Background(), string(apply))
	require.True(t, ok)
	require.Equal(t, want, res.Rows)
	require.Equal(t, []int{1, 1, 1, 1}, []int{res.Applied, res.Failed, res.Partial, res.ChangedSincePlan})

	// Once a later apply replaced the record of what was asked for, the result
	// still names the rows the run said something about.
	delete(ops.settings, NativeApplyKey(coreFixer))
	res, ok = h.CoreApplyResult(context.Background(), string(apply))
	require.True(t, ok)
	require.Equal(t, want[:3], res.Rows)
}

func TestCoreLane_ApplyRefusals(t *testing.T) {
	r, _, _, _, plan := setupCore(t)
	for name, c := range map[string]struct {
		body string
		want int
	}{
		"dry run omitted":  {`{"plan_op_id":"` + string(plan) + `","row_ids":["vg-000"]}`, http.StatusBadRequest},
		"dry run":          {`{"plan_op_id":"` + string(plan) + `","row_ids":["vg-000"],"dry_run":true}`, http.StatusBadRequest},
		"row not in plan":  {`{"plan_op_id":"` + string(plan) + `","row_ids":["nope"],"dry_run":false}`, http.StatusBadRequest},
		"unknown plan run": {`{"plan_op_id":"run-none","row_ids":["vg-000"],"dry_run":false}`, http.StatusNotFound},
	} {
		w := do(r, http.MethodPost, "/api/v1/repairs/"+coreFixer+"/apply", c.body)
		require.Equal(t, c.want, w.Code, "%s: %s", name, w.Body.String())
	}
}

func TestCoreLane_LastCompletedPlanFollowsASucceededPlan(t *testing.T) {
	r, _, _, ops, plan := setupCore(t)
	w := do(r, http.MethodGet, "/api/v1/repairs", "")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, string(plan), ops.settings[repairs.LastCompletedPlanKey(coreFixer)])
	list := data[struct {
		Fixers []FixerInfo `json:"fixers"`
	}](t, w)
	for _, f := range list.Fixers {
		if f.ID != coreFixer {
			continue
		}
		require.NotNil(t, f.LastCompletedPlan)
		require.Equal(t, 10, *f.LastCompletedPlan.Total)
		require.Equal(t, 8, *f.LastCompletedPlan.Applicable)
	}
}

// CoreApplyResult is the package CoreApplyResult for run id, read as the
// caller may read it.
func (h *Handler) CoreApplyResult(ctx context.Context, id string) (*repairs.ApplyResult, bool) {
	if h.core == nil || !corerun.PlainID(id) {
		return nil, false
	}
	v, err := h.core.Get(ctx, tasks.RunID(id))
	if err != nil {
		return nil, false
	}
	return CoreApplyResult(ctx, h.core, h.settings, v)
}
