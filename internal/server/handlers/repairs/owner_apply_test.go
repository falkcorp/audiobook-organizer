// file: internal/server/handlers/repairs/owner_apply_test.go
// guid: 4c8a1e57-3b29-4d6f-a0e4-6f2d9b7c1a83

package repairs

import (
	"bytes"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

type ownerCaller struct {
	method auth.Method
	user   *database.User // nil: no user bound
	// accessEmail is the verified Cloudflare Access email the Access
	// middleware would record ("" for any other sign-in).
	accessEmail string
}

// testOwnerEmail is owner_email in these tests (synthetic).
const testOwnerEmail = "owner@example.test"

// cfOwner is the owner signed in through Cloudflare Access.
var cfOwner = ownerCaller{auth.MethodCFAccess, nil, testOwnerEmail}

// ownerSetup serves owner-apply behind a stand-in for the auth middleware
// that binds caller's user and method.
func ownerSetup(t *testing.T, caller ownerCaller) (*gin.Engine, *fakeCore) {
	t.Helper()
	return ownerSetupWithEmail(t, caller, testOwnerEmail)
}

func ownerSetupWithEmail(t *testing.T, caller ownerCaller, ownerEmail string) (*gin.Engine, *fakeCore) {
	t.Helper()
	if caller.user == nil && caller.method == auth.MethodCFAccess {
		caller.user = ownerUser
	}
	reg := repairs.NewRegistry()
	require.NoError(t, reg.Register(stubFixer{id: "version-group-primary-repair"}))
	core := newFakeCore()
	core.addPlanAs(t, "op-owner-plan", "version-group-primary-repair", time.Time{}, append(planRows(4), repairs.Row{
		RowID: "own", BookIDs: []string{"b-own"}, Fingerprint: "fp", Skipped: repairs.SkipITunes, OwnerApplicable: true}))
	h := New(reg, core, newFakeSettings(map[string]string{}))
	h.ownerEmail = func() string { return ownerEmail }
	core.grants = repairs.NewOwnerGrants(h.ownerEmail)
	h.WithOwnerGrants(core.grants)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		ctx := c.Request.Context()
		if caller.user != nil {
			ctx = auth.WithUser(ctx, caller.user)
		}
		ctx = auth.WithMethod(ctx, caller.method)
		// The routes' library.edit_metadata, which the handler checks again
		// for the fixer (repairs.RequiredPermissions).
		ctx = auth.WithPermissions(ctx, []auth.Permission{auth.PermLibraryEditMetadata})
		if caller.accessEmail != "" {
			ctx = auth.WithAccessEmail(ctx, caller.accessEmail)
		}
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	})
	g0 := r.Group("/api/v1")
	g0.GET("/repairs/owner-status", h.GetOwnerStatus)
	g := r.Group("/api/v1")
	g.POST("/repairs/:fixer/owner-apply", h.OwnerApply)
	g.POST("/repairs/:fixer/apply", h.StartApply)
	return r, core
}

// requireOwnerAdmitted: the request passed every owner check, so the plan was
// approved for the owner's row alone, a fresh trial started, and the apply run
// (and only it) can redeem his approval.
func requireOwnerAdmitted(t *testing.T, w *httptest.ResponseRecorder, core *fakeCore) {
	t.Helper()
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	require.Equal(t, map[tasks.RunID][]string{"op-owner-plan": {"own"}}, core.approved)
	require.Len(t, core.starts, 1)
	require.Equal(t, tasks.ModeRequestPreview, core.starts[0].Mode)
	var body struct {
		Data StartedResponse `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	who := repairs.OwnerRedeemer{Run: tasks.RunID(body.Data.OperationID), PlanRun: "op-owner-plan",
		FixerID: "version-group-primary-repair", ActorUserID: "u-owner"}
	g, why := core.grants.Redeem(t.Context(), who)
	require.Empty(t, why)
	require.NotNil(t, g)
	require.Equal(t, "own", g.RowID)
}

func requireNothingRan(t *testing.T, core *fakeCore) {
	t.Helper()
	require.Empty(t, core.starts)
	require.Empty(t, core.approved)
}

const ownerPath = "/api/v1/repairs/version-group-primary-repair/owner-apply"

func ownerPost(r *gin.Engine, path, body string, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(body))
	req.Host = "books.example.com"
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

var (
	ownerUser   = &database.User{ID: "u-owner", Username: "owner", Status: "active", Roles: []string{"admin"}}
	browserHdrs = map[string]string{OwnerApplyHeader: "1", "Origin": "https://books.example.com", "Sec-Fetch-Site": "same-origin"}
)

// Owner proof = a verified Cloudflare Access JWT for owner_email, nothing
// else (owner decision 2026-10-07). A password session (the owner's own, with
// the admin role) is refused and so is an Access sign-in as anyone else, the unsigned
// Cf-Access-Authenticated-User-Email header alone, and everything when
// owner_email is unset. Nothing runs.
func TestOwnerApply_OnlyTheAccessOwner(t *testing.T) {
	const body = `{"plan_op_id":"op-owner-plan","row_id":"own"}`
	for name, tc := range map[string]struct {
		caller     ownerCaller
		ownerEmail string
		hdr        map[string]string
	}{
		"password session":            {ownerCaller{auth.MethodSession, ownerUser, ""}, testOwnerEmail, nil},
		"access as another email":     {ownerCaller{auth.MethodCFAccess, ownerUser, "someone-else@example.test"}, testOwnerEmail, nil},
		"access, no email recorded":   {ownerCaller{auth.MethodCFAccess, ownerUser, ""}, testOwnerEmail, nil},
		"unsigned email header alone": {ownerCaller{auth.MethodSession, ownerUser, ""}, testOwnerEmail, map[string]string{"Cf-Access-Authenticated-User-Email": testOwnerEmail}},
		"owner email unset":           {cfOwner, "", nil},
		"owner email blank":           {cfOwner, "   ", nil},
	} {
		t.Run(name, func(t *testing.T) {
			r, core := ownerSetupWithEmail(t, tc.caller, tc.ownerEmail)
			hdr := map[string]string{}
			maps.Copy(hdr, browserHdrs)
			maps.Copy(hdr, tc.hdr)
			w := ownerPost(r, ownerPath, body, hdr)
			require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
			requireNothingRan(t, core)
		})
	}
	// The case-insensitive match: owner_email as configured vs the JWT's.
	r, core := ownerSetupWithEmail(t, ownerCaller{auth.MethodCFAccess, ownerUser, "Owner@Example.Test"}, testOwnerEmail)
	requireOwnerAdmitted(t, ownerPost(r, ownerPath, body, browserHdrs), core)
}

// GET /repairs/owner-status tells the page why the button will not work.
func TestOwnerStatus(t *testing.T) {
	get := func(r *gin.Engine) (int, string) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/repairs/owner-status", nil)
		req.Host = "books.example.com"
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}
	r, _ := ownerSetup(t, cfOwner)
	code, body := get(r)
	require.Equal(t, http.StatusOK, code)
	require.Contains(t, body, `"allowed":true`)

	r, _ = ownerSetup(t, ownerCaller{auth.MethodSession, ownerUser, ""})
	_, body = get(r)
	require.Contains(t, body, `"allowed":false`)
	require.Contains(t, body, "Cloudflare Access (books.example.com)")

	r, _ = ownerSetupWithEmail(t, cfOwner, "")
	_, body = get(r)
	require.Contains(t, body, `"allowed":false`)
	require.Contains(t, body, "no owner email is configured")
}

// API keys, ABS tokens, temp-login / invite sessions, bootstrap (no method),
// a non-admin and a missing user are all refused, and nothing runs.
func TestOwnerApply_RefusesNonInteractiveOrNonAdmin(t *testing.T) {
	plainUser := &database.User{ID: "u-reader", Status: "active", Roles: []string{"user"}}
	for name, caller := range map[string]ownerCaller{
		"api key":                   {auth.MethodAPIKey, ownerUser, ""},
		"api key with access email": {auth.MethodAPIKey, ownerUser, testOwnerEmail},
		"abs token":                 {auth.MethodABS, ownerUser, ""},
		"delegated session":         {auth.MethodSessionDelegated, ownerUser, ""},
		"no method":                 {auth.MethodNone, ownerUser, ""},
		"not admin":                 {auth.MethodCFAccess, plainUser, testOwnerEmail},
	} {
		t.Run(name, func(t *testing.T) {
			r, core := ownerSetup(t, caller)
			w := ownerPost(r, ownerPath, `{"plan_op_id":"op-owner-plan","row_id":"own"}`, browserHdrs)
			require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
			requireNothingRan(t, core)
		})
	}
}

// The admin-role check (handler.go, the case after the owner proof) is the one
// the F4-07 reach oracle cannot see: its probe's dummy fixer id is a 404 before
// any authorization (round-2 MINOR-5). Here the fixer, plan and row are real and
// the owner proof is valid (a verified Access sign-in as owner_email), so the only
// thing left to refuse a caller is the role: every non-admin, whatever scopes its
// roles hold, gets the admin-role message and nothing runs, while an admin
// passes the same request. The reach oracle's session:editor, session:viewer and
// custom roles map to the roles below.
func TestOwnerApply_AdminRoleCheckIsReachedWithARealIDAndRefusesEveryNonAdmin(t *testing.T) {
	body := `{"plan_op_id":"op-owner-plan","row_id":"own"}`
	for name, roles := range map[string][]string{
		"editor":                 {"editor"},
		"viewer":                 {"viewer"},
		"custom role":            {"custom-all"},
		"fp-worker":              {"fp-worker"},
		"a role named like it":   {"administrator"},
		"no role":                nil,
		"admin among the others": {"viewer", "admin"},
	} {
		wantAdmin := name == "admin among the others"
		t.Run(name, func(t *testing.T) {
			user := &database.User{ID: "u-owner", Username: "owner", Status: "active", Roles: roles}
			r, core := ownerSetup(t, ownerCaller{auth.MethodCFAccess, user, testOwnerEmail})
			w := ownerPost(r, ownerPath, body, browserHdrs)
			if wantAdmin {
				requireOwnerAdmitted(t, w, core)
				return
			}
			require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
			require.Contains(t, w.Body.String(), "owner apply needs the admin role", "the refusal must be the admin-role check, not an earlier one")
			requireNothingRan(t, core)
		})
	}
}

// CSRF: a request without the custom header, from another origin, or marked
// cross-site by the browser is refused even for the owner's session.
func TestOwnerApply_RefusesCrossSite(t *testing.T) {
	for name, hdr := range map[string]map[string]string{
		"no header":                        {"Origin": "https://books.example.com"},
		"header not 1":                     {OwnerApplyHeader: "yes"},
		"foreign origin":                   {OwnerApplyHeader: "1", "Origin": "https://evil.example"},
		"lookalike origin":                 {OwnerApplyHeader: "1", "Origin": "https://books.example.com.evil.example"},
		"null origin":                      {OwnerApplyHeader: "1", "Origin": "null"},
		"foreign origin, cross-site fetch": {OwnerApplyHeader: "1", "Origin": "https://evil.example", "Sec-Fetch-Site": "cross-site"},
		"cross-site fetch":                 {OwnerApplyHeader: "1", "Sec-Fetch-Site": "cross-site"},
		"same-site sibling":                {OwnerApplyHeader: "1", "Sec-Fetch-Site": "same-site"},
		"navigation (none)":                {OwnerApplyHeader: "1", "Sec-Fetch-Site": "none"},
		// Fail closed: nothing shows where the request came from (curl, a
		// script replaying the session cookie, a browser stripping both).
		"neither sec-fetch-site nor origin": {OwnerApplyHeader: "1"},
		"empty origin host":                 {OwnerApplyHeader: "1", "Origin": "https://"},
	} {
		t.Run(name, func(t *testing.T) {
			r, core := ownerSetup(t, cfOwner)
			w := ownerPost(r, ownerPath, `{"plan_op_id":"op-owner-plan","row_id":"own"}`, hdr)
			require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
			requireNothingRan(t, core)
		})
	}
	// Behind cloudflared or the Vite dev proxy r.Host is internal while the
	// browser's Origin is public; the browser's own Sec-Fetch-Site decides.
	rp, core := ownerSetup(t, cfOwner)
	requireOwnerAdmitted(t, ownerPost(rp, ownerPath, `{"plan_op_id":"op-owner-plan","row_id":"own"}`,
		map[string]string{OwnerApplyHeader: "1", "Origin": "https://public.example.org", "Sec-Fetch-Site": "same-origin"}), core)
	// An older browser that sends no Sec-Fetch-Site still sends Origin on
	// a POST: an Origin naming this host passes.
	r, core := ownerSetup(t, cfOwner)
	requireOwnerAdmitted(t, ownerPost(r, ownerPath, `{"plan_op_id":"op-owner-plan","row_id":"own"}`,
		map[string]string{OwnerApplyHeader: "1", "Origin": "https://books.example.com"}), core)
}

// The owner's click names one row the plan offers him, of a plan nobody
// applied yet. Anything else starts nothing and leaves no approval behind.
func TestOwnerApply_RowAndPlanChecks(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		want int
	}{
		"no plan":              {`{"row_id":"own"}`, http.StatusBadRequest},
		"no row":               {`{"plan_op_id":"op-owner-plan"}`, http.StatusBadRequest},
		"unknown plan":         {`{"plan_op_id":"op-none","row_id":"own"}`, http.StatusNotFound},
		"unknown row":          {`{"plan_op_id":"op-owner-plan","row_id":"nope"}`, http.StatusNotFound},
		"a row for anyone":     {`{"plan_op_id":"op-owner-plan","row_id":"vg-000"}`, http.StatusBadRequest},
		"a held row not his":   {`{"plan_op_id":"op-owner-plan","row_id":"vg-003"}`, http.StatusBadRequest},
		"the bulk field alone": {`{"plan_op_id":"op-owner-plan","row_ids":["own"]}`, http.StatusBadRequest},
	} {
		t.Run(name, func(t *testing.T) {
			r, core := ownerSetup(t, cfOwner)
			w := ownerPost(r, ownerPath, tc.body, browserHdrs)
			require.Equal(t, tc.want, w.Code, w.Body.String())
			requireNothingRan(t, core)
		})
	}

	// A plan someone already applied: 409, and no approval is left that the
	// earlier apply run could redeem.
	const body = `{"plan_op_id":"op-owner-plan","row_id":"own"}`
	r, core := ownerSetup(t, cfOwner)
	core.approved["op-owner-plan"] = []string{"vg-000"}
	w := ownerPost(r, ownerPath, body, browserHdrs)
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	require.Empty(t, core.starts)
	g, why := core.grants.Redeem(t.Context(), repairs.OwnerRedeemer{Run: "op-earlier", PlanRun: "op-owner-plan",
		FixerID: "version-group-primary-repair", ActorUserID: "u-owner"})
	require.Nil(t, g)
	require.Empty(t, why)
}

// The bulk endpoint never carries owner rows: an API key is refused, a
// person is pointed at the per-row endpoint; nothing runs.
func TestStartApply_RefusesOwnerRowIDs(t *testing.T) {
	body := `{"plan_op_id":"op-owner-plan","row_ids":["vg-000"],"owner_apply_row_ids":["own"],"dry_run":false}`
	path := "/api/v1/repairs/version-group-primary-repair/apply"
	r, core := ownerSetup(t, ownerCaller{auth.MethodAPIKey, ownerUser, ""})
	require.Equal(t, http.StatusForbidden, ownerPost(r, path, body, nil).Code)
	r2, core2 := ownerSetup(t, cfOwner)
	require.Equal(t, http.StatusBadRequest, ownerPost(r2, path, body, browserHdrs).Code)
	requireNothingRan(t, core)
	requireNothingRan(t, core2)
}
