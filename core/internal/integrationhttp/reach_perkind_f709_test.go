// file: core/internal/integrationhttp/reach_perkind_f709_test.go
// version: 0.1.0
// guid: 5c1d8e37-92a4-4b60-a3f8-0e6b7d2c41a9
// last-edited: 2026-11-28

package integrationhttp

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/falkcorp/mediacore/httpapi"
	"github.com/falkcorp/mediacore/integrations"
	"github.com/falkcorp/mediacore/rbac"
)

// F7-09 round 2: the per-kind cells. One route serves every kind, so the rule
// that differs by kind is the handler's lookup (probeReach, kindreach.go); these
// cells run each of the five kinds through the real routes as the principals of
// the reach table (docs/plans/platform-core/f7-09-integrations-per-kind-reach.md)
// and pin every row of it.

// kindFixture is one kind's adapter and a body for it.
type kindFixture struct {
	kind    integrations.Kind
	adapter integrations.AdapterID
	// health and test are what core answers for each probe of the kind.
	health, test probeWant
}

// probeWant is the table's row for one kind and probe: served, or the 404. The
// legacy route a 404 names is not core's to know: the application passes it
// (WithLegacyRoutes), here testLegacy.
type probeWant struct{ served bool }

func (k kindFixture) want(p probe) probeWant {
	if p == probeTest {
		return k.test
	}
	return k.health
}

var servedWant = probeWant{served: true}

func kindFixtures() []kindFixture {
	return []kindFixture{
		{kind: integrations.KindAI, adapter: sage, health: servedWant},
		{kind: integrations.KindDownload, adapter: seeder},
		{kind: integrations.KindIndexer, adapter: finder},
		{kind: integrations.KindMetadata, adapter: oracle, test: servedWant},
		{kind: integrations.KindNotify, adapter: batsignal, health: servedWant},
	}
}

// testLegacy is what the tests' application passes WithLegacyRoutes. Core holds
// no route text of its own (TestReach_NoLegacyOption_NamesNoRoute), so the cells
// give it Gotham's: a route that is alive in this city, and what it waits for.
// The kinds with no entry (indexer, and the served probes) have no legacy route.
var testLegacy = map[integrations.Kind]KindLegacy{
	integrations.KindAI: {
		Test: LegacyRoute{Route: "POST /gotham/sage/probe", Until: "the commissioner rules on who may reach it"},
	},
	integrations.KindDownload: {
		Health: LegacyRoute{Route: "GET /gotham/seeder/status", Until: "the co-requirement lands"},
		Test:   LegacyRoute{Route: "POST /gotham/seeder/probe", Until: "the co-requirement lands"},
	},
	integrations.KindMetadata: {
		Health: LegacyRoute{Route: "GET /gotham/oracle/holds", Until: "a core route can express the oracle's view"},
	},
}

// legacy is the legacy route testLegacy gives the kind's probe, the zero value
// when it gives none.
func (k kindFixture) legacy(p probe) LegacyRoute {
	if p == probeTest {
		return testLegacy[k.kind].Test
	}
	return testLegacy[k.kind].Health
}

// wantNotServed fails t unless p is the 404 of a probe core does not serve for
// kind: not_found, with a Detail that names lr when the application gave one and
// otherwise says only that core does not serve it yet.
func wantNotServed(t *testing.T, p httpapi.Problem, kind integrations.Kind, lr LegacyRoute, who string) {
	t.Helper()
	want := "core does not serve this for kind " + string(kind) + " yet"
	if lr.Route != "" {
		want = "this is served by the legacy route " + lr.Route + " until " + lr.Until
	}
	if p.Code != "not_found" || p.Detail != want {
		t.Errorf("%s: problem = code %q detail %q, want not_found %q", who, p.Code, p.Detail, want)
	}
}

// body is a non-secret body for the kind, id empty for a replace or an unsaved test.
func (k kindFixture) body(id string) IntegrationInstanceBody {
	if k.kind == integrations.KindNotify {
		return signalBody(id, "http://192.0.2.30/", "")
	}
	return IntegrationInstanceBody{
		ID: id, Adapter: string(k.adapter), Name: "Gotham " + string(k.kind), Enabled: truth(),
		Settings: map[string]any{"host": "192.0.2.30", "port": float64(8080)},
	}
}

func (k kindFixture) base() string { return "/integrations/" + string(k.kind) }

// allKindsEnv is an env with an adapter of every kind and a stored instance
// "gotham-<kind>" of each.
func allKindsEnv(t *testing.T) *env {
	t.Helper()
	e := newEnvKinds(t, true)
	for _, k := range kindFixtures() {
		e.create(t, adminCtx(), string(k.kind), k.body("gotham-"+string(k.kind)))
	}
	return e
}

func instanceOf(k kindFixture) string { return "gotham-" + string(k.kind) }

// TestKindReach_EveryKindIsDecided is the exhaustiveness cell: every kind in
// integrations.Kinds() has a case in probeReach (known) for both probes, and the
// decision is the table's. A kind added to integrations.Kinds() without a row in
// the per-kind table and a case here fails by name.
func TestKindReach_EveryKindIsDecided(t *testing.T) {
	fixtures := map[integrations.Kind]kindFixture{}
	for _, k := range kindFixtures() {
		fixtures[k.kind] = k
	}
	for _, kind := range integrations.Kinds() {
		fx, ok := fixtures[kind]
		if !ok {
			t.Errorf("kind %s has no fixture: add it to the per-kind table and to kindFixtures", kind)
			continue
		}
		for _, p := range []probe{probeHealth, probeTest} {
			r := probeReach(kind, p)
			if !r.known {
				t.Errorf("probeReach(%s, %d) has no case: decide it in the per-kind table", kind, p)
			}
			w := fx.want(p)
			if r.served != w.served {
				t.Errorf("probeReach(%s, %d).served = %v, want %v", kind, p, r.served, w.served)
			}
			if r.served && r.req.String() != instancePerm().String() {
				t.Errorf("probeReach(%s, %d) asks %s, want the instance requirement %s", kind, p, r.req, instancePerm())
			}
		}
	}
	if len(fixtures) != len(integrations.Kinds()) {
		t.Errorf("%d fixtures for %d kinds", len(fixtures), len(integrations.Kinds()))
	}
	if r := probeReach(integrations.Kind("gadgets"), probeHealth); r.known || r.served {
		t.Errorf("a kind that is none is known or served: %+v", r)
	}
}

// probeCall is one probe request to a kind.
type probeCall struct {
	name, method, path string
	body               func() any
	probe              probe
}

func probeCalls(k kindFixture) []probeCall {
	id := instanceOf(k)
	return []probeCall{
		{name: "health", method: http.MethodGet, path: k.base() + "/instances/" + id + "/health", probe: probeHealth},
		{name: "test of an instance", method: http.MethodPost, path: k.base() + "/instances/" + id + "/test", probe: probeTest,
			body: func() any { return k.body("") }},
		{name: "test of an unsaved body", method: http.MethodPost, path: k.base() + "/test", probe: probeTest,
			body: func() any { return k.body("") }},
	}
}

// TestReach_HealthAndTestPerKind runs the health and the two test routes of every
// kind as the principals that reach the handler (the floor holders). For ai and
// notify health, and for metadata's test, the settings atom (as a session and as an
// API key) and core:admin reach it and the integrations atom is refused by the
// backstop; for download and indexer, and for the ai and notify tests, every one
// of them gets the 404 (those with a legacy route name it), core:admin included. A caller below the floor is
// the router's 403 for every kind, whatever the kind.
func TestReach_HealthAndTestPerKind(t *testing.T) {
	// reachAuthOff is at the floor too: the auth-disabled checker drops a requirement's
	// AuthRequired scopes (05-rbac 4.11) and none of core's seven is one, so it
	// satisfies the floor and the instance requirement, as passes below reads it from
	// the real checker rather than assuming it.
	atFloor := []reachCaller{reachSettingsAtom, reachSettingsKey, reachAdminOnly, reachIntegrationsAtom, reachIntegrationsKey, reachNativeTwoScopes, reachAuthOff}
	belowFloor := []reachCaller{reachReadOnly, reachSettingsScopeOnly, reachNoScope}
	passes := func(c reachCaller) bool { return c.principal(reachCatalog(t)).Perms.Satisfies(instancePerm()) }
	for _, k := range kindFixtures() {
		for _, call := range probeCalls(k) {
			t.Run(string(k.kind)+"/"+call.name, func(t *testing.T) {
				e := allKindsEnv(t)
				for _, c := range atFloor {
					rec := reachDo(t, reachRouter(t, e, c, nil), call.method, call.path, call.body)
					switch {
					case !k.want(call.probe).served:
						if rec.Code != http.StatusNotFound {
							t.Errorf("as %s = %d %s, want 404: core does not serve %s %s", c.name, rec.Code, rec.Body.String(), k.kind, call.name)
							continue
						}
						wantNotServed(t, problemOf(t, rec), k.kind, k.legacy(call.probe), "as "+c.name)
					case passes(c):
						if rec.Code != http.StatusOK {
							t.Errorf("as %s = %d %s, want 200", c.name, rec.Code, rec.Body.String())
						}
					default:
						if rec.Code != http.StatusForbidden {
							t.Errorf("as %s = %d %s, want the backstop's 403", c.name, rec.Code, rec.Body.String())
							continue
						}
						wantBackstop(t, problemOf(t, rec), instancePerm(), c)
					}
				}
				for _, c := range belowFloor {
					rec := reachDo(t, reachRouter(t, e, c, nil), call.method, call.path, call.body)
					if rec.Code != http.StatusForbidden {
						t.Errorf("below the floor, as %s = %d %s, want the router's 403", c.name, rec.Code, rec.Body.String())
						continue
					}
					if p := problemOf(t, rec); p.Required != string(integrations.ManagePerm) {
						t.Errorf("below the floor, as %s: required %q, want %s", c.name, p.Required, integrations.ManagePerm)
					}
				}
			})
		}
	}
}

// TestReach_DownloadHealthIs404ForEveryPrincipal is the S4a cell: core serves no
// health for kind=download, for any principal that passes stage 13, core:admin
// included, whether the instance exists or not (the 404 comes before the lookup,
// so it says nothing about which instances exist). The settings atom must not
// gain /deluge/status's reach, and the integrations atom keeps it on the legacy
// route.
func TestReach_DownloadHealthIs404ForEveryPrincipal(t *testing.T) {
	e := allKindsEnv(t)
	for _, c := range []reachCaller{reachAdminOnly, reachSettingsAtom, reachSettingsKey, reachIntegrationsAtom, reachIntegrationsKey, reachNativeTwoScopes, reachAuthOff} {
		for _, id := range []string{"gotham-download", "no-such-seeder"} {
			rec := reachDo(t, reachRouter(t, e, c, nil), http.MethodGet, "/integrations/download/instances/"+id+"/health", nil)
			if rec.Code != http.StatusNotFound {
				t.Errorf("as %s, %s: %d %s, want 404", c.name, id, rec.Code, rec.Body.String())
				continue
			}
			wantNotServed(t, problemOf(t, rec), integrations.KindDownload, testLegacy[integrations.KindDownload].Health, "as "+c.name+", "+id)
		}
	}
}

// TestReach_SettingsKeyWritesNonSecretConfigPerKind is the S4d cell: at HEAD a
// settings.manage API key writes every kind's non-secret config through
// PUT /config (internal/books boot probe, recorded in the per-kind table), so
// core must still let a non-interactive key create and replace an instance of
// every kind, and must not put Guards.Interactive on either route. The
// integrations atom as a key is refused for every kind. Secret fields are
// #5073's gate (admin and interactive), not asserted here: the bodies carry none.
func TestReach_SettingsKeyWritesNonSecretConfigPerKind(t *testing.T) {
	for ri := range registered(t).Routes() {
		if (ri.Name == "createIntegrationInstance" || ri.Name == "updateIntegrationInstance") && ri.Guards != (httpapi.Guards{}) {
			t.Errorf("%s has guards %+v: a settings-atom API key wrote this config at HEAD", ri.Name, ri.Guards)
		}
	}
	for _, k := range kindFixtures() {
		t.Run(string(k.kind), func(t *testing.T) {
			e := newEnvKinds(t, true)
			h := reachRouter(t, e, reachSettingsKey, nil)
			rec := reachDo(t, h, http.MethodPost, k.base()+"/instances", func() any { return k.body("batcave-" + string(k.kind)) })
			if rec.Code != http.StatusCreated {
				t.Fatalf("settings-atom key create = %d %s, want 201", rec.Code, rec.Body.String())
			}
			var got IntegrationInstance
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			put := func() any {
				b := k.body("")
				b.Name = "Gotham " + string(k.kind) + " moved"
				b.Version = got.Version
				return replaceOf(b)
			}
			if rec := reachDo(t, h, http.MethodPut, k.base()+"/instances/batcave-"+string(k.kind), put); rec.Code != http.StatusOK {
				t.Errorf("settings-atom key replace = %d %s, want 200", rec.Code, rec.Body.String())
			}
			rec = reachDo(t, reachRouter(t, e, reachIntegrationsKey, nil), http.MethodPost, k.base()+"/instances",
				func() any { return k.body("batcave-other-" + string(k.kind)) })
			if rec.Code != http.StatusForbidden {
				t.Errorf("integrations-atom key create = %d %s, want 403", rec.Code, rec.Body.String())
			}
			if _, ok := e.reg.Config(integrations.Ref{Kind: k.kind, Instance: integrations.InstanceID("batcave-other-" + string(k.kind))}); ok {
				t.Error("the refused create was applied")
			}
		})
	}
}

// everyPrincipal is every caller shape of the reach table, the auth-disabled
// principal included.
func everyPrincipal() []reachCaller {
	return []reachCaller{reachAdminOnly, reachSettingsAtom, reachSettingsKey, reachIntegrationsAtom, reachIntegrationsKey,
		reachNativeTwoScopes, reachAuthOff}
}

// wantTestIs404ForEveryPrincipal runs both test routes of kind as every principal
// of the table, for a stored instance and for one that does not exist: a principal
// that passes the floor gets the 404 (the answer comes before the instance lookup,
// so it says nothing about which instances exist), and one that does not gets the
// router's 403. Whether a principal passes the floor is asked of the real
// authorizer. No probe is sent and no test is recorded.
func wantTestIs404ForEveryPrincipal(t *testing.T, kind integrations.Kind) {
	t.Helper()
	var k kindFixture
	for _, f := range kindFixtures() {
		if f.kind == kind {
			k = f
		}
	}
	if k.kind != kind {
		t.Fatalf("no fixture for kind %s", kind)
	}
	if k.want(probeTest).served {
		t.Fatalf("the fixture says core serves the %s test: this cell is for a kind whose test is 404", kind)
	}
	e := allKindsEnv(t)
	cat := reachCatalog(t)
	instance := probeCalls(k)[1]
	missing := instance
	missing.path = k.base() + "/instances/no-such-" + string(kind) + "/test"
	for _, call := range []probeCall{instance, missing, probeCalls(k)[2]} {
		for _, c := range everyPrincipal() {
			rec := reachDo(t, reachRouter(t, e, c, nil), call.method, call.path, call.body)
			if !c.principal(cat).Perms.Satisfies(floorPerm()) {
				if rec.Code != http.StatusForbidden || problemOf(t, rec).Required != string(integrations.ManagePerm) {
					t.Errorf("%s as %s = %d %s, want the router's 403 naming the floor", call.path, c.name, rec.Code, rec.Body.String())
				}
				continue
			}
			if rec.Code != http.StatusNotFound {
				t.Errorf("%s as %s = %d %s, want 404: core does not serve the %s test", call.path, c.name, rec.Code, rec.Body.String(), kind)
				continue
			}
			wantNotServed(t, problemOf(t, rec), kind, k.legacy(probeTest), call.path+" as "+c.name)
		}
	}
	if sent := e.out.Sent(); len(sent) != 0 {
		t.Errorf("a %s test that is 404 sent %d requests", kind, len(sent))
	}
	if n := e.log.recordCalls(); n != 0 {
		t.Errorf("a %s test that is 404 recorded %d audit events", kind, n)
	}
}

// TestReach_NotifyTestIs404ForEveryPrincipal: HEAD has no webhook test route, so
// notify's test is a new "send a request to a target" path, and no ruling gives
// it to any principal (round 3, coordinator): it is 404 for every principal that
// passes the floor, the settings atom and core:admin included, until the owner
// rules on it. Kill cell for a probeReach that serves the notify test.
func TestReach_NotifyTestIs404ForEveryPrincipal(t *testing.T) {
	wantTestIs404ForEveryPrincipal(t, integrations.KindNotify)
}

// TestReach_AITestIs404ForEveryPrincipal is the S1 cell. HEAD's POST
// /ai/test-connection asks library.edit_metadata, and verdicts.json refuses a
// settings-atom key there; core's ai test would ask the instance requirement, so
// that principal would gain a route it lacks. Until the owner rules, the ai test
// is 404 for every principal that passes the floor, core:admin included, naming
// the kept legacy route. Kill cell for a probeReach that serves the ai test.
func TestReach_AITestIs404ForEveryPrincipal(t *testing.T) {
	wantTestIs404ForEveryPrincipal(t, integrations.KindAI)
}

// TestReach_RouteDocsNameThePerKindRule: the routes' documentation is built from
// the lookup the backstop reads, so what the OpenAPI says is what is enforced. The
// expected texts are literal here, so a lookup that changed is a failure by name
// and not a doc that silently follows.
func TestReach_RouteDocsNameThePerKindRule(t *testing.T) {
	operator := rbac.OperatorRequirement().String()
	wantHealth := "ai asks " + operator +
		"; download is not served here (404), use GET /gotham/seeder/status" +
		"; indexer is not served (404)" +
		"; metadata is not served here (404), use GET /gotham/oracle/holds" +
		"; notify asks " + operator + "."
	wantTest := "ai is not served here (404), use POST /gotham/sage/probe" +
		"; download is not served here (404), use POST /gotham/seeder/probe" +
		"; indexer is not served (404)" +
		"; metadata asks " + operator +
		"; notify is not served (404)."
	withLegacy := &api{legacy: testLegacy}
	if got := withLegacy.docFor(probeHealth); got != wantHealth {
		t.Errorf("docFor(health) = %q, want %q", got, wantHealth)
	}
	if got := withLegacy.docFor(probeTest); got != wantTest {
		t.Errorf("docFor(test) = %q, want %q", got, wantTest)
	}
	// And the routes carry them.
	r := httpapi.NewRouter(httpapi.Options{}, httpapi.Deps{Log: slog.New(slog.DiscardHandler)})
	Register(r.CoreGroup(), nil, nil, nil, WithLegacyRoutes(testLegacy))
	doc, err := r.OpenAPI("core")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{wantHealth, wantTest} {
		if !strings.Contains(string(raw), jsonEscaped(want)) {
			t.Errorf("the OpenAPI document does not carry %q", want)
		}
	}
}

// TestReach_NoLegacyOption_NamesNoRoute is the L5 cell: core ships no route text of
// its own. Registered without WithLegacyRoutes, every probe core does not serve
// answers that it does not serve it yet, the documentation says "(404)" and
// names no route, and no string of testLegacy (or of any application) appears in
// the Detail, the documentation or the OpenAPI document. A kind with an entry for
// the other probe only still names nothing for this one.
func TestReach_NoLegacyOption_NamesNoRoute(t *testing.T) {
	operator := rbac.OperatorRequirement().String()
	bare := &api{}
	wantHealth := "ai asks " + operator + "; download is not served (404); indexer is not served (404); metadata is not served (404); notify asks " + operator + "."
	wantTest := "ai is not served (404); download is not served (404); indexer is not served (404); metadata asks " + operator + "; notify is not served (404)."
	if got := bare.docFor(probeHealth); got != wantHealth {
		t.Errorf("docFor(health) = %q, want %q", got, wantHealth)
	}
	if got := bare.docFor(probeTest); got != wantTest {
		t.Errorf("docFor(test) = %q, want %q", got, wantTest)
	}

	r := httpapi.NewRouter(httpapi.Options{}, httpapi.Deps{Log: slog.New(slog.DiscardHandler)})
	Register(r.CoreGroup(), nil, nil, nil)
	doc, err := r.OpenAPI("core")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{wantHealth, wantTest} {
		if !strings.Contains(string(raw), jsonEscaped(want)) {
			t.Errorf("the OpenAPI document does not carry %q", want)
		}
	}
	for _, lr := range []LegacyRoute{testLegacy[integrations.KindAI].Test, testLegacy[integrations.KindDownload].Health, testLegacy[integrations.KindMetadata].Health} {
		if strings.Contains(string(raw), lr.Route) || strings.Contains(string(raw), lr.Until) {
			t.Errorf("the OpenAPI document names %+v without WithLegacyRoutes", lr)
		}
	}

	e := allKindsEnv(t)
	for _, k := range kindFixtures() {
		for _, call := range probeCalls(k) {
			if k.want(call.probe).served {
				continue
			}
			rec := reachDo(t, reachRouter(t, e, reachAdminOnly, func(g *httpapi.Group, _ *api) { Register(g, e.reg, e.holds, e.log) }), call.method, call.path, call.body)
			if rec.Code != http.StatusNotFound {
				t.Errorf("%s %s = %d %s, want 404", k.kind, call.name, rec.Code, rec.Body.String())
				continue
			}
			wantNotServed(t, problemOf(t, rec), k.kind, LegacyRoute{}, string(k.kind)+" "+call.name)
		}
	}

	// An entry for one probe names nothing for the other.
	only := &api{legacy: map[integrations.Kind]KindLegacy{integrations.KindDownload: {Health: LegacyRoute{Route: "GET /gotham/seeder/status"}}}}
	if lr := only.legacyOf(integrations.KindDownload, probeTest); lr != (LegacyRoute{}) {
		t.Errorf("a download entry with only Health names %+v for the test probe", lr)
	}
	if got := only.docFor(probeTest); strings.Contains(got, "gotham") {
		t.Errorf("docFor(test) = %q names the health route", got)
	}
}

// TestReach_LegacyOptionWithoutUntilNamesTheRoute: an entry that gives a route and
// no Until names the route and does not say "until".
func TestReach_LegacyOptionWithoutUntilNamesTheRoute(t *testing.T) {
	err := errNotServed(integrations.KindDownload, LegacyRoute{Route: "GET /gotham/seeder/status"})
	var he *httpapi.Error
	if !errors.As(err, &he) || he.Detail != "this is served by the legacy route GET /gotham/seeder/status" {
		t.Errorf("errNotServed = %v, want the route named with no until", err)
	}
}

// jsonEscaped is s as it appears inside a JSON string (json.Marshal escapes <, >
// and &).
func jsonEscaped(s string) string {
	b, _ := json.Marshal(s)
	return string(b[1 : len(b)-1])
}

// TestReach_UnknownKindIsA404BeforeAnyPermission: a kind that is none is the
// route's 404 for a caller at the floor, never a 403 that says what is asked;
// a caller below the floor is the router's 403 (the floor is stage 13's, before
// any handler, so the kind is not read for it).
func TestReach_UnknownKindIsA404BeforeAnyPermission(t *testing.T) {
	e := allKindsEnv(t)
	for _, path := range []string{"/integrations/gadgets/instances/x/health", "/integrations/gadgets/test"} {
		method := http.MethodGet
		var body func() any
		if strings.HasSuffix(path, "/test") {
			method, body = http.MethodPost, func() any { return signalBody("", "http://192.0.2.30/", "") }
		}
		for _, c := range []reachCaller{reachIntegrationsAtom, reachSettingsAtom} {
			if rec := reachDo(t, reachRouter(t, e, c, nil), method, path, body); rec.Code != http.StatusNotFound {
				t.Errorf("%s as %s = %d %s, want 404", path, c.name, rec.Code, rec.Body.String())
			}
		}
		for _, c := range []reachCaller{reachReadOnly, reachSettingsScopeOnly, reachNoScope} {
			rec := reachDo(t, reachRouter(t, e, c, nil), method, path, body)
			if rec.Code != http.StatusForbidden {
				t.Errorf("%s below the floor, as %s = %d %s, want the router's 403", path, c.name, rec.Code, rec.Body.String())
				continue
			}
			if p := problemOf(t, rec); p.Code != "permission_denied" || p.Required != string(integrations.ManagePerm) {
				t.Errorf("%s below the floor, as %s: problem = code %q required %q, want permission_denied naming %s", path, c.name, p.Code, p.Required, integrations.ManagePerm)
			}
		}
	}
}
