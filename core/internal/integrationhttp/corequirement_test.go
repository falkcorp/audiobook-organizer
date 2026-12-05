// file: core/internal/integrationhttp/corequirement_test.go
// version: 2.0.0
// guid: 1ce9787c-85d4-40dc-aa7e-c82b48b08c9b
// last-edited: 2026-12-05

package integrationhttp

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/auth"
	"github.com/falkcorp/mediacore/httpapi"
	"github.com/falkcorp/mediacore/integrations"
	"github.com/falkcorp/mediacore/rbac"
)

// The app's co-requirement on the integrations manage routes (W6, 05-rbac
// §6.1): ABO's integrations.manage atom is AllOf(core:integrations.manage,
// books:integrations.manage), and the core routes name only the first. These
// cells mount the real Register over a real Router with the co-requirement
// the app will declare, and serve requests through the built handler.
//
// Since F7-09 W1/W4 the routes that declare integrations.ManagePerm are the
// health and the two test routes (their floor, floorPerm); create, update,
// delete and release hold ask the instance requirement (HEAD's settings.manage
// reach, rbac.OperatorRequirement), which is not the integrations atom and so
// takes no part of its co-requirement. A caller that reaches a floor route's
// handler also meets the per-kind backstop (probeReach: the instance
// requirement for the kinds served here), so the callers that pass below hold
// the settings atom.

const appManage rbac.Permission = "books:integrations.manage"

// manageRouteNames are the routes that declare integrations.ManagePerm: the
// health and test routes, whose Perm is the floor.
func manageRouteNames() []string {
	return []string{"getIntegrationInstanceHealth", "testIntegration", "testIntegrationInstance"}
}

// The callers, by the X-Test-As header value.
var (
	// coSettings is HEAD's settings.manage atom (reachSettingsAtom): it holds
	// core:integrations.manage and every scope of the instance requirement, but
	// not the app's books:integrations.manage.
	coSettings = reachSettingsAtom
	// coBoth is the settings atom plus the app's manage scope.
	coBoth = reachCaller{name: "settings atom + books:integrations.manage",
		scopes: append(slices.Clone(reachSettingsAtom.scopes), appManage)}
	// coAppOnly holds the app's manage scope and core read, not the core floor.
	coAppOnly = reachCaller{name: "books:integrations.manage + core:integrations.read",
		scopes: []rbac.Permission{appManage, permRead}}
)

// headerStage12 is stage 12: it binds the principal the X-Test-As header names,
// and its checker through the RBAC service, so the handlers' backstop checks
// through rbac.RequireRequirement as it does in the kernel. No header, or an
// unknown one, binds nothing (401).
type headerStage12 struct {
	as  map[string]*auth.Principal
	svc *rbac.Service
}

func (s headerStage12) Middleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if p, ok := s.as[r.Header.Get("X-Test-As")]; ok {
				r = r.WithContext(s.svc.Bind(auth.WithPrincipal(r.Context(), p), p.Perms))
			}
			next.ServeHTTP(w, r)
		})
	}
}

func (headerStage12) SessionCookie(auth.ClientInfo, string, time.Time) *http.Cookie {
	return &http.Cookie{Name: "gotham_session", Path: "/", MaxAge: -1}
}

// coRequiredRouter mounts Register with co as the router's co-requirements
// over a fresh env holding the notify instance gcpd-roof and the metadata
// instance gcpd-computer.
func coRequiredRouter(t *testing.T, co []httpapi.CoRequirement) (http.Handler, error) {
	t.Helper()
	e := newEnv(t)
	e.create(t, adminCtx(), kindNotify, signalBody(roofID, "http://192.0.2.20/", "alfred-1"))
	e.create(t, adminCtx(), kindMetadata, oracleAt(computerID, "192.0.2.20", "alfred-1"))
	cat := reachCatalog(t)
	svc, denials := newDenyService(t)
	e.denials = denials
	as := map[string]*auth.Principal{}
	for _, c := range []reachCaller{coSettings, coBoth, coAppOnly, reachIntegrationsAtom} {
		as[c.name] = c.principal(cat)
	}
	r := httpapi.NewRouter(httpapi.Options{CoRequirements: co}, httpapi.Deps{Log: slog.New(slog.DiscardHandler)})
	if err := r.SetAuth(httpapi.AuthWiring{
		Service: headerStage12{as: as, svc: svc},
		Catalog: cat,
	}); err != nil {
		t.Fatalf("SetAuth: %v", err)
	}
	Register(r.CoreGroup(), e.reg, e.holds, e.log)
	return r.Build()
}

// coCall is one request that reaches a route's handler success.
type coCall struct {
	name, route, method, path string
	body                      func() any
	status                    int
}

// floorCalls are the three floor routes, each with the request that reaches
// its handler's success for a caller that passes stage 13 and the backstop:
// the health of the stored notify instance, and the metadata tests (metadata
// is the one kind whose test core serves).
func floorCalls() []coCall {
	return []coCall{
		{name: "health", route: "getIntegrationInstanceHealth", method: http.MethodGet, path: reachRoof + "/health", status: http.StatusOK},
		{name: "test", route: "testIntegration", method: http.MethodPost, path: "/integrations/metadata/test", status: http.StatusOK,
			body: func() any { return oracleAt("", "192.0.2.20", "alfred-1") }},
		{name: "instanceTest", route: "testIntegrationInstance", method: http.MethodPost, path: reachComputer + "/test", status: http.StatusOK,
			body: func() any { return oracleAt("", "192.0.2.20", "") }},
	}
}

// coDo serves one request to h as the caller named as ("" is no principal).
func coDo(t *testing.T, h http.Handler, c coCall, as string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := coRequest(t, c.method, c.path, c.body)
	if as != "" {
		req.Header.Set("X-Test-As", as)
	}
	h.ServeHTTP(rec, req)
	return rec
}

// coRequest is the request reachDo serves: a JSON body when body is non-nil.
func coRequest(t *testing.T, method, path string, body func() any) *http.Request {
	t.Helper()
	var raw []byte
	if body != nil {
		var err error
		if raw, err = json.Marshal(body()); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, "/api/core/v1"+path, bytes.NewReader(raw))
	req.RemoteAddr = "192.0.2.10:4000"
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req
}

// wantRefusedNaming fails unless rec is the router's 403 naming missing.
func wantRefusedNaming(t *testing.T, rec *httptest.ResponseRecorder, missing rbac.Permission) {
	t.Helper()
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status %d, want 403 (body %s)", rec.Code, rec.Body)
	}
	if got := problemOf(t, rec).Required; got != string(missing) {
		t.Fatalf("403 names %q, want %q (body %s)", got, missing, rec.Body)
	}
}

// TestRegister_ManageRoutesTakeTheAppCoRequirement: with books:
// integrations.manage declared on each floor route, a caller holding every
// core scope those routes and their backstop ask but not the app's is refused
// 403 naming the app's scope on every one, a caller holding both reaches the
// handler's success, an app-scope-only caller is refused for the core floor,
// and no principal is 401. The read route is not named and keeps its own
// requirement, and create (a settings-manage route since F7-09 W1/W4) takes
// no part of the books co-requirement.
func TestRegister_ManageRoutesTakeTheAppCoRequirement(t *testing.T) {
	var co []httpapi.CoRequirement
	for _, n := range manageRouteNames() {
		co = append(co, httpapi.CoRequirement{Route: n, Need: rbac.Need(appManage)})
	}
	for _, c := range floorCalls() {
		t.Run(c.name, func(t *testing.T) {
			h, err := coRequiredRouter(t, co)
			if err != nil {
				t.Fatalf("Build: %v", err)
			}
			wantRefusedNaming(t, coDo(t, h, c, coSettings.name), appManage)
			wantRefusedNaming(t, coDo(t, h, c, coAppOnly.name), integrations.ManagePerm)
			if rec := coDo(t, h, c, coBoth.name); rec.Code != c.status {
				t.Fatalf("both scopes: status %d, want %d (body %s)", rec.Code, c.status, rec.Body)
			}
			if rec := coDo(t, h, c, ""); rec.Code != http.StatusUnauthorized {
				t.Fatalf("no principal: status %d, want 401", rec.Code)
			}
		})
	}
	t.Run("read routes are untouched", func(t *testing.T) {
		h, err := coRequiredRouter(t, co)
		if err != nil {
			t.Fatalf("Build: %v", err)
		}
		read := coCall{method: http.MethodGet, path: "/integrations/adapters"}
		for _, as := range []reachCaller{coSettings, coBoth, coAppOnly} {
			if rec := coDo(t, h, read, as.name); rec.Code != http.StatusOK {
				t.Fatalf("GET adapters as %s: status %d, want 200 (body %s)", as.name, rec.Code, rec.Body)
			}
		}
	})
	// create asks the instance requirement, not the integrations atom: the
	// settings atom creates without the app's scope, and the integrations atom
	// (core:integrations.manage + books:integrations.manage, which met main's W6
	// co-requirement on this route) is refused naming core:settings.manage.
	t.Run("create is a settings-manage route, outside the co-requirement", func(t *testing.T) {
		h, err := coRequiredRouter(t, co)
		if err != nil {
			t.Fatalf("Build: %v", err)
		}
		create := coCall{method: http.MethodPost, path: "/integrations/notify/instances",
			body: func() any { return signalBody("gcpd-annex", "http://192.0.2.21/", "") }}
		if rec := coDo(t, h, create, coSettings.name); rec.Code != http.StatusCreated {
			t.Fatalf("create as the settings atom without %s: status %d, want 201 (body %s)", appManage, rec.Code, rec.Body)
		}
		create.body = func() any { return signalBody("gcpd-annex-2", "http://192.0.2.22/", "") }
		wantRefusedNaming(t, coDo(t, h, create, reachIntegrationsAtom.name), "core:settings.manage")
	})
}

// TestRegister_NoCoRequirementIsToday: with no co-requirement the caller
// without the app's scope reaches each floor route's handler success on the
// core scopes alone, exactly as before.
func TestRegister_NoCoRequirementIsToday(t *testing.T) {
	for _, c := range floorCalls() {
		t.Run(c.name, func(t *testing.T) {
			h, err := coRequiredRouter(t, nil)
			if err != nil {
				t.Fatalf("Build: %v", err)
			}
			if rec := coDo(t, h, c, coSettings.name); rec.Code != c.status {
				t.Fatalf("%s with no co-requirement: status %d, want %d (body %s)", coSettings.name, rec.Code, c.status, rec.Body)
			}
		})
	}
}

// TestRegister_ManageRouteNamesMatchTheTable: the names a co-requirement map
// names are exactly the routes that declare the manage permission, and the
// cells above exercise each of them, so a renamed route or a new manage route
// fails here and not by silently dropping out of the app's map (an unknown
// name refuses boot; a missing one would not).
func TestRegister_ManageRouteNamesMatchTheTable(t *testing.T) {
	var fromTable []string
	for _, w := range wantRoutes {
		if w.perm == string(integrations.ManagePerm) {
			fromTable = append(fromTable, w.name)
		}
	}
	got := manageRouteNames()
	var called []string
	for _, c := range floorCalls() {
		called = append(called, c.route)
	}
	slices.Sort(fromTable)
	slices.Sort(got)
	slices.Sort(called)
	if !slices.Equal(fromTable, got) {
		t.Fatalf("the route table's manage routes are %v, this test names %v", fromTable, got)
	}
	if !slices.Equal(got, called) {
		t.Fatalf("the cells call %v, the manage routes are %v", called, got)
	}
}
