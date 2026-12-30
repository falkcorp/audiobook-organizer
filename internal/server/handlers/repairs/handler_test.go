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
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/mediacore/tasks"
)

func init() { gin.SetMode(gin.TestMode) }

// stubFixer is a fixer with no plan rows. Its group, rank and apiOnly are
// the repairs.Meta it reports; left zero, it sorts after every real group,
// alphabetically by id.
type stubFixer struct {
	id        string
	group     repairs.GroupID
	rank      int
	apiOnly   string
	inputForm repairs.InputForm
}

func (f stubFixer) ID() string          { return f.id }
func (f stubFixer) Title() string       { return "Stub " + f.id }
func (f stubFixer) Description() string { return "stub fixer" }
func (f stubFixer) Meta() repairs.Meta {
	return repairs.Meta{Group: f.group, Rank: f.rank, Summary: "Stub summary of " + f.id, APIOnly: f.apiOnly, InputForm: f.inputForm}
}
func (f stubFixer) Plan(context.Context, json.RawMessage, repairs.Reporter) ([]repairs.Row, error) {
	return nil, nil
}
func (f stubFixer) Replan(_ context.Context, _ json.RawMessage, r repairs.Row, _ repairs.Reporter) (repairs.Row, error) {
	return r, nil
}
func (f stubFixer) Apply(context.Context, *repairs.Writer, repairs.Row) error { return nil }

// fakeSettings holds the lane's last-run pointers.
type fakeSettings struct {
	mu       sync.Mutex
	settings map[string]string
}

func newFakeSettings(settings map[string]string) *fakeSettings {
	return &fakeSettings{settings: settings}
}

func (o *fakeSettings) GetSetting(key string) (*database.Setting, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	v, ok := o.settings[key]
	if !ok {
		return nil, database.ErrSettingNotFound
	}
	return &database.Setting{Key: key, Value: v}, nil
}
func (o *fakeSettings) SetSetting(key, value, _ string) error {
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

// setup serves the lane over a core holding a finished plan of ten rows
// ("op-plan"), an older one of one row, a running plan of the other fixer and a
// library scan.
func setup(t *testing.T) (*gin.Engine, *fakeCore, *fakeSettings) {
	t.Helper()
	reg := repairs.NewRegistry()
	require.NoError(t, reg.Register(stubFixer{id: "version-group-primary-repair", group: repairs.GroupVersions, rank: 1}))
	require.NoError(t, reg.Register(stubFixer{id: "other", group: repairs.GroupDuplicates, rank: 1}))
	queued := time.Date(2026, 9, 27, 11, 0, 0, 0, time.UTC)
	settings := newFakeSettings(map[string]string{
		"repairs_last_plan_op:version-group-primary-repair": "op-plan",
		"repairs_last_plan_op:other":                        "op-running",
	})
	core := newFakeCore()
	core.addPlanAs(t, "op-plan", "version-group-primary-repair", queued, planRows(10))
	core.addPlanAs(t, "op-old-plan", "version-group-primary-repair", queued.Add(-time.Hour), planRows(1))
	core.runs["op-running"] = tasks.RunView{ID: "op-running", Kind: coreKind("other"), Mode: tasks.ModePreview,
		State: tasks.StateRunning, Created: queued.Add(-2 * time.Hour)}
	core.runs["op-scan"] = tasks.RunView{ID: "op-scan", Kind: "books.library.scan", Mode: tasks.ModeLive,
		State: tasks.StateSucceeded, Created: queued}
	h := New(reg, core, settings)
	r := gin.New()
	r.Use(callerWith(&database.User{ID: "u-editor", Username: "editor"}, auth.PermLibraryEditMetadata))
	g := r.Group("/api/v1")
	g.GET("/repairs", h.ListFixers)
	g.POST("/repairs/:fixer/plan", h.StartPlan)
	g.GET("/repairs/:fixer/plan/:op_id/rows", h.ListPlanRows)
	g.POST("/repairs/:fixer/apply", h.StartApply)
	return r, core, settings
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

// last_plan moves when a plan is STARTED, so a refresh an apply started (and a
// failed or dropped one) hides the trial the reviewer was working from;
// last_completed_plan, moved once a finished plan has been read, still names
// it. after_apply says which plans the server started itself.
func TestListFixers_LastCompletedPlanSurvivesANewerQueuedRefresh(t *testing.T) {
	r, core, settings := setup(t)
	settings.settings["repairs_last_plan_op:version-group-primary-repair"] = "op-refresh"
	settings.settings["repairs_last_completed_plan_op:version-group-primary-repair"] = "op-plan"
	settings.settings[NativeApplyKey("version-group-primary-repair")] = `{"run":"op-apply-1","plan_run":"op-plan","replan_run":"op-refresh"}`
	core.runs["op-refresh"] = tasks.RunView{ID: "op-refresh", Kind: coreKind("version-group-primary-repair"),
		Mode: tasks.ModePreview, State: tasks.StateQueued, Created: time.Date(2026, 9, 27, 13, 0, 0, 0, time.UTC)}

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
		{id: "penguin", group: repairs.GroupTitles, rank: 1, inputForm: repairs.InputFormAudibleExport},
	} {
		require.NoError(t, reg.Register(f))
	}
	r := gin.New()
	r.Use(callerWith(&database.User{ID: "u-editor", Username: "editor"}, auth.PermLibraryEditMetadata))
	r.GET("/api/v1/repairs", New(reg, nil, newFakeSettings(nil)).ListFixers)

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
	require.NotContains(t, raw.Data.Fixers[0], "input_form")
	require.Equal(t, "audible_export", raw.Data.Fixers[1]["input_form"])
}

// A second identical request is answered with the run already going.
func TestStartPlan_ReportsARunAlreadyGoing(t *testing.T) {
	r, core, settings := setup(t)
	core.existing = "op-running"
	w := do(r, http.MethodPost, "/api/v1/repairs/other/plan", "")
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	got := data[StartedResponse](t, w)
	require.Equal(t, "op-running", got.OperationID)
	require.True(t, got.Deduped)
	require.Equal(t, "running", got.Status)
	require.Equal(t, "op-running", settings.settings["repairs_last_plan_op:other"])
}

func TestStartPlan(t *testing.T) {
	r, core, _ := setup(t)
	w := do(r, http.MethodPost, "/api/v1/repairs/version-group-primary-repair/plan", `{"group_ids":["vg-1"]}`)
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	got := data[StartedResponse](t, w)
	require.Equal(t, repairs.PlanOpID, got.DefID)
	require.False(t, got.Deduped)
	require.Len(t, core.starts, 1)
	require.Equal(t, tasks.ModeRequestPreview, core.starts[0].Mode)
	require.JSONEq(t, `{"group_ids":["vg-1"]}`, string(core.starts[0].Params))

	w = do(r, http.MethodPost, "/api/v1/repairs/version-group-primary-repair/plan", "")
	require.Equal(t, http.StatusAccepted, w.Code, "no body plans the whole library")
	require.Empty(t, core.starts[1].Params)

	require.Equal(t, http.StatusNotFound, do(r, http.MethodPost, "/api/v1/repairs/nope/plan", "").Code)
	require.Equal(t, http.StatusBadRequest, do(r, http.MethodPost, "/api/v1/repairs/other/plan", `[1,2]`).Code)
	require.Len(t, core.starts, 2)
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

// A stored plan row that does not decode is a 409 carrying PlanNeedsRerunCode,
// on the rows route and on apply alike, so the lane offers Run plan again (a
// plain 409 or a 500 offers only a Retry that re-reads the same damaged plan).
func TestUnreadableStoredPlanAsksForARerun(t *testing.T) {
	r, core, _ := setup(t)
	core.rows["op-plan"][1].State = []byte("{not json")
	for _, w := range []*httptest.ResponseRecorder{
		do(r, http.MethodGet, "/api/v1/repairs/version-group-primary-repair/plan/op-plan/rows?limit=5", ""),
		do(r, http.MethodPost, "/api/v1/repairs/version-group-primary-repair/apply",
			`{"plan_op_id":"op-plan","row_ids":["vg-000"],"dry_run":false}`),
	} {
		require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
		require.Contains(t, w.Body.String(), `"code":"`+PlanNeedsRerunCode+`"`)
	}
	require.Empty(t, core.approved, "nothing was applied from a plan that cannot be read")
}

// A store that cannot READ the rows (an I/O error) is a server fault, not a
// damaged plan: 500 and no rerun code, so the lane offers Retry, not "Run plan
// again" for a plan that is fine.
func TestPlanRowsRoute_StoreReadErrorIsA500NotARerun(t *testing.T) {
	r, core, _ := setup(t)
	core.rowsErr = errors.New("io")
	w := do(r, http.MethodGet, "/api/v1/repairs/version-group-primary-repair/plan/op-plan/rows?offset=0&limit=5", "")
	require.Equal(t, http.StatusInternalServerError, w.Code, w.Body.String())
	require.NotContains(t, w.Body.String(), PlanNeedsRerunCode)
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

// An id the server does not register is a 404 on every route, with
// nothing started and no panic. The three fixers the owner retired on
// 2026-11-05 are such ids now (nothing here special-cases them), so they are
// the examples, with one id that never existed beside them.
func TestUnregisteredFixerIDsAre404OnEveryRoute(t *testing.T) {
	r, core, _ := setup(t)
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
	require.Empty(t, core.starts, "an unregistered id never starts a run")
}

func TestStartApply_BadRequests(t *testing.T) {
	r, core, _ := setup(t)
	path := "/api/v1/repairs/version-group-primary-repair/apply"
	for body, want := range map[string]int{
		`{"plan_op_id":"op-plan","row_ids":[],"dry_run":false}`:       http.StatusBadRequest,
		`{"row_ids":["vg-000"],"dry_run":false}`:                      http.StatusBadRequest,
		`{"plan_op_id":"op-missing","row_ids":["x"],"dry_run":false}`: http.StatusNotFound,
		`{"plan_op_id":"op-scan","row_ids":["x"],"dry_run":false}`:    http.StatusBadRequest,
		`not json`: http.StatusBadRequest,
	} {
		require.Equal(t, want, do(r, http.MethodPost, path, body).Code, body)
	}
	require.Equal(t, http.StatusConflict,
		do(r, http.MethodPost, "/api/v1/repairs/other/apply", `{"plan_op_id":"op-running","row_ids":["x"],"dry_run":false}`).Code)
	require.Equal(t, http.StatusBadRequest,
		do(r, http.MethodPost, "/api/v1/repairs/other/apply", `{"plan_op_id":"op-plan","row_ids":["x"],"dry_run":false}`).Code,
		"a plan of another fixer")
	require.Empty(t, core.approved, "no refused request applied anything")
	require.Empty(t, core.starts)
}

func TestEveryRunRoute_NoTaskClientIs503(t *testing.T) {
	reg := repairs.NewRegistry()
	require.NoError(t, reg.Register(stubFixer{id: "x"}))
	h := New(reg, nil, newFakeSettings(nil))
	r := gin.New()
	r.Use(callerWith(&database.User{ID: "u-editor"}, auth.PermLibraryEditMetadata))
	r.POST("/repairs/:fixer/plan", h.StartPlan)
	r.POST("/repairs/:fixer/apply", h.StartApply)
	r.GET("/repairs/:fixer/plan/:op_id/rows", h.ListPlanRows)
	require.Equal(t, http.StatusServiceUnavailable, do(r, http.MethodGet, "/repairs/x/plan/p/rows", "").Code)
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
// for a caller holding only library.edit_metadata (nothing started), a 401
// with no user, and goes through for a caller holding settings.manage. A
// fixer that declares nothing keeps the lane's library.edit_metadata.
func TestFixerPermissions_ScopedFixerNeedsItsPermission(t *testing.T) {
	editor := &database.User{ID: "u-editor", Username: "editor"}
	admin := &database.User{ID: "u-admin", Username: "admin"}
	serve := func(user *database.User, perms ...auth.Permission) (*gin.Engine, *fakeCore) {
		reg := repairs.NewRegistry()
		require.NoError(t, reg.Register(scopedFixer{stubFixer{id: "scoped"}}))
		require.NoError(t, reg.Register(stubFixer{id: "plain"}))
		core := newFakeCore()
		core.addPlanAs(t, "op-scoped-plan", "scoped", time.Time{}, planRows(2))
		h := New(reg, core, newFakeSettings(map[string]string{}))
		h.ownerEmail = func() string { return testOwnerEmail }
		r := gin.New()
		r.Use(callerWith(user, perms...))
		r.POST("/repairs/:fixer/plan", h.StartPlan)
		r.POST("/repairs/:fixer/apply", h.StartApply)
		r.POST("/repairs/:fixer/owner-apply", h.OwnerApply)
		return r, core
	}
	applyBody := `{"plan_op_id":"op-scoped-plan","row_ids":["vg-000"],"dry_run":false}`
	ownerBody := `{"plan_op_id":"op-scoped-plan","row_id":"vg-000"}`

	require.ElementsMatch(t, []auth.Permission{auth.PermSettingsManage}, repairs.RequiredPermissions(scopedFixer{}))
	require.ElementsMatch(t, []auth.Permission{auth.PermLibraryEditMetadata}, repairs.RequiredPermissions(stubFixer{}))

	r, core := serve(editor, auth.PermLibraryEditMetadata)
	for path, body := range map[string]string{
		"/repairs/scoped/plan": "", "/repairs/scoped/apply": applyBody, "/repairs/scoped/owner-apply": ownerBody,
	} {
		w := do(r, http.MethodPost, path, body)
		require.Equal(t, http.StatusForbidden, w.Code, path+": "+w.Body.String())
		require.Contains(t, w.Body.String(), "permission denied: settings.manage", path)
	}
	require.Empty(t, core.starts, "a refused caller started nothing")
	w := do(r, http.MethodPost, "/repairs/plain/plan", "")
	require.Equal(t, http.StatusAccepted, w.Code, "a fixer that declares nothing keeps library.edit_metadata: "+w.Body.String())

	r, core = serve(nil)
	require.Equal(t, http.StatusUnauthorized, do(r, http.MethodPost, "/repairs/scoped/plan", "").Code)
	require.Equal(t, http.StatusUnauthorized, do(r, http.MethodPost, "/repairs/plain/plan", "").Code,
		"the strict default check fails closed with no caller")
	require.Empty(t, core.starts)

	r, core = serve(admin, auth.PermLibraryEditMetadata, auth.PermSettingsManage)
	w = do(r, http.MethodPost, "/repairs/scoped/plan", "")
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	w = do(r, http.MethodPost, "/repairs/scoped/apply", applyBody)
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	require.Len(t, core.starts, 2, "the trial, and the fresh trial after the apply")
	require.Contains(t, core.approved, tasks.RunID("op-scoped-plan"))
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
	h := New(reg, newFakeCore(), newFakeSettings(map[string]string{})).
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
// with 409 without starting anything. A planning run is still allowed.
func TestPlanOnlyFixer_ApplyRoutesRefuse(t *testing.T) {
	reg := repairs.NewRegistry()
	require.NoError(t, reg.Register(previewFixer{stubFixer{id: "previewer"}}))
	require.NoError(t, reg.Register(stubFixer{id: "writer"}))
	core := newFakeCore()
	core.addPlanAs(t, "op-plan", "previewer", time.Now(), planRows(3))
	h := New(reg, core, newFakeSettings(map[string]string{}))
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
	require.Empty(t, core.approved, "a refused apply applies nothing")

	w = do(r, http.MethodPost, "/api/v1/repairs/previewer/plan", "")
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	require.Len(t, core.starts, 1)
}

// Writes implements repairs.Fixer: it writes nothing.
func (stubFixer) Writes() []bookres.Resource { return nil }
