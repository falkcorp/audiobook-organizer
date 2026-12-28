// file: internal/server/handlers/repairs/handler_test.go
// guid: 8e3f6b21-7c94-4a0d-9b52-2d1a8e5c7f36

package repairs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	dbtest "github.com/falkcorp/audiobook-organizer/internal/books/store/storetest"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

func init() { gin.SetMode(gin.TestMode) }

// stubFixer is a fixer with no plan rows. Its group, rank and apiOnly are
// the repairs.Meta it reports; left zero, it sorts after every real group,
// alphabetically by id.
type stubFixer struct {
	id      string
	group   repairs.GroupID
	rank    int
	apiOnly string
}

func (f stubFixer) ID() string          { return f.id }
func (f stubFixer) Title() string       { return "Stub " + f.id }
func (f stubFixer) Description() string { return "stub fixer" }
func (f stubFixer) Meta() repairs.Meta {
	return repairs.Meta{Group: f.group, Rank: f.rank, Summary: "Stub summary of " + f.id, APIOnly: f.apiOnly}
}
func (f stubFixer) Plan(context.Context, json.RawMessage, repairs.Reporter) ([]repairs.Row, error) {
	return nil, nil
}
func (f stubFixer) Replan(_ context.Context, _ json.RawMessage, r repairs.Row, _ repairs.Reporter) (repairs.Row, error) {
	return r, nil
}
func (f stubFixer) Apply(context.Context, *repairs.Writer, repairs.Row) error { return nil }

type enqueued struct {
	defID  string
	params json.RawMessage
	// actor is the opsregistry.WithActor user the op was enqueued for, and
	// actorMethod its opsregistry.WithActorAuthMethod.
	actor       string
	actorMethod string
	// ownerApply is whether the op carries opsregistry.WithOwnerApply, the mark
	// repairs.apply's owner grant is redeemed under.
	ownerApply bool
}

type fakeEnqueuer struct {
	mu    sync.Mutex
	calls []enqueued
	// fixedID, when set, is returned instead of a new id (registry dedupe).
	fixedID string
}

func (e *fakeEnqueuer) EnqueueOp(_ context.Context, defID string, params any, opts ...opsregistry.EnqueueOption) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	data, err := json.Marshal(params)
	if err != nil {
		return "", err
	}
	var eo opsregistry.EnqueueOptions
	for _, o := range opts {
		o(&eo)
	}
	e.calls = append(e.calls, enqueued{defID: defID, params: data, actor: eo.ActorUserID, actorMethod: eo.ActorAuthMethod, ownerApply: eo.OwnerApply})
	if e.fixedID != "" {
		return e.fixedID, nil
	}
	return fmt.Sprintf("op-new-%d", len(e.calls)), nil
}

type fakeOps struct {
	// MemOpRows makes the fake an OpRowStore: plan rows live beside the op rows.
	*dbtest.MemOpRows
	mu       sync.Mutex
	rows     map[string]*database.OperationV2Row
	settings map[string]string
	// scanErr and getRowsErr, when set, make the plan-row reads fail the way a
	// store that cannot read answers (an I/O error, not damaged data).
	scanErr, getRowsErr error
}

func (o *fakeOps) ScanOpRowIndex(opID string, fn func(rowID string, index []byte) error) error {
	if o.scanErr != nil {
		return o.scanErr
	}
	return o.MemOpRows.ScanOpRowIndex(opID, fn)
}

func (o *fakeOps) GetOpRows(opID string, rowIDs []string) ([][]byte, error) {
	if o.getRowsErr != nil {
		return nil, o.getRowsErr
	}
	return o.MemOpRows.GetOpRows(opID, rowIDs)
}

func (o *fakeOps) GetOperationV2(id string) (*database.OperationV2Row, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.rows[id], nil
}
func (o *fakeOps) ListActiveOperationsV2() ([]database.OperationV2Row, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	var out []database.OperationV2Row
	for _, r := range o.rows {
		if r.Status == "queued" || r.Status == "running" {
			out = append(out, *r)
		}
	}
	return out, nil
}
func (o *fakeOps) GetSetting(key string) (*database.Setting, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	v, ok := o.settings[key]
	if !ok {
		return nil, database.ErrSettingNotFound
	}
	return &database.Setting{Key: key, Value: v}, nil
}
func (o *fakeOps) SetSetting(key, value, _ string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.settings[key] = value
	return nil
}

func planRows(n int) []repairs.Row {
	rows := make([]repairs.Row, 0, n)
	for i := range n {
		r := repairs.Row{RowID: fmt.Sprintf("vg-%03d", i), BookIDs: []string{fmt.Sprintf("b%03d", i)},
			Title: fmt.Sprintf("Book %d", i), Reason: "two primaries", Risk: repairs.RiskLow, Fingerprint: "fp"}
		if i%4 == 3 {
			r.Skipped, r.SkipReason = repairs.SkipITunes, "hands-off"
		}
		rows = append(rows, r)
	}
	return rows
}

// addPlan stores a completed repairs.plan op the way the plan op does: its rows
// beside the op (repairs.SavePlan), its summary as the op result.
func (o *fakeOps) addPlan(t *testing.T, opID, fixerID string, queued time.Time, rows []repairs.Row) {
	t.Helper()
	res := &repairs.PlanResult{FixerID: fixerID, PlannedAt: time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC),
		Total: len(rows), SkippedByKind: map[string]int{}, Rows: rows}
	for _, r := range rows {
		if r.Applicable() {
			res.Applicable++
		} else {
			res.SkippedByKind[r.Skipped]++
		}
	}
	require.NoError(t, repairs.SavePlan(o, opID, res))
	data, err := json.Marshal(res)
	require.NoError(t, err)
	s := string(data)
	o.mu.Lock()
	defer o.mu.Unlock()
	o.rows[opID] = &database.OperationV2Row{ID: opID, DefID: repairs.PlanOpID, Status: "completed", QueuedAt: queued,
		Params: `{"fixer_id":"` + fixerID + `"}`, ResultData: &s}
}

func newFakeOps(settings map[string]string) *fakeOps {
	return &fakeOps{MemOpRows: dbtest.NewMemOpRows(), rows: map[string]*database.OperationV2Row{}, settings: settings}
}

func setup(t *testing.T) (*gin.Engine, *fakeEnqueuer, *fakeOps) {
	t.Helper()
	reg := repairs.NewRegistry()
	require.NoError(t, reg.Register(stubFixer{id: "version-group-primary-repair", group: repairs.GroupVersions, rank: 1}))
	require.NoError(t, reg.Register(stubFixer{id: "other", group: repairs.GroupDuplicates, rank: 1}))
	enq := &fakeEnqueuer{}
	queued := time.Date(2026, 9, 27, 11, 0, 0, 0, time.UTC)
	ops := newFakeOps(map[string]string{
		"repairs_last_plan_op:version-group-primary-repair": "op-plan",
		"repairs_last_plan_op:other":                        "op-running",
	})
	ops.addPlan(t, "op-plan", "version-group-primary-repair", queued, planRows(10))
	ops.addPlan(t, "op-old-plan", "version-group-primary-repair", queued.Add(-time.Hour), planRows(1))
	ops.rows["op-running"] = &database.OperationV2Row{ID: "op-running", DefID: repairs.PlanOpID, Status: "running",
		QueuedAt: queued.Add(-2 * time.Hour), Params: `{"fixer_id":"other"}`}
	ops.rows["op-scan"] = &database.OperationV2Row{ID: "op-scan", DefID: "library.scan", Status: "completed", QueuedAt: queued}
	h := New(reg, enq, ops)
	r := gin.New()
	r.Use(callerWith(&database.User{ID: "u-editor", Username: "editor"}, auth.PermLibraryEditMetadata))
	g := r.Group("/api/v1")
	g.GET("/repairs", h.ListFixers)
	g.POST("/repairs/:fixer/plan", h.StartPlan)
	g.GET("/repairs/:fixer/plan/:op_id/rows", h.ListPlanRows)
	g.POST("/repairs/:fixer/apply", h.StartApply)
	return r, enq, ops
}

// callerWith stands in for the auth middleware: it binds user (nil: none)
// and the permission set perms to the request.
func callerWith(user *database.User, perms ...auth.Permission) gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx := auth.WithPermissions(auth.WithUser(c.Request.Context(), user), perms)
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	}
}

func do(r *gin.Engine, method, path, body string) *httptest.ResponseRecorder {
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, path, nil)
	} else {
		req = httptest.NewRequest(method, path, bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, asOwner(req))
	return w
}

func data[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	var env struct {
		Data T `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &env), w.Body.String())
	return env.Data
}

func TestListFixers_WithLastPlanSummary(t *testing.T) {
	r, _, _ := setup(t)
	w := do(r, http.MethodGet, "/api/v1/repairs", "")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	got := data[struct {
		Fixers []FixerInfo `json:"fixers"`
	}](t, w)
	require.Len(t, got.Fixers, 2)
	require.Equal(t, "other", got.Fixers[0].ID)
	require.Equal(t, "op-running", got.Fixers[0].LastPlan.OperationID)
	require.Nil(t, got.Fixers[0].LastPlan.Total)
	vg := got.Fixers[1]
	require.Equal(t, "version-group-primary-repair", vg.ID)
	require.Equal(t, "op-plan", vg.LastPlan.OperationID, "the newest plan")
	require.Equal(t, 10, *vg.LastPlan.Total)
	require.Equal(t, 8, *vg.LastPlan.Applicable)
	require.Equal(t, map[string]int{repairs.SkipITunes: 2}, vg.LastPlan.SkippedByKind)
	require.Nil(t, vg.LastApply)
}

// last_plan moves when a plan is ENQUEUED, so a refresh an apply started (and a
// failed or dropped one) hides the trial the reviewer was working from;
// last_completed_plan, moved by the plan op when it has stored all its rows,
// still names it. after_apply says which plans the server started itself.
func TestListFixers_LastCompletedPlanSurvivesANewerQueuedRefresh(t *testing.T) {
	r, _, ops := setup(t)
	ops.settings["repairs_last_plan_op:version-group-primary-repair"] = "op-refresh"
	ops.settings["repairs_last_completed_plan_op:version-group-primary-repair"] = "op-plan"
	ops.rows["op-refresh"] = &database.OperationV2Row{ID: "op-refresh", DefID: repairs.PlanOpID, Status: "queued",
		QueuedAt: time.Date(2026, 9, 27, 13, 0, 0, 0, time.UTC),
		Params:   `{"fixer_id":"version-group-primary-repair","after_apply_op_id":"op-apply-1"}`}

	w := do(r, http.MethodGet, "/api/v1/repairs", "")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	got := data[struct {
		Fixers []FixerInfo `json:"fixers"`
	}](t, w)
	vg := got.Fixers[1]
	require.Equal(t, "version-group-primary-repair", vg.ID)
	require.Equal(t, "op-refresh", vg.LastPlan.OperationID, "the newest plan is the queued refresh")
	require.True(t, vg.LastPlan.AfterApply)
	require.Nil(t, vg.LastPlan.Total, "it has no summary yet")
	require.NotNil(t, vg.LastCompletedPlan)
	require.Equal(t, "op-plan", vg.LastCompletedPlan.OperationID, "the trial the reviewer was reading")
	require.Equal(t, "completed", vg.LastCompletedPlan.Status)
	require.False(t, vg.LastCompletedPlan.AfterApply, "a plan the reviewer asked for")
	require.Equal(t, 10, *vg.LastCompletedPlan.Total)

	// A fixer whose completed pointer was never written lists none, and the key
	// is left off the wire rather than sent null.
	other := got.Fixers[0]
	require.Equal(t, "other", other.ID)
	require.Nil(t, other.LastCompletedPlan)
	var raw struct {
		Data struct {
			Fixers []map[string]json.RawMessage `json:"fixers"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &raw))
	require.NotContains(t, raw.Data.Fixers[0], "last_completed_plan")
	require.Contains(t, raw.Data.Fixers[1], "last_completed_plan")
}

// GET /repairs lists the fixers in the lane's display order (group, then rank,
// then id) and carries what the lane needs to render it: the group id and its
// header text, the rank, the rail summary and, for a fixer whose plan the lane
// cannot start, the reason. The lane renders this order as is.
func TestListFixers_GroupedOrderSummaryAndAPIOnly(t *testing.T) {
	reg := repairs.NewRegistry()
	for _, f := range []stubFixer{
		{id: "harley", group: repairs.GroupImports, rank: 2, apiOnly: "Needs an export file."},
		{id: "joker", group: repairs.GroupTitles, rank: 2},
		{id: "bane", group: repairs.GroupDuplicates, rank: 1},
		{id: "penguin", group: repairs.GroupTitles, rank: 1},
	} {
		require.NoError(t, reg.Register(f))
	}
	r := gin.New()
	r.Use(callerWith(&database.User{ID: "u-editor", Username: "editor"}, auth.PermLibraryEditMetadata))
	r.GET("/api/v1/repairs", New(reg, &fakeEnqueuer{}, newFakeOps(nil)).ListFixers)

	w := do(r, http.MethodGet, "/api/v1/repairs", "")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	got := data[struct {
		Fixers []FixerInfo `json:"fixers"`
	}](t, w).Fixers
	var ids []string
	for _, f := range got {
		ids = append(ids, f.ID)
	}
	require.Equal(t, []string{"bane", "penguin", "joker", "harley"}, ids)

	require.Equal(t, repairs.GroupDuplicates, got[0].Group)
	require.Equal(t, "Duplicates & split books", got[0].GroupTitle)
	require.Equal(t, 1, got[0].Rank)
	require.Equal(t, "Stub summary of bane", got[0].Summary)
	require.Equal(t, "stub fixer", got[0].Description, "the long description stays for the header")
	require.Empty(t, got[0].APIOnlyReason)
	require.Equal(t, "Titles", got[2].GroupTitle)
	require.Equal(t, "Imports & one-shot tools", got[3].GroupTitle)
	require.Equal(t, "Needs an export file.", got[3].APIOnlyReason)

	// The wire names the lane reads.
	var raw struct {
		Data struct {
			Fixers []map[string]any `json:"fixers"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &raw))
	for _, key := range []string{"summary", "group", "group_title", "rank"} {
		require.Contains(t, raw.Data.Fixers[0], key)
	}
	require.NotContains(t, raw.Data.Fixers[0], "api_only_reason", "omitted when the fixer plans with no params")
	require.Contains(t, raw.Data.Fixers[3], "api_only_reason")
}

func TestEnqueue_RecordsLastRunAndReportsDedupe(t *testing.T) {
	r, enq, ops := setup(t)
	w := do(r, http.MethodPost, "/api/v1/repairs/version-group-primary-repair/apply",
		`{"plan_op_id":"op-plan","row_ids":["vg-000"],"dry_run":false}`)
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	require.False(t, data[StartedResponse](t, w).Deduped)
	require.Equal(t, "op-new-1", ops.settings["repairs_last_apply_op:version-group-primary-repair"])
	require.Len(t, enq.calls, 1)

	// The registry answers an identical request with the run already queued.
	ops.rows["op-new-1"] = &database.OperationV2Row{ID: "op-new-1", DefID: repairs.ApplyOpID, Status: "running",
		Params: `{"fixer_id":"version-group-primary-repair"}`}
	enq.fixedID = "op-new-1"
	w = do(r, http.MethodPost, "/api/v1/repairs/version-group-primary-repair/apply",
		`{"plan_op_id":"op-plan","row_ids":["vg-000"],"dry_run":false}`)
	require.Equal(t, http.StatusAccepted, w.Code)
	got := data[StartedResponse](t, w)
	require.True(t, got.Deduped)
	require.Equal(t, "running", got.Status)

	w = do(r, http.MethodGet, "/api/v1/repairs", "")
	fixers := data[struct {
		Fixers []FixerInfo `json:"fixers"`
	}](t, w).Fixers
	require.Equal(t, "op-new-1", fixers[1].LastApply.OperationID)
	require.Equal(t, "running", fixers[1].LastApply.Status)
}

func TestStartPlan(t *testing.T) {
	r, enq, _ := setup(t)
	w := do(r, http.MethodPost, "/api/v1/repairs/version-group-primary-repair/plan", `{"group_ids":["vg-1"]}`)
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	got := data[StartedResponse](t, w)
	require.Equal(t, "op-new-1", got.OperationID)
	require.Equal(t, repairs.PlanOpID, got.DefID)
	require.Len(t, enq.calls, 1)
	require.Equal(t, repairs.PlanOpID, enq.calls[0].defID)
	require.JSONEq(t, `{"fixer_id":"version-group-primary-repair","params":{"group_ids":["vg-1"]}}`, string(enq.calls[0].params))

	w = do(r, http.MethodPost, "/api/v1/repairs/version-group-primary-repair/plan", "")
	require.Equal(t, http.StatusAccepted, w.Code, "no body plans the whole library")

	require.Equal(t, http.StatusNotFound, do(r, http.MethodPost, "/api/v1/repairs/nope/plan", "").Code)
	require.Equal(t, http.StatusBadRequest, do(r, http.MethodPost, "/api/v1/repairs/other/plan", `[1,2]`).Code)
	require.Len(t, enq.calls, 2)
}

func TestListPlanRows_Pages(t *testing.T) {
	r, _, _ := setup(t)
	w := do(r, http.MethodGet, "/api/v1/repairs/version-group-primary-repair/plan/op-plan/rows?offset=2&limit=3", "")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	page := data[repairs.RowsPage](t, w)
	require.Equal(t, 10, page.Total)
	require.Equal(t, 8, page.Applicable)
	require.Equal(t, 2, page.Offset)
	require.Equal(t, 3, page.Limit)
	require.Len(t, page.Rows, 3)
	require.Equal(t, "vg-002", page.Rows[0].RowID)
	require.Equal(t, repairs.SkipITunes, page.Rows[1].Skipped)

	w = do(r, http.MethodGet, "/api/v1/repairs/version-group-primary-repair/plan/op-plan/rows?filter=skipped", "")
	page = data[repairs.RowsPage](t, w)
	require.Equal(t, 2, page.Total)
	require.Equal(t, DefaultLimit, page.Limit)

	w = do(r, http.MethodGet, "/api/v1/repairs/version-group-primary-repair/plan/op-plan/rows?limit=100000", "")
	require.Equal(t, MaxLimit, data[repairs.RowsPage](t, w).Limit, "limit is clamped")

	w = do(r, http.MethodGet, "/api/v1/repairs/version-group-primary-repair/plan/op-plan/rows?offset=50", "")
	page = data[repairs.RowsPage](t, w)
	require.NotNil(t, page.Rows)
	require.Empty(t, page.Rows)
}

// A plan stored the old way (rows inside the op result) is a 409 that says to
// run it again, on the rows route and on apply alike; a store that cannot keep
// plan rows is a 503.
func TestPlanStoredTheOldWayIsAConflict(t *testing.T) {
	r, _, ops := setup(t)
	legacy := `{"fixer_id":"version-group-primary-repair","total":1,"applicable":1,"skipped_by_kind":{},"rows":[{"row_id":"r","book_ids":["b"]}]}`
	ops.rows["op-legacy"] = &database.OperationV2Row{ID: "op-legacy", DefID: repairs.PlanOpID, Status: "completed", ResultData: &legacy}
	w := do(r, http.MethodGet, "/api/v1/repairs/version-group-primary-repair/plan/op-legacy/rows", "")
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), "run the plan again")
	require.Contains(t, w.Body.String(), `"code":"`+PlanNeedsRerunCode+`"`, "the lane keys its Run plan again button on this code")
	w = do(r, http.MethodPost, "/api/v1/repairs/version-group-primary-repair/apply", `{"plan_op_id":"op-legacy","row_ids":["r"]}`)
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), `"code":"`+PlanNeedsRerunCode+`"`)
}

// A refresh an apply started retires the refresh before it (repairs.PrunePlan):
// an old tab still holding the pruned plan's id is told to run the trial again,
// on the rows route and on apply alike, not shown an empty list or left with an
// apply that fails later in the op.
func TestPrunedPlanIsAConflictThatAsksForARerun(t *testing.T) {
	r, enq, ops := setup(t)
	require.NoError(t, repairs.PrunePlan(ops, "op-plan"))

	w := do(r, http.MethodGet, "/api/v1/repairs/version-group-primary-repair/plan/op-plan/rows", "")
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), "re-run the trial")
	require.Contains(t, w.Body.String(), `"code":"`+PlanNeedsRerunCode+`"`)

	w = do(r, http.MethodPost, "/api/v1/repairs/version-group-primary-repair/apply",
		`{"plan_op_id":"op-plan","row_ids":["vg-000"],"dry_run":false}`)
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), `"code":"`+PlanNeedsRerunCode+`"`)
	require.Empty(t, enq.calls, "nothing was enqueued for a plan that cannot be read")
}

// damagePlanRows rewrites the stored rows of plan opID through edit, which is
// given each row's RowID (without repairs.PlanRowPrefix), index entry and body
// and returns what to store in their place (keep=false drops the row). The plan's summary op row is not touched,
// so its Total keeps saying how many rows the plan had.
func damagePlanRows(t *testing.T, ops *fakeOps, opID string, edit func(id string, index, data []byte) (newIndex, newData []byte, keep bool)) {
	t.Helper()
	var ids []string
	idx := map[string][]byte{}
	require.NoError(t, ops.ScanOpRowIndex(opID, func(id string, index []byte) error {
		ids = append(ids, id)
		idx[id] = append([]byte(nil), index...)
		return nil
	}))
	bodies, err := ops.GetOpRows(opID, ids)
	require.NoError(t, err)
	var kept []database.OpRow
	for i, id := range ids {
		ni, nd, keep := edit(strings.TrimPrefix(id, repairs.PlanRowPrefix), idx[id], bodies[i])
		if keep {
			kept = append(kept, database.OpRow{ID: id, Index: ni, Data: nd})
		}
	}
	require.NoError(t, ops.ReplaceOpRowsPrefix(opID, repairs.PlanRowPrefix, len(kept), func(i int) (database.OpRow, error) { return kept[i], nil }))
}

// A stored plan whose rows are not the plan its summary describes is the same
// answer as the old format: a 409 carrying PlanNeedsRerunCode, so the lane
// offers Run plan again (a plain 409 or a 500 offers only a Retry that re-reads
// the same damaged plan). Three damages: an index holding fewer rows than the
// summary's total, an index entry with the wrong number of fields, and a row
// body that does not decode.
func TestPlanRowsRoute_UnreadableStoredPlanAsksForARerun(t *testing.T) {
	const rowsPath = "/api/v1/repairs/version-group-primary-repair/plan/op-plan/rows"
	for name, edit := range map[string]func(id string, index, data []byte) ([]byte, []byte, bool){
		"fewer rows than the total": func(id string, index, data []byte) ([]byte, []byte, bool) {
			return index, data, id != "vg-004"
		},
		"three-field index entry": func(id string, index, data []byte) ([]byte, []byte, bool) {
			if id == "vg-004" {
				return []byte("moved\x00\x001"), data, true
			}
			return index, data, true
		},
		"undecodable row": func(id string, index, data []byte) ([]byte, []byte, bool) {
			if id == "vg-001" {
				return index, []byte("{not json"), true
			}
			return index, data, true
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, _, ops := setup(t)
			damagePlanRows(t, ops, "op-plan", edit)
			w := do(r, http.MethodGet, rowsPath+"?offset=0&limit=5", "")
			require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
			require.Contains(t, w.Body.String(), `"code":"`+PlanNeedsRerunCode+`"`)
			require.Contains(t, w.Body.String(), "run the plan again")
		})
	}
}

// A plan stored under bare row ids with the old summary marker (op_rows.v1, the
// layout before plan rows had their own namespace) is answered like the older
// formats: a 409 carrying PlanNeedsRerunCode, for the rows page and for an
// apply, so the lane offers Run plan again.
func TestPlanStoredUnderBareRowIDsAsksForARerun(t *testing.T) {
	r, _, ops := setup(t)
	v1 := `{"fixer_id":"version-group-primary-repair","total":1,"applicable":1,"skipped_by_kind":{},"row_store":"op_rows.v1"}`
	ops.rows["op-v1-plan"] = &database.OperationV2Row{ID: "op-v1-plan", DefID: repairs.PlanOpID, Status: "completed", ResultData: &v1}
	require.NoError(t, ops.ReplaceOpRowsPrefix("op-v1-plan", "vg-", 1, func(int) (database.OpRow, error) {
		return database.OpRow{ID: "vg-000", Index: []byte("ix"), Data: []byte(`{"row_id":"vg-000"}`)}, nil
	}))
	w := do(r, http.MethodGet, "/api/v1/repairs/version-group-primary-repair/plan/op-v1-plan/rows?offset=0&limit=5", "")
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), `"code":"`+PlanNeedsRerunCode+`"`)
	w = do(r, http.MethodPost, "/api/v1/repairs/version-group-primary-repair/apply", `{"plan_op_id":"op-v1-plan","row_ids":["vg-000"]}`)
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), `"code":"`+PlanNeedsRerunCode+`"`)
}

// A plan op whose stored summary is not a plan summary at all is the same 409
// and code: the plan cannot be read and running it again is the remedy (a 500
// would offer only a Retry that reads the same bytes).
func TestPlanSummaryThatDoesNotDecodeIsAConflict(t *testing.T) {
	r, _, ops := setup(t)
	bad := `"not json"`
	ops.rows["op-bad-summary"] = &database.OperationV2Row{ID: "op-bad-summary", DefID: repairs.PlanOpID, Status: "completed", ResultData: &bad}
	w := do(r, http.MethodGet, "/api/v1/repairs/version-group-primary-repair/plan/op-bad-summary/rows", "")
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), `"code":"`+PlanNeedsRerunCode+`"`)
	w = do(r, http.MethodPost, "/api/v1/repairs/version-group-primary-repair/apply", `{"plan_op_id":"op-bad-summary","row_ids":["r"]}`)
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), `"code":"`+PlanNeedsRerunCode+`"`)
}

// A store that cannot READ the rows (an I/O error) is a server fault, not a
// damaged plan: 500 and no rerun code, so the lane offers Retry, not "Run plan
// again" for a plan that is fine.
func TestPlanRowsRoute_StoreReadErrorIsA500NotARerun(t *testing.T) {
	const rowsPath = "/api/v1/repairs/version-group-primary-repair/plan/op-plan/rows?offset=0&limit=5"
	for name, set := range map[string]func(o *fakeOps){
		"index scan": func(o *fakeOps) { o.scanErr = errors.New("io") },
		"row read":   func(o *fakeOps) { o.getRowsErr = errors.New("io") },
	} {
		t.Run(name, func(t *testing.T) {
			r, _, ops := setup(t)
			set(ops)
			w := do(r, http.MethodGet, rowsPath, "")
			require.Equal(t, http.StatusInternalServerError, w.Code, w.Body.String())
			require.NotContains(t, w.Body.String(), PlanNeedsRerunCode)
		})
	}
}

// opsWithoutRows is an op store with no plan-row capability.
type opsWithoutRows struct{ OpStore }

func TestPlanRowsRoute_StoreWithoutRowCapabilityIs503(t *testing.T) {
	reg := repairs.NewRegistry()
	require.NoError(t, reg.Register(stubFixer{id: "other"}))
	h := New(reg, nil, opsWithoutRows{newFakeOps(map[string]string{})})
	r := gin.New()
	r.Use(callerWith(&database.User{ID: "u-editor", Username: "editor"}, auth.PermLibraryEditMetadata))
	r.GET("/api/v1/repairs/:fixer/plan/:op_id/rows", h.ListPlanRows)
	w := do(r, http.MethodGet, "/api/v1/repairs/other/plan/op-x/rows", "")
	require.Equal(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
}

func TestListPlanRows_Errors(t *testing.T) {
	r, _, _ := setup(t)
	base := "/api/v1/repairs/"
	cases := map[string]int{
		base + "nope/plan/op-plan/rows":                                           http.StatusNotFound,
		base + "version-group-primary-repair/plan/op-missing/rows":                http.StatusNotFound,
		base + "other/plan/op-running/rows":                                       http.StatusConflict,
		base + "other/plan/op-plan/rows":                                          http.StatusBadRequest,
		base + "version-group-primary-repair/plan/op-scan/rows":                   http.StatusBadRequest,
		base + "version-group-primary-repair/plan/op-plan/rows?limit=0":           http.StatusBadRequest,
		base + "version-group-primary-repair/plan/op-plan/rows?sort=bogus":        http.StatusBadRequest,
		base + "version-group-primary-repair/plan/op-plan/rows?sort=title&dir=up": http.StatusBadRequest,
		base + "version-group-primary-repair/plan/op-plan/rows?offset=-1":         http.StatusBadRequest,
		base + "version-group-primary-repair/plan/op-plan/rows?filter=x":          http.StatusBadRequest,
	}
	for path, want := range cases {
		require.Equal(t, want, do(r, http.MethodGet, path, "").Code, path)
	}
}

// An id the server does not register is a 404 on every route, with no
// operation enqueued and no panic. The three fixers the owner retired on
// 2026-11-05 are such ids now (nothing here special-cases them), so they are
// the examples, with one id that never existed beside them.
func TestUnregisteredFixerIDsAre404OnEveryRoute(t *testing.T) {
	r, enq, _ := setup(t)
	for _, id := range []string{
		"maintenance.normalize-letter-l-ordinals",
		"maintenance.relink-stale-series",
		"dedup.split-books",
		"never-existed",
	} {
		base := "/api/v1/repairs/" + id
		require.Equal(t, http.StatusNotFound, do(r, http.MethodPost, base+"/plan", "").Code, id)
		require.Equal(t, http.StatusNotFound, do(r, http.MethodPost, base+"/apply",
			`{"plan_op_id":"op-plan","row_ids":["x"]}`).Code, id)
		require.Equal(t, http.StatusNotFound, do(r, http.MethodGet, base+"/plan/op-plan/rows", "").Code, id)

		w := do(r, http.MethodGet, "/api/v1/repairs", "")
		for _, f := range data[struct {
			Fixers []FixerInfo `json:"fixers"`
		}](t, w).Fixers {
			require.NotEqual(t, id, f.ID)
		}
	}
	require.Empty(t, enq.calls, "an unregistered id never enqueues an operation")
}

func TestStartApply(t *testing.T) {
	r, enq, _ := setup(t)
	path := "/api/v1/repairs/version-group-primary-repair/apply"
	w := do(r, http.MethodPost, path, `{"plan_op_id":"op-plan","row_ids":["vg-000","vg-001"],"dry_run":false}`)
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	require.Equal(t, repairs.ApplyOpID, data[StartedResponse](t, w).DefID)
	require.Len(t, enq.calls, 1)
	require.JSONEq(t, `{"fixer_id":"version-group-primary-repair","plan_op_id":"op-plan","row_ids":["vg-000","vg-001"],"dry_run":false}`,
		string(enq.calls[0].params))

	// Omitted dry_run is a preview.
	w = do(r, http.MethodPost, path, `{"plan_op_id":"op-plan","row_ids":["vg-000"]}`)
	require.Equal(t, http.StatusAccepted, w.Code)
	require.JSONEq(t, `{"fixer_id":"version-group-primary-repair","plan_op_id":"op-plan","row_ids":["vg-000"],"dry_run":true}`,
		string(enq.calls[1].params))

	for body, want := range map[string]int{
		`{"plan_op_id":"op-plan","row_ids":[]}`:       http.StatusBadRequest,
		`{"row_ids":["vg-000"]}`:                      http.StatusBadRequest,
		`{"plan_op_id":"op-missing","row_ids":["x"]}`: http.StatusNotFound,
		`{"plan_op_id":"op-scan","row_ids":["x"]}`:    http.StatusBadRequest,
		`not json`: http.StatusBadRequest,
	} {
		require.Equal(t, want, do(r, http.MethodPost, path, body).Code, body)
	}
	require.Equal(t, http.StatusConflict,
		do(r, http.MethodPost, "/api/v1/repairs/other/apply", `{"plan_op_id":"op-running","row_ids":["x"]}`).Code)
	require.Equal(t, http.StatusBadRequest,
		do(r, http.MethodPost, "/api/v1/repairs/other/apply", `{"plan_op_id":"op-plan","row_ids":["x"]}`).Code,
		"a plan of another fixer")
	require.Len(t, enq.calls, 2, "no refused request enqueued anything")
}

func TestPlanAndApply_NoRegistryIs503(t *testing.T) {
	reg := repairs.NewRegistry()
	require.NoError(t, reg.Register(stubFixer{id: "x"}))
	h := New(reg, nil, newFakeOps(map[string]string{}))
	r := gin.New()
	r.Use(callerWith(&database.User{ID: "u-editor"}, auth.PermLibraryEditMetadata))
	r.POST("/repairs/:fixer/plan", h.StartPlan)
	r.POST("/repairs/:fixer/apply", h.StartApply)
	require.Equal(t, http.StatusServiceUnavailable, do(r, http.MethodPost, "/repairs/x/plan", "").Code)
	require.Equal(t, http.StatusServiceUnavailable, do(r, http.MethodPost, "/repairs/x/apply", `{"plan_op_id":"p","row_ids":["a"]}`).Code)
}

// scopedFixer is a stub fixer that needs settings.manage
// (repairs.PermissionScoped), like the missing-files fixer.
type scopedFixer struct{ stubFixer }

func (scopedFixer) RequiredPermissions() []auth.Permission {
	return []auth.Permission{auth.PermSettingsManage}
}

// TestFixerPermissions_ScopedFixerNeedsItsPermission: starting a plan, an
// apply or an owner-apply of a fixer that requires settings.manage is a 403
// for a caller holding only library.edit_metadata (nothing enqueued), a 401
// with no user, and goes through for a caller holding settings.manage. A
// fixer that declares nothing keeps the lane's library.edit_metadata.
func TestFixerPermissions_ScopedFixerNeedsItsPermission(t *testing.T) {
	editor := &database.User{ID: "u-editor", Username: "editor"}
	admin := &database.User{ID: "u-admin", Username: "admin"}
	serve := func(user *database.User, perms ...auth.Permission) (*gin.Engine, *fakeEnqueuer) {
		reg := repairs.NewRegistry()
		require.NoError(t, reg.Register(scopedFixer{stubFixer{id: "scoped"}}))
		require.NoError(t, reg.Register(stubFixer{id: "plain"}))
		enq := &fakeEnqueuer{}
		ops := newFakeOps(map[string]string{})
		ops.addPlan(t, "op-scoped-plan", "scoped", time.Time{}, planRows(2))
		h := New(reg, enq, ops)
		h.ownerEmail = func() string { return testOwnerEmail }
		r := gin.New()
		r.Use(callerWith(user, perms...))
		r.POST("/repairs/:fixer/plan", h.StartPlan)
		r.POST("/repairs/:fixer/apply", h.StartApply)
		r.POST("/repairs/:fixer/owner-apply", h.OwnerApply)
		return r, enq
	}
	applyBody := `{"plan_op_id":"op-scoped-plan","row_ids":["vg-000"]}`
	ownerBody := `{"plan_op_id":"op-scoped-plan","row_id":"vg-000"}`

	require.ElementsMatch(t, []auth.Permission{auth.PermSettingsManage}, repairs.RequiredPermissions(scopedFixer{}))
	require.ElementsMatch(t, []auth.Permission{auth.PermLibraryEditMetadata}, repairs.RequiredPermissions(stubFixer{}))

	r, enq := serve(editor, auth.PermLibraryEditMetadata)
	for path, body := range map[string]string{
		"/repairs/scoped/plan": "", "/repairs/scoped/apply": applyBody, "/repairs/scoped/owner-apply": ownerBody,
	} {
		w := do(r, http.MethodPost, path, body)
		require.Equal(t, http.StatusForbidden, w.Code, path+": "+w.Body.String())
		require.Contains(t, w.Body.String(), "permission denied: settings.manage", path)
	}
	require.Empty(t, enq.calls, "a refused caller enqueued nothing")
	w := do(r, http.MethodPost, "/repairs/plain/plan", "")
	require.Equal(t, http.StatusAccepted, w.Code, "a fixer that declares nothing keeps library.edit_metadata: "+w.Body.String())

	r, enq = serve(nil)
	require.Equal(t, http.StatusUnauthorized, do(r, http.MethodPost, "/repairs/scoped/plan", "").Code)
	require.Equal(t, http.StatusUnauthorized, do(r, http.MethodPost, "/repairs/plain/plan", "").Code,
		"the strict default check fails closed with no caller")
	require.Empty(t, enq.calls)

	r, enq = serve(admin, auth.PermLibraryEditMetadata, auth.PermSettingsManage)
	w = do(r, http.MethodPost, "/repairs/scoped/plan", "")
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	w = do(r, http.MethodPost, "/repairs/scoped/apply", applyBody)
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	require.Len(t, enq.calls, 2)
	// Owner-apply passes the permission and stops at the owner proof (this
	// caller is not the Cloudflare Access owner): a 403 for that reason, not
	// for the permission.
	w = do(r, http.MethodPost, "/repairs/scoped/owner-apply", ownerBody)
	require.Equal(t, http.StatusForbidden, w.Code)
	require.NotContains(t, w.Body.String(), "permission denied")

	// The server's check (WithPermissionCheck) replaces the strict one.
	allow := 0
	reg := repairs.NewRegistry()
	require.NoError(t, reg.Register(scopedFixer{stubFixer{id: "scoped"}}))
	enq2 := &fakeEnqueuer{}
	h := New(reg, enq2, newFakeOps(map[string]string{})).
		WithPermissionCheck(func(_ *gin.Context, p auth.Permission) bool { allow++; return p == auth.PermSettingsManage })
	r2 := gin.New()
	r2.POST("/repairs/:fixer/plan", h.StartPlan)
	require.Equal(t, http.StatusAccepted, do(r2, http.MethodPost, "/repairs/scoped/plan", "").Code)
	require.Equal(t, 1, allow)
}

// previewFixer only previews: it implements repairs.PlanOnly.
type previewFixer struct{ stubFixer }

func (previewFixer) PlanOnly() bool { return true }

// A PlanOnly fixer is listed as plan_only, and both apply routes refuse it
// with 409 without enqueueing anything. A planning run is still allowed.
func TestPlanOnlyFixer_ApplyRoutesRefuse(t *testing.T) {
	reg := repairs.NewRegistry()
	require.NoError(t, reg.Register(previewFixer{stubFixer{id: "previewer"}}))
	require.NoError(t, reg.Register(stubFixer{id: "writer"}))
	enq := &fakeEnqueuer{}
	ops := newFakeOps(map[string]string{})
	ops.addPlan(t, "op-plan", "previewer", time.Now(), planRows(3))
	h := New(reg, enq, ops)
	r := gin.New()
	r.Use(callerWith(&database.User{ID: "u-editor", Username: "editor"}, auth.PermLibraryEditMetadata))
	g := r.Group("/api/v1")
	g.GET("/repairs", h.ListFixers)
	g.POST("/repairs/:fixer/plan", h.StartPlan)
	g.POST("/repairs/:fixer/apply", h.StartApply)
	g.POST("/repairs/:fixer/owner-apply", h.OwnerApply)

	w := do(r, http.MethodGet, "/api/v1/repairs", "")
	require.Equal(t, http.StatusOK, w.Code)
	raw := data[struct {
		Fixers []map[string]any `json:"fixers"`
	}](t, w)
	byID := map[string]map[string]any{}
	for _, f := range raw.Fixers {
		byID[f["id"].(string)] = f
	}
	require.Equal(t, true, byID["previewer"]["plan_only"])
	_, has := byID["writer"]["plan_only"]
	require.False(t, has, "a fixer that applies carries no plan_only key")

	w = do(r, http.MethodPost, "/api/v1/repairs/previewer/apply", `{"plan_op_id":"op-plan","row_ids":["vg-000"],"dry_run":false}`)
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), "only previews")
	w = do(r, http.MethodPost, "/api/v1/repairs/previewer/owner-apply", `{"plan_op_id":"op-plan","row_id":"vg-000"}`)
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	require.Empty(t, enq.calls, "a refused apply enqueues nothing")

	w = do(r, http.MethodPost, "/api/v1/repairs/previewer/plan", "")
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	require.Len(t, enq.calls, 1)
	require.Equal(t, repairs.PlanOpID, enq.calls[0].defID)
}

// A legacy plan whose stored record is damaged (migration 66 leaves it alone)
// is the rerun 409 against a REAL store too, not a 500: the handler's
// OpStore here is Pebble, whose GetOperationV2 reports the damage.
func TestPlanRowsRoute_DamagedOperationRecordInRealStoreIsAConflict(t *testing.T) {
	dir := t.TempDir()
	st, err := database.NewPebbleStore(dir)
	require.NoError(t, err)
	require.NoError(t, st.Close())
	db, err := pebble.Open(dir, &pebble.Options{})
	require.NoError(t, err)
	torn := `{"ID":"op-torn","DefID":"` + repairs.PlanOpID + `","Status":"completed","QueuedAt":"garbage","ResultData":"{}"}`
	require.NoError(t, db.Set([]byte("opv2:op:op-torn"), []byte(torn), pebble.Sync))
	require.NoError(t, db.Close())
	st, err = database.NewPebbleStore(dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	_, err = st.GetOperationV2("op-torn")
	require.ErrorIs(t, err, database.ErrOpRecordUndecodable, "the torn record must be found under the operation's key")

	reg := repairs.NewRegistry()
	require.NoError(t, reg.Register(stubFixer{id: "version-group-primary-repair"}))
	h := New(reg, &fakeEnqueuer{}, st)
	r := gin.New()
	r.Use(callerWith(&database.User{ID: "u-editor", Username: "editor"}, auth.PermLibraryEditMetadata))
	g := r.Group("/api/v1")
	g.GET("/repairs/:fixer/plan/:op_id/rows", h.ListPlanRows)
	g.POST("/repairs/:fixer/apply", h.StartApply)

	w := do(r, http.MethodGet, "/api/v1/repairs/version-group-primary-repair/plan/op-torn/rows", "")
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), `"code":"`+PlanNeedsRerunCode+`"`)
	w = do(r, http.MethodPost, "/api/v1/repairs/version-group-primary-repair/apply", `{"plan_op_id":"op-torn","row_ids":["r"]}`)
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), `"code":"`+PlanNeedsRerunCode+`"`)
}

// Writes implements repairs.Fixer: it writes nothing.
func (stubFixer) Writes() []bookres.Resource { return nil }
