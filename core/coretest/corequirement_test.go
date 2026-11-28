// file: core/coretest/corequirement_test.go
// version: 1.0.0
// guid: 3f8a1c64-7d2b-4e95-b0a3-6c19e5d84f27
// last-edited: 2026-11-28

package coretest

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/falkcorp/mediacore/app"
	"github.com/falkcorp/mediacore/httpapi"
	"github.com/falkcorp/mediacore/rbac"
)

// Route co-requirements through the REAL kernel (W6, review round 1). The
// httpapi cells build a Router by hand; these boot the App with the identity
// boot, so a co-requirement that the kernel drops on the way to the router, or
// a Describe that cannot check it, fails here. Batman names only; the co-scope
// is the greeter fixture's hello:admin.

const coreUsersPath = "/api/core/v1/users"

// TestRouteCoRequirement_ReachesTheRouterThroughTheKernel: Options map ->
// kernel.Config -> httpapi.Options.CoRequirements -> stage 13. A principal
// holding only the core scope is refused on the co-required route and
// admitted on the same route of a boot with no map, the principal holding
// both is admitted, and Routes() reports the combined requirement.
func TestRouteCoRequirement_ReachesTheRouterThroughTheKernel(t *testing.T) {
	co := []httpapi.CoRequirement{{Route: "listUsers", Need: rbac.Need(permAdmin)}}
	users := []Option{
		WithModules(greeter{}),
		WithUser("core-only", "core:users.view"),
		WithUser("both", "core:users.view", permAdmin),
		WithUser("co-only", permAdmin),
	}
	base := New(t, users...)
	with := New(t, append(users, WithRouteCoRequirements(co))...)

	if got := base.As("core-only").GetJSON(t, coreUsersPath, nil); got != http.StatusOK {
		t.Fatalf("with no map, core-only GET users = %d, want 200 (the premise of the cell)", got)
	}
	var p httpapi.Problem
	if got := with.As("core-only").GetJSON(t, coreUsersPath, &p); got != http.StatusForbidden {
		t.Fatalf("with the map, core-only GET users = %d, want 403: the kernel did not hand the co-requirement to the router", got)
	}
	if p.Code != "permission_denied" || p.Required != string(permAdmin) {
		t.Errorf("problem %q requires %q, want permission_denied requiring %q", p.Code, p.Required, permAdmin)
	}
	if got := with.As("both").GetJSON(t, coreUsersPath, nil); got != http.StatusOK {
		t.Errorf("with the map, both-scopes GET users = %d, want 200", got)
	}
	if got := with.As("co-only").GetJSON(t, coreUsersPath, &p); got != http.StatusForbidden || p.Required != "core:users.view" {
		t.Errorf("with the map, co-only GET users = %d requiring %q, want 403 requiring core:users.view", got, p.Required)
	}
	if got := with.Anonymous().GetJSON(t, coreUsersPath, nil); got != http.StatusUnauthorized {
		t.Errorf("anonymous GET users = %d, want 401", got)
	}
	const combined = "all(core:users.view," + string(permAdmin) + ")"
	found := false
	for ri := range with.App().Routes() {
		if ri.Name != "listUsers" {
			if !ri.CoPerm.IsZero() {
				t.Errorf("%s reports co-requirement %s but no entry names it", ri.Name, ri.CoPerm)
			}
			continue
		}
		found = true
		if ri.Perm.String() != combined || ri.CoPerm.String() != string(permAdmin) {
			t.Errorf("Routes(): Perm %s, CoPerm %s, want %s and %s", ri.Perm, ri.CoPerm, combined, permAdmin)
		}
	}
	if !found {
		t.Fatal("listUsers is not in Routes()")
	}
}

// TestRouteCoRequirement_DescribeDocumentsIt: Describe over the same options
// succeeds (it builds the catalog the co-requirement is checked against) and
// the core document shows the combined requirement; a scope no manifest
// declares refuses it, so Describe cannot generate a document for a boot that
// would refuse.
func TestRouteCoRequirement_DescribeDocumentsIt(t *testing.T) {
	opts := func(co []httpapi.CoRequirement) app.Options {
		return app.Options{AppID: harnessAppID, Args: []string{}, Env: []string{}, IdentityBoot: true, RouteCoRequirements: co}
	}
	d, err := app.Describe(context.Background(), opts([]httpapi.CoRequirement{{Route: "listUsers", Need: rbac.Need(permAdmin)}}), greeter{})
	if err != nil {
		t.Fatalf("Describe with a co-requirement: %v", err)
	}
	doc := string(d.Core)
	if want := `"x-mediacore-permission":"all(core:users.view,` + string(permAdmin) + `)"`; !strings.Contains(compact(doc), want) {
		t.Errorf("the core document does not show listUsers requiring %s", want)
	}
	if _, err := app.Describe(context.Background(), opts([]httpapi.CoRequirement{{Route: "listUsers", Need: rbac.Need("hello:ghost")}}), greeter{}); err == nil {
		t.Error("Describe accepted a co-scope no manifest declares")
	} else if !errors.Is(err, httpapi.ErrCoRequirementUnregistered) {
		t.Errorf("Describe error is not ErrCoRequirementUnregistered: %v", err)
	}
}

// TestRouteCoRequirement_PerValueEntryReachesTheRouter: a per-value entry
// (Param, Value) survives the trip Options -> kernel.Config -> router and gates
// only the request that carries the value, on a real core route with a path
// wildcard (getRole, GET /roles/{name}, own requirement core:roles.view). The
// role names are made up: the gate is stage 13's, before any lookup, so the
// ungated answer is the handler's (404), never 403.
func TestRouteCoRequirement_PerValueEntryReachesTheRouter(t *testing.T) {
	co := []httpapi.CoRequirement{{Route: "getRole", Param: "name", Value: "batcave", Need: rbac.Need(permAdmin)}}
	h := New(t, WithModules(greeter{}), WithRouteCoRequirements(co),
		WithUser("core-only", "core:roles.view"), WithUser("both", "core:roles.view", permAdmin))
	var p httpapi.Problem
	if got := h.As("core-only").GetJSON(t, "/api/core/v1/roles/batcave", &p); got != http.StatusForbidden || p.Required != string(permAdmin) {
		t.Fatalf("core-only GET roles/batcave = %d requiring %q, want 403 requiring %q: the kernel did not hand the per-value entry to the router", got, p.Required, permAdmin)
	}
	if got := h.As("core-only").GetJSON(t, "/api/core/v1/roles/alfred", nil); got == http.StatusForbidden {
		t.Errorf("core-only GET roles/alfred = 403: the entry gated a value it does not name")
	}
	if got := h.As("both").GetJSON(t, "/api/core/v1/roles/batcave", nil); got == http.StatusForbidden {
		t.Errorf("both-scopes GET roles/batcave = 403, want it past stage 13")
	}
	found := false
	for ri := range h.App().Routes() {
		if ri.Name == "getRole" {
			found = true
			if len(ri.CoValuePerms) != 1 || ri.CoValuePerms[0].Param != "name" || ri.CoValuePerms[0].Value != "batcave" {
				t.Errorf("Routes(): getRole CoValuePerms = %+v, want name=batcave", ri.CoValuePerms)
			}
		}
	}
	if !found {
		t.Fatal("getRole is not in Routes()")
	}
}

func compact(s string) string { return strings.NewReplacer(" ", "", "\n", "", "\t", "").Replace(s) }

// authOffRouteFloor is how many AuthRequired-only core routes the real table
// holds today (acknowledgeAdminReview, listAudit, exportAudit, factoryReset).
// The cell fails below it, so a route that stops being judged (a catalog flag
// dropped, a route renamed out of the filter) is a failure and not a quieter
// pass. Raise it when loghttp, outboxhttp, backuphttp, healthhttp or the
// updater get mounted: each has AuthRequired-only core routes that join the
// enumeration on their own.
const authOffRouteFloor = 4

// authOffUnguardedFloor is how many of those are unguarded (listAudit,
// exportAudit today). Only an unguarded route discriminates a router that
// hands stage 13 the merged requirement: a guarded one (factoryReset, POST
// /users/{id}/review-admin) is refused by stage 13's Interactive guard with
// interactive_required either way, so it cannot tell the mutant from the
// real thing. The cell fails below it, so the guarded routes cannot grow to
// hide the unguarded ones. Raise it, with authOffRouteFloor, when loghttp,
// outboxhttp, backuphttp, healthhttp or the updater get mounted.
const authOffUnguardedFloor = 2

// authRequiredOnlyCoreRoutes is every core native or raw route a boot with NO
// co-requirement map mounts whose own requirement is an AllOf of scopes the
// real catalog flags AuthRequired, read from Routes() and the catalog so a
// newly mounted route joins on its own.
func authRequiredOnlyCoreRoutes(h *Harness) []httpapi.RouteInfo {
	cat := h.id.rbac.Catalog()
	var routes []httpapi.RouteInfo
	for ri := range h.App().Routes() {
		if ri.Owner != "core" || (ri.Kind != httpapi.RouteKindNative && ri.Kind != httpapi.RouteKindRaw) || ri.Perm.Kind() != rbac.KindAllOf {
			continue
		}
		onlyAuthRequired := true
		for _, p := range ri.Perm.Permissions() {
			if spec, ok := cat.Lookup(p); !ok || !spec.AuthRequired {
				onlyAuthRequired = false
			}
		}
		if onlyAuthRequired {
			routes = append(routes, ri)
		}
	}
	return routes
}

// pathWildcard is a {name} or {name...} segment of a route pattern.
var pathWildcard = regexp.MustCompile(`\{[^}]+\}`)

// authOffAuditor is the principal that reads the audit log of the auth-on
// reboot: core:audit.view and core:users.manage (a core.permission.deny record
// is withheld from a caller without the latter).
const authOffAuditor = "lucius"

// auditedDenials reboots h with authentication ON over the store the auth-off
// boot wrote and returns every core.permission.deny record of it, by route
// label ("METHOD /pattern", what stage 13 records). Closing the auth-off App
// drains the audit writer, so every denial stage 13 emitted is stored.
func auditedDenials(t *testing.T, off *Harness) map[string][]string {
	t.Helper()
	on := off.Reboot(t, WithModules(greeter{}), WithUser(authOffAuditor, "core:audit.view", "core:users.manage"))
	type record struct {
		Action, Outcome, Route, Reason string
	}
	var page struct {
		Items      []record `json:"items"`
		NextCursor string   `json:"next_cursor"`
	}
	denials := map[string][]string{}
	cursor := ""
	for range 100 {
		page.Items, page.NextCursor = nil, ""
		path := coreAuditPath + "?action=core.permission.deny&limit=200"
		if cursor != "" {
			path += "&cursor=" + url.QueryEscape(cursor)
		}
		if got := on.As(authOffAuditor).GetJSON(t, path, &page); got != http.StatusOK {
			t.Fatalf("auth-on reboot: GET %s = %d, want 200: the cell cannot read what stage 13 audited", path, got)
		}
		for _, r := range page.Items {
			if r.Action == "core.permission.deny" && r.Outcome == "denied" {
				denials[r.Route] = append(denials[r.Route], r.Reason)
			}
		}
		if page.NextCursor == "" {
			return denials
		}
		cursor = page.NextCursor
	}
	t.Fatal("auth-on reboot: the audit log never ended")
	return nil
}

const coreAuditPath = "/api/core/v1/audit"

// TestRouteCoRequirement_AuthDisabledOnEveryAuthRequiredOnlyCoreRoute is the
// served, real-route-table cell of the auth-off blocker. The list comes from
// Routes() and the catalog of a boot with no map (authRequiredOnlyCoreRoutes).
// Then, for each of two co-requirements that are NOT AuthRequired (a plain
// scope, and that scope with another), a boot with core.auth.mode "disabled"
// (WithAuthDisabled) carries one co-requirement entry per enumerated route and
// each route is served a real request through the real router.
//
// Each must answer 403 interactive_required (AuthOffRefusal) AND be refused by
// stage 13, not by its handler. The first alone proves nothing: the audit
// routes' handlers refuse the auth-disabled principal with the same status,
// code and detail (httpapi.UserRequired), and a guarded route's guard answers
// before Perm, so a router that handed stage 13 the merged requirement
// (auth-off drops the AuthRequired members of an AllOf and admits what is
// left) would still show the client the same 403. What differs is the record:
// stage 13 audits the 403 it writes as core.permission.deny naming the route,
// a handler's refusal writes none. So the boot is closed (draining the audit
// writer), rebooted with authentication ON over the same store, and the audit
// log is read through the real GET /audit as a user holding core:audit.view
// and core:users.manage; every enumerated route must have a deny record of
// reason interactive_required. A control boot with NO map runs the same
// procedure first, so an audit read that sees nothing fails there, not
// silently here.
func TestRouteCoRequirement_AuthDisabledOnEveryAuthRequiredOnlyCoreRoute(t *testing.T) {
	base := New(t, WithModules(greeter{}))
	cat := base.id.rbac.Catalog()
	routes := authRequiredOnlyCoreRoutes(base)
	if len(routes) == 0 {
		t.Fatal("no core route has an entirely AuthRequired own requirement: the cell found nothing to judge")
	}
	if len(routes) < authOffRouteFloor {
		t.Fatalf("judged %d AuthRequired-only core routes, want at least %d: a route stopped being enumerated", len(routes), authOffRouteFloor)
	}
	spec, ok := cat.Lookup(permRead)
	if !ok || spec.AuthRequired || spec.Sensitive || spec.Confining {
		t.Fatalf("%s must be a plain scope for the cell (%+v)", permRead, spec)
	}
	unguarded := 0
	var names []string
	for _, ri := range routes {
		names = append(names, ri.Name)
		if ri.Guards == (httpapi.Guards{}) {
			unguarded++
		}
	}
	if unguarded < authOffUnguardedFloor {
		t.Fatalf("%d AuthRequired-only routes (%v) are unguarded, want at least %d: a guard refuses before Perm is judged, so only unguarded routes tell a merged check from a separate one", unguarded, names, authOffUnguardedFloor)
	}
	t.Logf("judging %d AuthRequired-only core routes (%d unguarded): %v", len(routes), unguarded, names)

	// serveAll serves every route to the auth-disabled principal of off and
	// requires its 403 interactive_required.
	serveAll := func(t *testing.T, off *Harness) {
		t.Helper()
		for _, ri := range routes {
			path := pathWildcard.ReplaceAllString(ri.Pattern, "alfred")
			req, err := http.NewRequestWithContext(t.Context(), ri.Method, path, nil)
			if err != nil {
				t.Fatalf("%s: %v", ri.Name, err)
			}
			resp := off.Anonymous().Do(req)
			var p httpapi.Problem
			err = json.NewDecoder(resp.Body).Decode(&p)
			_ = resp.Body.Close()
			if err != nil || resp.StatusCode != http.StatusForbidden || p.Code != "interactive_required" {
				t.Errorf("%s %s (own %s): auth-disabled answer %d %q (decode %v), want 403 interactive_required", ri.Method, path, ri.Perm, resp.StatusCode, p.Code, err)
			}
		}
	}
	// requireStage13 requires a stage-13 deny record for every route.
	requireStage13 := func(t *testing.T, off *Harness) {
		t.Helper()
		denials := auditedDenials(t, off)
		for _, ri := range routes {
			label := ri.Method + " " + ri.Pattern
			if !slices.Contains(denials[label], "interactive_required") {
				t.Errorf("%s (own %s): the auth-disabled request was not refused by stage 13 (no core.permission.deny interactive_required for %q; routes denied: %v): the handler was reached", ri.Name, ri.Perm, label, slices.Sorted(maps.Keys(denials)))
			}
		}
	}
	user := WithUser(authOffAuditor, "core:audit.view", "core:users.manage")

	t.Run("control: no co-requirement map", func(t *testing.T) {
		off := New(t, WithModules(greeter{}), WithAuthDisabled(), user)
		serveAll(t, off)
		requireStage13(t, off)
	})
	for _, co := range []rbac.Requirement{rbac.Need(permRead), rbac.AllOf(permRead, permAdmin)} {
		t.Run("co "+co.String(), func(t *testing.T) {
			entries := make([]httpapi.CoRequirement, 0, len(routes))
			for _, ri := range routes {
				entries = append(entries, httpapi.CoRequirement{Route: ri.Name, Need: co})
			}
			off := New(t, WithModules(greeter{}), WithAuthDisabled(), user, WithRouteCoRequirements(entries))
			reached := 0
			for ri := range off.App().Routes() {
				if ri.CoPerm.String() == co.String() {
					reached++
				}
			}
			if reached != len(routes) {
				t.Fatalf("%d routes report co-requirement %s, want %d: the entries did not reach the router", reached, co, len(routes))
			}
			serveAll(t, off)
			requireStage13(t, off)
		})
	}
}
