// file: internal/server/handlers/abs/forged_assertion_routes_test.go
// guid: c02a7139-384f-4cd9-a628-28f93d1f896c

package abs_test

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/cfaccess"
)

// routeParam matches a gin path parameter (":id") or catch-all ("*path").
var routeParam = regexp.MustCompile(`[:*][A-Za-z_]+`)

// absPublicRoutes are the routes Register wires that answer a caller with no
// credentials at all, each by design (handler.go says why at each route):
// the reachability probes, the OpenID sign-in flow (authenticated by its own
// one-time code, PKCE verifier and CSRF token), the cover (the AudioBooth
// widget sends no credentials) and the session track stream (the unguessable
// session id is the capability, ABS protocol requirement).
var absPublicRoutes = []string{
	"GET /api/items/:id/cover",
	"GET /auth/openid",
	"GET /auth/openid/browser",
	"GET /auth/openid/callback",
	"GET /ping",
	"GET /public/session/:id/track/:index",
	"GET /status",
	"HEAD /api/items/:id/cover",
	"POST /auth/openid/browser",
}

// TestEveryAuthedRoute_ForgedAssertionIsHard401 is the route-level form of the
// middleware's fail-closed tests (TestABSAuth_InvalidAssertionIsHard401_NotFailOpen
// and ..._DoesNotFallThroughToValidBearer, internal/server/middleware): those
// prove ABSRequireAuth refuses, this proves every route Register wires is
// behind it. It walks the real router with every optional surface wired.
//
//   - A route that answers a caller with no credentials anything but 401 must
//     be one of absPublicRoutes: a new route registered outside the auth gate
//     fails here.
//   - Every other route, given a forged Access assertion beside a perfectly
//     good bearer, must still answer 401, never fall through to the bearer
//     and serve the request.
func TestEveryAuthedRoute_ForgedAssertionIsHard401(t *testing.T) {
	seed := seedOracleLibrary(t)
	h := newHarness(t, "cf,jwt", []string{"owner@example.com"}, withLibrary(seed), withUserData(fixtureUserData()),
		withCollections(&abscolFakeStore{}), withPlaylists(&absplFakeStore{}))
	h.seedPasswordUser(t, "u1", "owner", "pw-pw-pw-pw")
	bearer := str(t, userObj(t, h.login(t, "owner", "pw-pw-pw-pw")), "accessToken")

	serve := func(method, path string, headers map[string]string) int {
		req := httptest.NewRequest(method, path, nil)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		h.router.ServeHTTP(w, req)
		return w.Code
	}

	var public []string
	authed := 0
	for _, ri := range h.router.Routes() {
		route := ri.Method + " " + ri.Path
		path := routeParam.ReplaceAllString(ri.Path, "x")
		if code := serve(ri.Method, path, nil); code != http.StatusUnauthorized {
			public = append(public, route)
			if !slices.Contains(absPublicRoutes, route) {
				t.Errorf("%s answered %d with no credentials: it is outside the auth gate (add it to absPublicRoutes only if that is by design)", route, code)
			}
			continue
		}
		authed++
		code := serve(ri.Method, path, map[string]string{
			cfaccess.CFAccessHeader: "forged",
			"Authorization":         "Bearer " + bearer,
		})
		if code != http.StatusUnauthorized {
			t.Errorf("%s: forged assertion + valid bearer answered %d, want 401 (fail-open)", route, code)
		}
	}
	for _, r := range absPublicRoutes {
		if !slices.Contains(public, r) {
			t.Errorf("%s is listed public but is not registered or now needs a caller: drop it from absPublicRoutes", r)
		}
	}
	// The sweep proves nothing if Register wired only the sign-in surface.
	if authed < 30 {
		t.Fatalf("only %d routes need a caller; the library surface is not wired", authed)
	}
	t.Logf("%d routes need a caller and each refused the forged assertion; %d are public by design", authed, len(public))
	// The bearer itself works: the 401s above come from the assertion.
	if code := serve(http.MethodGet, "/api/me", map[string]string{"Authorization": "Bearer " + bearer}); code != http.StatusOK {
		t.Fatalf("GET /api/me with the bearer alone answered %d, want 200", code)
	}
}
