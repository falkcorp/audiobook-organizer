// file: internal/books/cutover/registered_harness_verdicts_test.go
// guid: c41e7a96-3b58-4d02-9f71-e8a05d6b2c13

package cutover_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The route-by-principal sweep (F4-08 B10d): every route of verdicts.json against
// every principal, on the registered path, compared with what R0 recorded. A cell
// where the answers differ is one of four things, and verdictRows names each:
//
//	classDrift   current HEAD (origin/main) answers as the flipped build does, not as
//	             R0 did: a commit after R0's commit changed the route. Verified from
//	             the route registration and its permission, see
//	             TestRegisteredHarness_R0DriftIsInTheRouteTable. None since F4-08
//	             re-recorded R0 at main f6698f9bf: the reconcile row (ed8d80f4b) and
//	             the reset pair's rows (623da76d3) are R0's own answers now.
//	classKnown   an accepted narrowing, with the ruling that accepted it; and the one
//	             accepted R0-D, flip-A row, the retired rotate stub's 410 (the oracle's
//	             registeredRetiredRotate), which reaches nothing.
//	classB10y    refused by the flipped build where R0 and HEAD admit; not accepted. The
//	             parity assertion for these is in the last commits of the stack (red
//	             until slice B10y lands).
//	classRuling  a narrowing nobody has ruled on yet; the same, in its own commit.
//	classTightening  the auth-off tightening (registeredAuthOffTightening): R0 admitted
//	             the auth-off principal on an Interactive route, the flipped build does
//	             not, deliberately (SEC5-8). Not a verdictRows entry: its own table, held
//	             to the exact refusal code.
//
// The TestRegisteredHarness_EveryVerdictIsR0sOrNamed_* tests (one per verdictPartitions
// entry, plus _AuthOff) fail on a mismatch no row names and
// on a row that no longer mismatches, so the tables cannot go stale in either
// direction: a fix that makes a cell match R0 again must delete its row.
//
// A core-native key (corekey:...) is held to its abk_ twin's verdict: it mismatches
// exactly where its twin does, and the row lists the twin only. The exception is a
// route whose permission a core-minted key can lack while its imported twin holds it
// ambiently (GET /metrics, core:metrics.read): that row names the corekey cells.
//
// The routes the flip deletes (registeredDeletedAtFlip) are not swept: no pattern
// matches them, so a 404 would read as the letter A and compare nothing. They are
// held to "not registered, 404 to every principal" by
// TestRegisteredHarness_DeletedRoutesAreNotRegistered.

type verdictClass int

const (
	classDrift verdictClass = iota
	classKnown
	classB10y
	classRuling
	classTightening
)

type verdictRow struct {
	Method, Route string
	Class         verdictClass
	// Principals are the verdicts.json names whose cell mismatches R0's.
	Principals []string
	Why        string
}

var verdictRows = []verdictRow{
	{Method: "DELETE", Route: "/api/v1/audiobooks/:id/status", Class: classKnown, Principals: []string{"key:fp-worker:settings", "key:fp-worker:users", "key:fp-worker:view"},
		Why: "accepted 11-22 (coordinator): a role-Confined fp-worker key gets no ambient scopes (core:self, core:metrics.read, books:reading) and the route needs one"},
	{Method: "DELETE", Route: "/api/v1/auth/api-keys/:id", Class: classKnown, Principals: []string{"key:fp-worker:settings", "key:fp-worker:users", "key:fp-worker:view"},
		Why: "accepted 11-22 (coordinator): a role-Confined fp-worker key gets no ambient scopes (core:self, core:metrics.read, books:reading) and the route needs one"},
	{Method: "DELETE", Route: "/api/v1/auth/sessions/:id", Class: classKnown, Principals: []string{"key:fp-worker:settings", "key:fp-worker:users", "key:fp-worker:view"},
		Why: "accepted 11-22 (coordinator): a role-Confined fp-worker key gets no ambient scopes (core:self, core:metrics.read, books:reading) and the route needs one"},
	{Method: "DELETE", Route: "/api/v1/books/:id/status", Class: classKnown, Principals: []string{"key:fp-worker:settings", "key:fp-worker:users", "key:fp-worker:view"},
		Why: "accepted 11-22 (coordinator): a role-Confined fp-worker key gets no ambient scopes (core:self, core:metrics.read, books:reading) and the route needs one"},
	{Method: "DELETE", Route: "/api/v1/playlists/:id", Class: classKnown, Principals: []string{"key:fp-worker:settings", "key:fp-worker:users", "key:fp-worker:view"},
		Why: "accepted 11-22 (coordinator): a role-Confined fp-worker key gets no ambient scopes (core:self, core:metrics.read, books:reading) and the route needs one"},
	{Method: "DELETE", Route: "/api/v1/playlists/:id/books/:bookID", Class: classKnown, Principals: []string{"key:fp-worker:settings", "key:fp-worker:users", "key:fp-worker:view"},
		Why: "accepted 11-22 (coordinator): a role-Confined fp-worker key gets no ambient scopes (core:self, core:metrics.read, books:reading) and the route needs one"},
	{Method: "GET", Route: "/api/v1/audiobooks/:id/position", Class: classKnown, Principals: []string{"key:fp-worker:settings", "key:fp-worker:users", "key:fp-worker:view"},
		Why: "accepted 11-22 (coordinator): a role-Confined fp-worker key gets no ambient scopes (core:self, core:metrics.read, books:reading) and the route needs one"},
	{Method: "GET", Route: "/api/v1/audiobooks/:id/state", Class: classKnown, Principals: []string{"key:fp-worker:settings", "key:fp-worker:users", "key:fp-worker:view"},
		Why: "accepted 11-22 (coordinator): a role-Confined fp-worker key gets no ambient scopes (core:self, core:metrics.read, books:reading) and the route needs one"},
	{Method: "GET", Route: "/api/v1/auth/api-keys", Class: classKnown, Principals: []string{"key:fp-worker:settings", "key:fp-worker:users", "key:fp-worker:view"},
		Why: "accepted 11-22 (coordinator): a role-Confined fp-worker key gets no ambient scopes (core:self, core:metrics.read, books:reading) and the route needs one"},
	{Method: "GET", Route: "/api/v1/auth/api-keys/:id", Class: classKnown, Principals: []string{"key:fp-worker:settings", "key:fp-worker:users", "key:fp-worker:view"},
		Why: "accepted 11-22 (coordinator): a role-Confined fp-worker key gets no ambient scopes (core:self, core:metrics.read, books:reading) and the route needs one"},
	{Method: "GET", Route: "/api/v1/auth/me", Class: classKnown, Principals: []string{"key:fp-worker:settings", "key:fp-worker:users", "key:fp-worker:view"},
		Why: "accepted 11-22 (coordinator): a role-Confined fp-worker key gets no ambient scopes (core:self, core:metrics.read, books:reading) and the route needs one"},
	{Method: "GET", Route: "/api/v1/auth/sessions", Class: classKnown, Principals: []string{"key:fp-worker:settings", "key:fp-worker:users", "key:fp-worker:view"},
		Why: "accepted 11-22 (coordinator): a role-Confined fp-worker key gets no ambient scopes (core:self, core:metrics.read, books:reading) and the route needs one"},
	{Method: "GET", Route: "/api/v1/books/:id/position", Class: classKnown, Principals: []string{"key:fp-worker:settings", "key:fp-worker:users", "key:fp-worker:view"},
		Why: "accepted 11-22 (coordinator): a role-Confined fp-worker key gets no ambient scopes (core:self, core:metrics.read, books:reading) and the route needs one"},
	{Method: "GET", Route: "/api/v1/books/:id/state", Class: classKnown, Principals: []string{"key:fp-worker:settings", "key:fp-worker:users", "key:fp-worker:view"},
		Why: "accepted 11-22 (coordinator): a role-Confined fp-worker key gets no ambient scopes (core:self, core:metrics.read, books:reading) and the route needs one"},
	{Method: "GET", Route: "/api/v1/me/:status", Class: classKnown, Principals: []string{"key:fp-worker:settings", "key:fp-worker:users", "key:fp-worker:view"},
		Why: "accepted 11-22 (coordinator): a role-Confined fp-worker key gets no ambient scopes (core:self, core:metrics.read, books:reading) and the route needs one"},
	{Method: "GET", Route: "/api/v1/playlists/:id", Class: classKnown, Principals: []string{"key:fp-worker:settings", "key:fp-worker:users", "key:fp-worker:view"},
		Why: "accepted 11-22 (coordinator): a role-Confined fp-worker key gets no ambient scopes (core:self, core:metrics.read, books:reading) and the route needs one"},
	{Method: "GET", Route: "/api/v1/playlists/:id/export.m3u", Class: classKnown, Principals: []string{"key:fp-worker:settings", "key:fp-worker:users", "key:fp-worker:view"},
		Why: "accepted 11-22 (coordinator): a role-Confined fp-worker key gets no ambient scopes (core:self, core:metrics.read, books:reading) and the route needs one"},
	{Method: "GET", Route: "/metrics", Class: classKnown, Principals: []string{"key:fp-worker:settings", "key:fp-worker:users", "key:fp-worker:view"},
		Why: "accepted 11-22 (coordinator): a role-Confined fp-worker key gets no ambient scopes (core:self, core:metrics.read, books:reading) and the route needs one"},
	{Method: "GET", Route: "/metrics", Class: classKnown, Principals: []string{"corekey:admin:settings", "corekey:admin:users", "corekey:admin:view", "corekey:custom-all:empty", "corekey:custom-all:every", "corekey:custom-subset:empty", "corekey:editor:empty", "corekey:editor:every", "corekey:editor:view", "corekey:viewer:empty", "corekey:viewer:every", "corekey:viewer:view"},
		Why: "F8-04a brief, blocker 10: the kernel /metrics mount requires core:metrics.read, which a core-minted key holds only when minted with it (its imported abk_ twin keeps the ambient scope); the prod scrape key's scope is an owner check at deploy"},
	{Method: "PATCH", Route: "/api/v1/audiobooks/:id/status", Class: classKnown, Principals: []string{"key:fp-worker:settings", "key:fp-worker:users", "key:fp-worker:view"},
		Why: "accepted 11-22 (coordinator): a role-Confined fp-worker key gets no ambient scopes (core:self, core:metrics.read, books:reading) and the route needs one"},
	{Method: "PATCH", Route: "/api/v1/books/:id/status", Class: classKnown, Principals: []string{"key:fp-worker:settings", "key:fp-worker:users", "key:fp-worker:view"},
		Why: "accepted 11-22 (coordinator): a role-Confined fp-worker key gets no ambient scopes (core:self, core:metrics.read, books:reading) and the route needs one"},
	{Method: "POST", Route: "/api/v1/ai/scans", Class: classKnown, Principals: []string{"key:admin:empty", "key:admin:every", "key:custom-all:empty", "key:custom-all:every", "key:custom-subset:empty", "key:editor:empty", "key:editor:every", "session:admin", "session:custom-all", "session:custom-subset", "session:editor", "authoff"}, Why: aiScansOnTheRouterWhy},
	{Method: "POST", Route: "/api/v1/ai/scans/:id/cancel", Class: classKnown, Principals: []string{"key:admin:empty", "key:admin:every", "key:custom-all:empty", "key:custom-all:every", "key:custom-subset:empty", "key:editor:empty", "key:editor:every", "session:admin", "session:custom-all", "session:custom-subset", "session:editor", "authoff"}, Why: aiScansOnTheRouterWhy},
	{Method: "POST", Route: "/api/v1/audiobooks/:id/position", Class: classKnown, Principals: []string{"key:fp-worker:settings", "key:fp-worker:users", "key:fp-worker:view"},
		Why: "accepted 11-22 (coordinator): a role-Confined fp-worker key gets no ambient scopes (core:self, core:metrics.read, books:reading) and the route needs one"},
	{Method: "POST", Route: "/api/v1/audiobooks/:id/status/repair", Class: classKnown, Principals: []string{"key:fp-worker:settings", "key:fp-worker:users", "key:fp-worker:view"},
		Why: "accepted 11-22 (coordinator): a role-Confined fp-worker key gets no ambient scopes (core:self, core:metrics.read, books:reading) and the route needs one"},
	{Method: "POST", Route: "/api/v1/auth/api-keys", Class: classKnown, Principals: []string{"key:fp-worker:settings", "key:fp-worker:users", "key:fp-worker:view"},
		Why: "accepted 11-22 (coordinator): a role-Confined fp-worker key gets no ambient scopes (core:self, core:metrics.read, books:reading) and the route needs one"},
	{Method: "POST", Route: "/api/v1/auth/bootstrap", Class: classKnown, Principals: []string{"anonymous", "authoff", "key:admin:empty", "key:admin:every", "key:admin:settings", "key:admin:users", "key:admin:view", "key:admin:worker", "key:custom-all:empty", "key:custom-all:every", "key:custom-subset:empty", "key:custom-subset:outside", "key:editor:empty", "key:editor:every", "key:editor:settings", "key:editor:users", "key:editor:view", "key:editor:worker", "key:fp-worker:empty", "key:fp-worker:every", "key:fp-worker:settings", "key:fp-worker:users", "key:fp-worker:view", "key:fp-worker:worker", "key:viewer:empty", "key:viewer:every", "key:viewer:settings", "key:viewer:users", "key:viewer:view", "key:viewer:worker", "session:admin", "session:custom-all", "session:custom-subset", "session:custom-unknown", "session:editor", "session:fp-worker", "session:viewer"},
		Why: "accepted 11-22 06:29 (coordinator, bootstrap ruling option 2): under identity the books route refuses every caller up front, 401 invalid bootstrap token, before it reads the body (R0's 400 was the empty probe body); the token is redeemed at core's /api/core/v1/auth/bootstrap and the cutover deletes HEAD's token rows"},
	{Method: "POST", Route: "/api/v1/auth/logout", Class: classKnown, Principals: []string{"key:fp-worker:settings", "key:fp-worker:users", "key:fp-worker:view"},
		Why: "accepted 11-22 (coordinator): a role-Confined fp-worker key gets no ambient scopes (core:self, core:metrics.read, books:reading) and the route needs one"},
	{Method: "POST", Route: "/api/v1/books/:id/position", Class: classKnown, Principals: []string{"key:fp-worker:settings", "key:fp-worker:users", "key:fp-worker:view"},
		Why: "accepted 11-22 (coordinator): a role-Confined fp-worker key gets no ambient scopes (core:self, core:metrics.read, books:reading) and the route needs one"},
	{Method: "POST", Route: "/api/v1/books/:id/status/repair", Class: classKnown, Principals: []string{"key:fp-worker:settings", "key:fp-worker:users", "key:fp-worker:view"},
		Why: "accepted 11-22 (coordinator): a role-Confined fp-worker key gets no ambient scopes (core:self, core:metrics.read, books:reading) and the route needs one"},
	{Method: "POST", Route: "/api/v1/playlists", Class: classKnown, Principals: []string{"key:fp-worker:settings", "key:fp-worker:users", "key:fp-worker:view"},
		Why: "accepted 11-22 (coordinator): a role-Confined fp-worker key gets no ambient scopes (core:self, core:metrics.read, books:reading) and the route needs one"},
	{Method: "POST", Route: "/api/v1/playlists/:id/books", Class: classKnown, Principals: []string{"key:fp-worker:settings", "key:fp-worker:users", "key:fp-worker:view"},
		Why: "accepted 11-22 (coordinator): a role-Confined fp-worker key gets no ambient scopes (core:self, core:metrics.read, books:reading) and the route needs one"},
	{Method: "POST", Route: "/api/v1/playlists/:id/materialize", Class: classKnown, Principals: []string{"key:fp-worker:settings", "key:fp-worker:users", "key:fp-worker:view"},
		Why: "accepted 11-22 (coordinator): a role-Confined fp-worker key gets no ambient scopes (core:self, core:metrics.read, books:reading) and the route needs one"},
	{Method: "POST", Route: "/api/v1/playlists/:id/reorder", Class: classKnown, Principals: []string{"key:fp-worker:settings", "key:fp-worker:users", "key:fp-worker:view"},
		Why: "accepted 11-22 (coordinator): a role-Confined fp-worker key gets no ambient scopes (core:self, core:metrics.read, books:reading) and the route needs one"},
	{Method: "PUT", Route: "/api/v1/playlists/:id", Class: classKnown, Principals: []string{"key:fp-worker:settings", "key:fp-worker:users", "key:fp-worker:view"},
		Why: "accepted 11-22 (coordinator): a role-Confined fp-worker key gets no ambient scopes (core:self, core:metrics.read, books:reading) and the route needs one"},
	{Method: "PATCH", Route: "/api/v1/admin/debug/book-files/:id", Class: classKnown, Principals: []string{"key:admin:empty", "key:admin:every"},
		Why: "ruled (05-rbac 6.2, 4.4 rule 1; 09-abo-on-core 9.2.6; F4-07 golden): books:admin.debug is Sensitive, so an admin's API key, the bootstrap key included, is refused 403 interactive_required on the three debug edit routes; the oracle's registeredRuledNarrowings holds the same cells"},
	{Method: "PATCH", Route: "/api/v1/admin/debug/books/:id", Class: classKnown, Principals: []string{"key:admin:empty", "key:admin:every"},
		Why: "ruled (05-rbac 6.2, 4.4 rule 1; 09-abo-on-core 9.2.6; F4-07 golden): books:admin.debug is Sensitive, so an admin's API key, the bootstrap key included, is refused 403 interactive_required on the three debug edit routes; the oracle's registeredRuledNarrowings holds the same cells"},
	{Method: "POST", Route: "/api/v1/admin/debug/edits/:edit_id/undo", Class: classKnown, Principals: []string{"key:admin:empty", "key:admin:every"},
		Why: "ruled (05-rbac 6.2, 4.4 rule 1; 09-abo-on-core 9.2.6; F4-07 golden): books:admin.debug is Sensitive, so an admin's API key, the bootstrap key included, is refused 403 interactive_required on the three debug edit routes; the oracle's registeredRuledNarrowings holds the same cells"},
	{Method: "GET", Route: "/api/v1/auth/invite/:token", Class: classKnown, Principals: append(slices.Clone(recordedPrincipals), Authoff), Why: goneUnderIdentityWhy + " (R0: 404)"},
	{Method: "POST", Route: "/api/v1/auth/accept-invite", Class: classKnown, Principals: append(slices.Clone(recordedPrincipals), Authoff), Why: goneUnderIdentityWhy + " (R0: 400)"},
	{Method: "POST", Route: "/api/v1/auth/setup", Class: classKnown, Principals: append(slices.Clone(recordedPrincipals), Authoff), Why: goneUnderIdentityWhy + " (R0: 400)"},
	{Method: "POST", Route: "/api/v1/auth/logout", Class: classKnown, Principals: append(slices.Clone(logoutAnswers200), Authoff), Why: goneUnderIdentityWhy + " (R0: 200)"},
	{Method: "GET", Route: "/api/v1/auth/sessions", Class: classKnown, Principals: slices.Clone(logoutAnswers200), Why: goneUnderIdentityWhy + " (R0: 200; the auth-disabled principal is refused as at R0)"},
	{Method: "POST", Route: "/api/v1/auth/api-keys/:id/rotate", Class: classKnown, Principals: registeredRetiredRotate.rows[0].who,
		Why: "retired stub: 410 to every caller once the credential guard is gone (approved reach contract 11-22; R0's 403 was HEAD's credential guard in front of the 410; nothing is minted); the oracle's registeredRetiredRotate holds the same 35 cells"},
	{Method: "POST", Route: "/api/v1/update/apply", Class: classKnown, Principals: []string{"session:admin"}, Why: updateApplyStateWhy},
}

// authOffTightening is a route that R0 recorded as open to the auth-off principal and
// the flipped build refuses it: the deliberate auth-off tightening of SEC5-8 (05-rbac
// §4.11(a), 05-authn §4.11, R2's release note 09-abo-on-core.md §9.2.6). HEAD's
// credential guard is a pass-through with auth off, and the auth-disabled principal is
// non-interactive, so a route whose guard is Interactive refuses it. These are expected
// differences, not defects; each cell is held to its exact answer by
// TestRegisteredHarness_AuthOffTighteningRefusesInteractiveRoutes.
type authOffTightening struct {
	Method, Route string
	// Code is the refusal's code: interactive_required from stage 13, or FORBIDDEN where
	// the handler itself refuses.
	Code string
}

// authOffTightenings flattens the oracle's registeredAuthOffTightening table
// (registered_reach_eval_test.go: the one source of the 10 cells, each row with its
// citation) into the route-and-code pairs the sweep and the exact-refusal test read.
func authOffTightenings() []authOffTightening {
	var out []authOffTightening
	for _, row := range registeredAuthOffTightening.rows {
		for _, r := range row.routes {
			method, route, _ := strings.Cut(r, " ")
			out = append(out, authOffTightening{Method: method, Route: route, Code: row.code})
		}
	}
	return out
}

// recordedRoute is one row of verdicts.json.
type recordedRoute struct {
	Method    string `json:"method"`
	Path      string `json:"path"`
	ProbePath string `json:"probe_path"`
	Verdict   string `json:"verdict"`
	Status    []int  `json:"status"`
}

// differsFromR0 reports whether an answer is not R0's for principal i of r: its
// letter is not the recorded one, or its status is in another class (StatusClass)
// than the recorded status. The class is what sees a route that moved from 200 to
// 410 with the letter A twice.
func (r recordedRoute) differsFromR0(i int, res Result) bool {
	return res.Verdict() != r.Verdict[i] || StatusClass(r.Status[i]) != res.Class()
}

// recordedVerdicts reads R0's recorded routes and the principal order of their
// verdict strings.
func recordedVerdicts(t testing.TB) (principals []string, routes []recordedRoute) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), reachRel, "verdicts.json"))
	if err != nil {
		t.Fatal(err)
	}
	var vf struct {
		Principals []string        `json:"principals"`
		Routes     []recordedRoute `json:"routes"`
	}
	if err := json.Unmarshal(raw, &vf); err != nil {
		t.Fatal(err)
	}
	return vf.Principals, vf.Routes
}

// recordedRequest is the request R0's recorder sent for r as p (the oracle's
// probeRequest): the probe path, an empty JSON object for a writing method (two
// config routes get the body their handlers refuse before any write), and for the
// public invite routes a token of p's own. A cell sent any other way compares a
// different request with R0's answer: with no body, POST /auth/api-keys refuses
// every API key before its handler runs (apiKeyCreateForAnotherUser fails closed on
// a body it cannot decode), where R0's {} reached the handler's 400.
func recordedRequest(r recordedRoute, p *Principal) (path string, body any) {
	return probeRequest(r.Method, r0Route{Method: r.Method, Path: r.Path, ProbePath: r.ProbePath}, p.Name)
}

// bootAsRecorded boots the registered path over the corpus as R0 recorded it: the
// stored settings blob has deluge_discovery_enabled and fingerprint_remote_workers_enabled
// on, as the oracle's boots do (seedRecordedFlags). With discovery off, GET /deluge/discover and its import answer 403
// "deluge discovery is disabled" to every principal from inside the handler, so a
// cell would compare a setting, not reach.
func bootAsRecorded(t *testing.T, authOff bool) *Registered {
	t.Helper()
	recordedEnvironment(t)
	return bootRegistered(t, registeredConfig{AuthOff: authOff, Seed: seedRecordedFlags})
}

// sweepCells runs every recorded route as every principal of the boot that has a
// recorded name (a core key under its twin's) and calls cell with the answer and
// whether it differs from R0's (differsFromR0). The session-ending routes go last: logging out is what they do.
func sweepCells(t *testing.T, h *Registered, only func(*Principal) bool, cell func(r recordedRoute, p *Principal, res Result, differs bool)) {
	t.Helper()
	principals, routes := recordedVerdicts(t)
	ends := func(path string) bool {
		return strings.Contains(path, "logout") || strings.Contains(path, "password") || strings.Contains(path, "sessions")
	}
	for pass := 0; pass < 2; pass++ {
		for _, r := range routes {
			if ends(r.Path) != (pass == 1) || deletedAtFlip(r.Method, r.Path) {
				continue
			}
			for _, p := range h.Principals {
				i := slices.Index(principals, p.Recorded())
				if i < 0 || !only(p) {
					continue
				}
				path, body := recordedRequest(r, p)
				res, err := h.Do(p, r.Method, path, body)
				if err != nil {
					// The ABS surface (OwnAuth) is not a stage-12/13 route; its cells
					// are in the ABS tests.
					if errors.Is(err, ErrOwnAuth) {
						continue
					}
					t.Fatalf("%s %s as %s: %v", r.Method, r.Path, p.Name, err)
				}
				cell(r, p, res, r.differsFromR0(i, res))
			}
		}
	}
}

// sweepMismatches lists the cells of a boot whose verdict or status class is not R0's, keyed
// "METHOD route|principal" with a core key under its own name.
func sweepMismatches(t *testing.T, h *Registered, only func(*Principal) bool) map[string]Result {
	t.Helper()
	got := map[string]Result{}
	sweepCells(t, h, only, func(r recordedRoute, p *Principal, res Result, differs bool) {
		if differs {
			got[r.Method+" "+r.Path+"|"+p.Name] = res
		}
	})
	return got
}

// expected expands verdictRows into the cells they name, keyed like
// sweepMismatches: each abk_ principal with its core twin where it has one. The
// auth-off tightening's cells are included when classTightening is asked for.
func expected(h *Registered, classes ...verdictClass) map[string]*verdictRow {
	out := map[string]*verdictRow{}
	if slices.Contains(classes, classTightening) {
		for _, tt := range authOffTightenings() {
			out[tt.Method+" "+tt.Route+"|"+Authoff] = &verdictRow{Method: tt.Method, Route: tt.Route, Class: classTightening, Principals: []string{Authoff}, Why: "auth-off tightening (SEC5-8)"}
		}
	}
	for i := range verdictRows {
		row := &verdictRows[i]
		if !slices.Contains(classes, row.Class) {
			continue
		}
		for _, name := range row.Principals {
			out[row.Method+" "+row.Route+"|"+name] = row
			if twin := coreKeyName(name); h.byName[twin] != nil {
				out[row.Method+" "+row.Route+"|"+twin] = row
			}
		}
	}
	return out
}

// verdictPartition is one slice of the auth-on sweep: the principals whose recorded
// name Owns. The sweep was one top-level test of about 805 s under -race, and the CI
// fixture planner hash-slices whole top-level tests, so it could not be balanced;
// each partition is its own top-level test over the one shared table (verdictRows,
// expected, sweepMismatches), with its own boot. Owns is read by the sweep tests and
// by TestRegisteredHarness_VerdictPartitionsCoverEveryPrincipal, so the cover check
// and the sweep cannot disagree about who is in which partition.
//
// Owns takes the recorded name (Principal.Recorded), never the principal's own, so a
// core-native key (corekey:...) is judged in the partition of its abk_ twin, with its
// twin's verdictRows row.
type verdictPartition struct {
	Test string
	Owns func(recorded string) bool
}

var verdictPartitions = []verdictPartition{
	{"TestRegisteredHarness_EveryVerdictIsR0sOrNamed_Sessions", func(n string) bool { return strings.HasPrefix(n, "session:") }},
	{"TestRegisteredHarness_EveryVerdictIsR0sOrNamed_AdminKeys", func(n string) bool { return strings.HasPrefix(n, "key:admin:") }},
	{"TestRegisteredHarness_EveryVerdictIsR0sOrNamed_EditorKeys", func(n string) bool { return strings.HasPrefix(n, "key:editor:") }},
	{"TestRegisteredHarness_EveryVerdictIsR0sOrNamed_ViewerAndCustomKeys", func(n string) bool {
		return strings.HasPrefix(n, "key:viewer:") || strings.HasPrefix(n, "key:custom-")
	}},
	{"TestRegisteredHarness_EveryVerdictIsR0sOrNamed_FpWorkerKeysAndAnonymous", func(n string) bool {
		return strings.HasPrefix(n, "key:fp-worker:") || n == Anonymous
	}},
}

// inPartition is the sweep's principal filter for one auth-on partition.
func inPartition(part verdictPartition) func(*Principal) bool {
	return func(p *Principal) bool { return p != nil && p.Kind != "authoff" && part.Owns(p.Recorded()) }
}

// partitionProblems lists what is wrong with how parts divide the recorded names of
// the auth-on boot: a name no partition owns (its cells would be judged nowhere), a
// name two partitions own (judged twice), and a partition that owns none.
func partitionProblems(names []string, parts []verdictPartition) []string {
	var out []string
	owned := make([]int, len(parts))
	for _, n := range names {
		var owners []string
		for i, part := range parts {
			if part.Owns(n) {
				owners = append(owners, part.Test)
				owned[i]++
			}
		}
		switch len(owners) {
		case 0:
			out = append(out, n+": no verdict partition owns this principal, so its cells are swept by no test: add it to a partition in verdictPartitions")
		case 1:
		default:
			out = append(out, n+": owned by "+strings.Join(owners, " and ")+": its cells would be judged twice")
		}
	}
	for i, part := range parts {
		if owned[i] == 0 {
			out = append(out, part.Test+": owns no principal of the auth-on boot")
		}
	}
	return out
}

// checkVerdicts is the sweep of one boot over the principals only selects: every
// cell's verdict is R0's, or verdictRows names it, and every cell verdictRows names
// for a selected principal does mismatch. The route table is the registered one, so a
// route added or re-permissioned after R0 shows as an unexplained cell. A verdictRows
// cell is judged in the partition that owns its principal and in no other (the second
// loop skips the cells of principals outside only), so the union of the partitions is
// the whole auth-on sweep.
func checkVerdicts(t *testing.T, h *Registered, only func(*Principal) bool) {
	t.Helper()
	all := []verdictClass{classDrift, classKnown, classB10y, classRuling, classTightening}
	want := expected(h, all...)
	got := sweepMismatches(t, h, only)
	for cell, res := range got {
		if want[cell] == nil {
			t.Errorf("%s: answers differently from R0 and no verdictRows entry names it (%d %s)", cell, res.Status, res.Code)
		}
	}
	for cell, row := range want {
		if !only(h.byName[cell[strings.LastIndex(cell, "|")+1:]]) {
			continue
		}
		if _, ok := got[cell]; !ok {
			t.Errorf("%s: verdictRows names it (%s) but it answers as R0 did: delete it from the row", cell, row.Why)
		}
	}
}

// sweepPartition boots the auth-on harness as R0 recorded it and sweeps one partition.
func sweepPartition(t *testing.T, test string) {
	t.Helper()
	i := slices.IndexFunc(verdictPartitions, func(p verdictPartition) bool { return p.Test == test })
	if i < 0 {
		t.Fatalf("%s is not in verdictPartitions", test)
	}
	checkVerdicts(t, bootAsRecorded(t, false), inPartition(verdictPartitions[i]))
}

// The auth-on sweep, one top-level test per partition of verdictPartitions (the
// planner places whole top-level tests; each is under 600 s projected on a GitHub
// runner). Their union is the auth-on half of the old
// TestRegisteredHarness_EveryVerdictIsR0sOrNamed, which
// TestRegisteredHarness_VerdictPartitionsCoverEveryPrincipal keeps true.

func TestRegisteredHarness_EveryVerdictIsR0sOrNamed_Sessions(t *testing.T) {
	sweepPartition(t, "TestRegisteredHarness_EveryVerdictIsR0sOrNamed_Sessions")
}

func TestRegisteredHarness_EveryVerdictIsR0sOrNamed_AdminKeys(t *testing.T) {
	sweepPartition(t, "TestRegisteredHarness_EveryVerdictIsR0sOrNamed_AdminKeys")
}

func TestRegisteredHarness_EveryVerdictIsR0sOrNamed_EditorKeys(t *testing.T) {
	sweepPartition(t, "TestRegisteredHarness_EveryVerdictIsR0sOrNamed_EditorKeys")
}

func TestRegisteredHarness_EveryVerdictIsR0sOrNamed_ViewerAndCustomKeys(t *testing.T) {
	sweepPartition(t, "TestRegisteredHarness_EveryVerdictIsR0sOrNamed_ViewerAndCustomKeys")
}

func TestRegisteredHarness_EveryVerdictIsR0sOrNamed_FpWorkerKeysAndAnonymous(t *testing.T) {
	sweepPartition(t, "TestRegisteredHarness_EveryVerdictIsR0sOrNamed_FpWorkerKeysAndAnonymous")
}

// TestRegisteredHarness_EveryVerdictIsR0sOrNamed_AuthOff is the auth-off sweep: the one
// principal of that boot, held to the same rule (about 65 s under -race on u0, so not
// split).
func TestRegisteredHarness_EveryVerdictIsR0sOrNamed_AuthOff(t *testing.T) {
	checkVerdicts(t, bootAsRecorded(t, true), func(p *Principal) bool { return p != nil && p.Kind == "authoff" })
}

// TestRegisteredHarness_VerdictPartitionsCoverEveryPrincipal holds the partitions to
// the sweep they replace: every principal of the auth-on boot that has a recorded name
// is owned by exactly one partition, and no partition is empty. A principal class a
// future recording adds, which no partition's Owns matches, fails here by name instead
// of being swept by nothing. It boots the auth-on harness once and sweeps nothing (a
// boot, not a sweep, is cheap), so the set it checks is the one sweepCells iterates:
// h.Principals filtered by a recorded name in verdicts.json and by Kind != authoff,
// the filter inPartition applies. The recorded list is read too, so a recorded name the
// boot does not make a principal for is caught as well.
func TestRegisteredHarness_VerdictPartitionsCoverEveryPrincipal(t *testing.T) {
	h := bootAsRecorded(t, false)
	recorded, _ := recordedVerdicts(t)
	var names []string
	for _, p := range h.Principals {
		if p == nil || p.Kind == "authoff" || !slices.Contains(recorded, p.Recorded()) {
			continue
		}
		if !slices.Contains(names, p.Recorded()) { // a core key shares its twin's name
			names = append(names, p.Recorded())
		}
	}
	for _, n := range recorded {
		if n != Authoff && !slices.Contains(names, n) {
			t.Errorf("%s is in verdicts.json but the auth-on boot has no principal for it", n)
		}
	}
	for _, problem := range partitionProblems(names, verdictPartitions) {
		t.Error(problem)
	}
}

// deletedAtFlip reports whether R0's route is one the flip deletes
// (registeredDeletedAtFlip).
func deletedAtFlip(method, route string) bool {
	return slices.ContainsFunc(registeredDeletedAtFlip, func(d unregisteredRoute) bool {
		return d.route == method+" "+route
	})
}

// TestRegisteredHarness_DeletedRoutesAreNotRegistered holds the routes the sweep
// skips (registeredDeletedAtFlip) to what the flip does with them: no registered
// pattern matches them on either boot, and every principal of the boot is answered
// the listed status (404, or 301 for GET /api/events) with no session cookie. A route re-mounted under identity fails here by name,
// without the oracle's full sweep.
func TestRegisteredHarness_DeletedRoutesAreNotRegistered(t *testing.T) {
	if len(registeredDeletedAtFlip) != 2+32+1+4+2+2+6 {
		t.Fatalf("%d deleted routes listed, want the 2 of spec step 3, the 32 of the tasks flip, F6-03's GET /api/events, the 4 of the backup flip, the 2 of the diagnostics flip, the 2 of the library flip and the 6 of the plugins flip", len(registeredDeletedAtFlip))
	}
	for _, boot := range []struct {
		name    string
		authOff bool
	}{{"auth on", false}, {"auth off", true}} {
		t.Run(boot.name, func(t *testing.T) {
			h := bootRegistered(t, registeredConfig{AuthOff: boot.authOff})
			for _, d := range registeredDeletedAtFlip {
				method, route, _ := strings.Cut(d.route, " ")
				path := probePathFor(t, method, route)
				if ri := h.match(method, strings.SplitN(path, "?", 2)[0]); ri != nil {
					t.Errorf("%s is registered under identity as %s %s (%s)", d.route, ri.Method, ri.Pattern, d.why)
					continue
				}
				asked := 0
				for _, p := range h.Principals {
					if p == nil || (p.Kind == "authoff") != boot.authOff {
						continue
					}
					_, body := recordedRequest(recordedRoute{Method: method, Path: route, ProbePath: path}, p)
					res, err := h.Do(p, method, path, body)
					if err != nil {
						t.Errorf("%s as %s: %v", d.route, p.Name, err)
						continue
					}
					asked++
					if res.Status != d.status {
						t.Errorf("%s as %s: %d %s, want %d (%s)", d.route, p.Name, res.Status, res.excerpt(), d.status, d.why)
					}
					if ck := res.Header.Values("Set-Cookie"); len(ck) > 0 {
						t.Errorf("%s as %s: the deleted route set a cookie %v", d.route, p.Name, ck)
					}
				}
				if asked == 0 {
					t.Errorf("%s: no principal was asked", d.route)
				}
			}
		})
	}
}

// TestRegisteredHarness_R0DriftIsInTheRouteTable ties the classDrift rows to the
// code: the two facts they rest on are read from the routes the flipped build
// registers. R0's recording was v0.223.0 when they were written; since F4-08 it
// is main at f6698f9bf, which carries both commits, so no drift row is left and
// the facts stay pinned here as what the re-recording absorbed.
func TestRegisteredHarness_R0DriftIsInTheRouteTable(t *testing.T) {
	h := bootRegistered(t, registeredConfig{})
	ri := h.match(http.MethodPost, "/api/v1/operations/reconcile")
	if ri == nil || !strings.Contains(ri.Perm.String(), "settings.manage") {
		t.Errorf("POST /operations/reconcile: %+v, want a settings.manage permission (ed8d80f4b)", ri)
	}
	for _, route := range []string{"/api/v1/system/reset", "/api/v1/system/factory-reset"} {
		if ri := h.match(http.MethodPost, route); ri != nil {
			t.Errorf("POST %s is registered (%s): the reset runs only offline since it was removed from wire_system_routes.go", route, ri.Pattern)
		}
	}
	for _, row := range verdictRows {
		if row.Class == classDrift && !strings.HasPrefix(row.Why, "R0 drift:") {
			t.Errorf("%s %s: a drift row must say what changed", row.Method, row.Route)
		}
	}
}

// TestRegisteredHarness_AuthOffTighteningRefusesInteractiveRoutes holds each cell of
// registeredAuthOffTightening to its exact refusal on the auth-off boot (the sweep
// shows only that the verdict differs from R0's). That an operator can turn auth on and
// then reach these routes is TestRegisteredHarness_AuthOnByTheOperatorOverAStoredOff.
func TestRegisteredHarness_AuthOffTighteningRefusesInteractiveRoutes(t *testing.T) {
	off := bootRegistered(t, registeredConfig{AuthOff: true})
	cells := authOffTightenings()
	if len(cells) != registeredAuthOffTightening.want {
		t.Fatalf("the tightening table flattens to %d cells, its rows claim %d", len(cells), registeredAuthOffTightening.want)
	}
	for _, tt := range cells {
		ri := off.match(tt.Method, probePathFor(t, tt.Method, tt.Route))
		if ri == nil {
			t.Errorf("%s %s: not registered", tt.Method, tt.Route)
			continue
		}
		res, err := off.Do(off.Principal(Authoff), tt.Method, probePathFor(t, tt.Method, tt.Route), nil)
		if err != nil {
			t.Errorf("%s %s: %v", tt.Method, tt.Route, err)
			continue
		}
		if !off.Refused(res, http.StatusForbidden, tt.Code) {
			t.Errorf("%s %s as auth-off: %d %s, want 403 %s", tt.Method, tt.Route, res.Status, res.excerpt(), tt.Code)
		}
	}
}

// probePathFor is the recorded probe path of a route (its :params filled).
func probePathFor(t testing.TB, method, route string) string {
	t.Helper()
	_, routes := recordedVerdicts(t)
	for _, r := range routes {
		if r.Method == method && r.Path == route {
			return r.ProbePath
		}
	}
	t.Fatalf("%s %s is not a recorded route", method, route)
	return ""
}
