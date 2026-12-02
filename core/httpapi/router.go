// file: core/httpapi/router.go
// version: 1.3.2
// guid: 592b4b18-11e9-41ab-b2a5-23b0c23383c2
// last-edited: 2026-12-02

package httpapi

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"net/http"
	"net/netip"
	"slices"
	"sort"
	"strings"
	"sync"

	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/falkcorp/mediacore/internal/httpmw"
	"github.com/falkcorp/mediacore/log"
	"github.com/falkcorp/mediacore/metrics"
	"github.com/falkcorp/mediacore/rbac"
)

// Router is built by the kernel only (kernel/ imports it; modules never see
// it). The kernel registers from one goroutine, but a module reaches Handle
// through its *Group from any goroutine, so every method is safe for
// concurrent use (Router.mu). None panics: errors are recorded and returned
// by Build. After Build the returned handler and every RouteInfo are
// immutable (05-http-api §9).
type Router struct {
	opts Options
	deps Deps

	// mu guards the registration state below. The kernel registers from one
	// goroutine, but a module holds its *Group and can call Handle from a
	// goroutine it started in Register, concurrently with the kernel's P7
	// calls or Build (the late case errBuilt catches); every method that
	// reads or writes this state takes mu.
	mu     sync.Mutex
	routes []*routeEntry
	claims []claim
	groups map[string]*Group
	mounts []LegacyMount
	spa    http.Handler
	spaOpt SPAOptions // stage 8 reads BasicExemptAssets (R1-17)
	public map[string]map[string]bool
	errs   []error
	sealed bool        // set when Build starts: a registration after it could never be served
	built  bool        // set when Build succeeds, cleared when it starts: the gate's facts below are its own
	legacy legacyState // legacy.go: manifests, admissions and built infos (R1-14)
	auth   *routerAuth // auth.go: stages 12 and 13, nil until SetAuth

	// gateMux and gateAssets are stage 8's route facts, recorded by the last
	// successful Build (basicGateRoutes): the ServeMux that build serves,
	// whose every pattern's handler is a gateRoute carrying the facts Build
	// gave it as it registered the pattern, and the "/" owner's static-asset
	// predicate. Both are nil until a Build succeeds.
	gateMux    *http.ServeMux
	gateAssets func(string) bool

	// chain is the perimeter of the last Build (05-http-api §4.2,
	// core/internal/httpmw); SetPerimeter swaps its settings.
	chain *httpmw.Chain

	// stage is a test seam: a stage between stage 2 and the mux, inside
	// stage 9 (TestStage2_RouteSurvivesRequestClone); observe receives the
	// route stage 2 recorded after the handler returned; trace receives
	// each stage's number as it starts (TestChain_OrderGolden).
	stage   func(http.Handler) http.Handler
	observe func(route string)
	trace   func(stage int)
}

// Options configure a Router. The perimeter fields (PeerAllowlist,
// TrustedProxies, ClientIPHeader, CORS, Limits) can change after Build
// through SetPerimeter: the kernel sets them from core.http.* before the
// first listener opens (05-config §1.12.1) and again on every change.
type Options struct {
	CoreGroupBase string // "/api/core/v1" when empty
	// PeerAllowlist is stage 0's allow-list (core.http.peer_allowlist):
	// empty accepts any peer; loopback and TrustedProxies are always
	// admitted.
	PeerAllowlist  []TrustedPeer
	TrustedProxies []TrustedPeer // client-IP header believed only from these; always admitted by stage 0 (SEC-18)
	ClientIPHeader string        // "" = RemoteAddr only; e.g. "X-Forwarded-For" or a CDN header
	CORS           CORSOptions   // allowed origins; also the trusted origins of stage 7
	Limits         LimitOptions
	OpenAPI        OpenAPIOptions
	// ServerName is server.address on every series and span stage 2 records:
	// a constant, never the request's Host (MOD10-2). The kernel fills it from
	// app.Options.ServiceName (06 §6.4.5), the value it also passes as
	// metrics.Options.ServiceName (ABO: "audiobook-organizer"; default: AppID).
	ServerName string
	// CoRequirements are requirements the router ANDs onto a core route's own,
	// for the whole route or for the requests whose path wildcard has one
	// value (CoRequirement): a request is admitted only when the route's own
	// requirement admits it and then every co-requirement that applies to it
	// does, each judged on its own (AuthzRequest.CoPerms). It is how an app
	// narrows a core route to its own scopes, which core's R6 forbids a core
	// route to name (app.Options.RouteCoRequirements). Build refuses an entry
	// that names no core route, is not AllOf or Need, names Public,
	// AnyAuthenticated, core:admin or a core-namespace scope, names a scope
	// the catalog flags Sensitive or Confining, names a scope the catalog
	// SetAuth was given does not declare, has a bad Param or Value, or
	// repeats another entry's (Route, Param, Value) (ErrCoRequirement*). nil
	// or empty changes nothing. Read at Build; SetPerimeter ignores it.
	CoRequirements []CoRequirement
}

// TrustedPeer is a prefix or a single address that may carry an IPv6 zone
// (netip.Prefix cannot): ABO's TUNNEL_CONNECTOR_ADDRS allows zoned link-local
// connector addresses. Zone matching keeps client_trust.go's semantics: a
// configured zone is resolved to the interface's name, and a zoned entry
// matches only a peer on that interface.
type TrustedPeer struct {
	Prefix netip.Prefix // valid when Addr is zero
	Addr   netip.Addr   // may carry a zone
}

// CORSOptions are stage 6's allow-list (core.http.cors.allowed_origins),
// which stage 7 also trusts. Same-origin requests are always allowed.
type CORSOptions struct {
	AllowedOrigins []string // "https://ui.example.test"; no path
}

// LimitOptions are stages 10 and 11 (core.http.rate_limit.*,
// core.http.body.*). A zero number is core's default (§10).
type LimitOptions struct {
	RateLimitEnabled    bool
	RateLimitPerMinute  int   // 100
	RateLimitBurst      int   // max(per_minute/5, 10)
	RateLimitMaxClients int   // 10000; read at Build only
	JSONMaxBytes        int64 // 1 MiB
	UploadMaxBytes      int64 // 10 MiB
}

// OpenAPIOptions are the document-wide values of Router.OpenAPI.
type OpenAPIOptions struct {
	// Version is info.version of every document the router builds; the kernel
	// overrides it per owner (the module's Manifest.Version, version.Version
	// for core).
	Version string
	// CookieName is the session cookie the sessionCookie scheme names
	// (05-authn §4.3: core.auth.session.cookie_name, default "<AppID>_session").
	CookieName string
}

// Deps are the Router's dependencies. Auth, RBAC and Audit are R2 additions
// (05-http-api §3, COR2-9, COR3-3); until they exist Build refuses every
// non-Public native route (ErrNoAuthService).
type Deps struct {
	Log           *slog.Logger
	Metrics       *metrics.Scope       // "<namespace>.http": core's own http families (§11)
	MeterProvider metric.MeterProvider // the App's Provider.MeterProvider(); stage 2's three semconv instruments on its "httpapi" meter
	// TracerProvider and Propagator are the App's (metrics.Provider):
	// stage 2's server spans and the inbound trace context. nil = no spans.
	TracerProvider trace.TracerProvider
	Propagator     propagation.TextMapPropagator
	// Redactor is the kernel's one log.Redactor (05-logging): stage 2's
	// span URL attributes and stage 4's access log. nil = a default one.
	Redactor *log.Redactor
}

// RouteKind is the kind of a registered route.
type RouteKind uint8

const (
	RouteKindNative RouteKind = iota + 1 // Handle
	RouteKindRaw                         // HandleRaw (raw.go; its first consumer is core/internal/authhttp, F4-05)
	RouteKindLegacy                      // a legacy manifest route (R1-14)
	RouteKindInfra                       // Router.Infra
	RouteKindSPA                         // the "/" owner: Router.SPA or a ServesSPA legacy mount
)

// RouteInfo describes one registered route.
type RouteInfo struct {
	Owner      string // module ID or "core"
	Method     string
	Pattern    string
	Name       string
	Perm       rbac.Requirement
	Guards     Guards
	RateClass  RateClass
	Kind       RouteKind // Native, Raw, Legacy, Infra, SPA (Facade: deferred-build, §3.6)
	OwnAuth    bool      // legacy route authenticated by its own (ABS) authenticator (§8.2)
	AuthMethod string    // the auth method an OwnAuth route names (§8.2)
	// CoPerm is the app-declared route-wide co-requirement
	// (Options.CoRequirements, Param and Value empty) that Routes ANDs into
	// Perm for display: Perm is then AllOf(the route's own permissions plus
	// CoPerm's), what OpenAPI documents. Stage 13 does not judge that AllOf:
	// it judges the route's own requirement and each co-requirement one after
	// the other, so the AND never widens access (AuthzRequest.CoPerms). The
	// zero Requirement when the route has none, and always zero in the
	// RouteInfo Handle recorded and R6's checkPerm judges.
	CoPerm rbac.Requirement
	// CoValuePerms are the route's per-value co-requirements (Param and Value
	// set), each applying only to the requests whose wildcard has that value.
	// They are not folded into Perm, which no single request carries them
	// all; OpenAPI lists them as x-mediacore-co-requirements. nil when the route has
	// none, and always nil in the RouteInfo Handle recorded.
	CoValuePerms []CoValuePerm
}

// SPAOptions is what the kernel passes with the shell handler at P8 (06
// §6.5.1). BasicExemptAssets is stage 8's static-asset exemption for the
// SPA's own paths; nil exempts nothing (FE5-10).
type SPAOptions struct {
	BasicExemptAssets func(path string) bool
	// BuildID is stage 5's X-App-Build while this handler owns "/": the UI
	// build ID of the bundle it serves (ui.Bundle.BuildID, 07 §7.6.3). ""
	// is written "dev".
	BuildID string
}

// LegacyAuth says who authenticates a legacy mount (05-http-api §8.2).
type LegacyAuth uint8

const (
	LegacyAuthCore LegacyAuth = iota + 1 // core stages 12-13 run for the mount
)

// LegacyMount is an http.Handler mounted on a module's legacy prefixes
// (05-http-api §8.2). Router.MountLegacy and Build (legacy.go) register its
// manifest routes as ServeMux patterns under the route collision rule (§4.8),
// apply the OwnAuth admissions and answer its Redirects.
type LegacyMount struct {
	Owner             string                     // "books"; set by module.Registrar
	Handler           http.Handler               // *gin.Engine
	Routes            iter.Seq[LegacyRoute]      // manifest: every gin route; each its own mux pattern or a member of one generalised pattern (§4.8)
	Auth              LegacyAuth                 // LegacyAuthCore
	ServesSPA         bool                       // owns "/" and serves the SPA through gin NoRoute (§4.10)
	DefaultCSP        func(*http.Request) string // stage 5 policy for this mount's responses, evaluated per response (FE2-1)
	CSPReport         string                     // Reporting-Endpoints URL for DefaultCSP (ABO: "/api/v1/csp-report")
	Redirects         []LegacyRedirect           // the /api/* -> /api/v1/* rule and its exclusions (§4.9 item 3)
	TopSegments       []string                   // top-level server paths of the mount: reserved IDs + NonSPA (03 §3.6)
	SPAShared         []string                   // top-level segments shared with SPA pages, excluded from NonSPA (§3.5, SEC3-16)
	BuildID           string                     // stage 5's X-App-Build until the shell flip (FE3-2, FE4-1, R5-7)
	BasicExemptAssets func(path string) bool     // stage 8 exempts these paths while the mount owns "/" (COR4-9)
	// BasicGate is stage 8's inputs: when set, Build puts the Basic gate
	// around the whole router, between stages 7 and 9 (basicGateStage). At
	// most one mount carries it; nil is no gate.
	BasicGate *BasicGateOptions
}

// LegacyRoute is one entry of a legacy mount's manifest (05-http-api §8.2).
type LegacyRoute struct {
	Method, GinPath string
	Perm            rbac.Requirement // the native requirement books' atom table gives the route's atom (§8.3)
	Guards          Guards
	Public          bool      // on the reviewed list of 15 (raw/09 §2.4)
	OwnAuth         bool      // the route's gin chain runs the ABS authenticator; stages 8, 12, 13 skip it (SEC-14)
	BasicExempt     bool      // stage 8 skips it (COR4-9)
	AuthMethod      string    // required iff OwnAuth (SEC2-17)
	RateClass       RateClass // RateDefault iff the gin chain includes the API rate limiter today, else RateExempt
	NoCompress      bool      // stage 9 skips it (COR3-6)
	// OwnerWhenSet is HEAD's ownerGateWhenOwnerSet on a Guards.Owner route
	// (F4-08 B10y): the owner is demanded only while core.auth.owner.required
	// holds, as before; while it does not, the route has no owner leg at all
	// and its Guards.Interactive and Perm decide, as HEAD's gate passed
	// through with owner_email unset. Without it a Guards.Owner route takes
	// 05-authn §4.8's fallback (MayChangeCredentials and core:admin). It
	// exists only here, never on Guards or Route, so a core-native route
	// cannot opt out of §4.8; it needs Guards.Owner (ErrLegacyManifest).
	//
	// Deliberate HEAD parity (F4-08 ruling (ii), 2026-11-22): on a legacy
	// owner route with owner_email unset, HEAD's ownerGateWhenOwnerSet passed
	// through and the route's own perm applied (settings.manage on backup
	// restore), so the route asks no core:admin then (origin/main
	// internal/server/owner_routes.go:18-33). Proof cells: core
	// TestOwnerWhenSet_* and books TestOwnerRoutesBoot_*: owner unset, a
	// custom-all/settings.manage session is admitted, a key is 403
	// interactive_required, auth-off is refused; owner set, only the owner
	// (403 owner_required for everyone else, admin included).
	OwnerWhenSet bool
}

// claim is one subtree (trailing "/") or exact path an owner occupies.
type claim struct{ owner, prefix string }

// NewRouter returns an empty router.
func NewRouter(opts Options, deps Deps) *Router {
	if opts.CoreGroupBase == "" {
		opts.CoreGroupBase = "/api/core/v1"
	}
	opts.CoRequirements = slices.Clone(opts.CoRequirements)
	return &Router{opts: opts, deps: deps, groups: map[string]*Group{}, public: map[string]map[string]bool{}}
}

// SetPerimeter replaces the perimeter values of o (PeerAllowlist,
// TrustedProxies, ClientIPHeader, CORS and Limits; the other fields are
// ignored) on the router and on the handler of its last Build. Requests
// see the old or the new values, never a mix (05-http-api §9). The kernel
// calls it at 06 §6.5.2 start step (7), before the first listener opens,
// with the values core.http.* resolves to (05-config §1.12.1). After
// Build, an entry the chain cannot use (a zone naming no interface) is left
// out and returned, joined, for the caller to log; the rest apply. Before
// Build it returns nil, and Build logs what it cannot use.
func (r *Router) SetPerimeter(o Options) error {
	r.mu.Lock()
	r.opts.PeerAllowlist, r.opts.TrustedProxies = slices.Clone(o.PeerAllowlist), slices.Clone(o.TrustedProxies)
	r.opts.ClientIPHeader, r.opts.Limits = o.ClientIPHeader, o.Limits
	r.opts.CORS = CORSOptions{AllowedOrigins: slices.Clone(o.CORS.AllowedOrigins)}
	chain := r.chain
	r.mu.Unlock()
	if chain == nil {
		return nil
	}
	return chain.Set(perimeterSettings(o))
}

// perimeterSettings converts o's perimeter fields for httpmw.
func perimeterSettings(o Options) httpmw.Settings {
	peers := func(in []TrustedPeer) []httpmw.Peer {
		out := make([]httpmw.Peer, 0, len(in))
		for _, p := range in {
			out = append(out, httpmw.Peer{Prefix: p.Prefix, Addr: p.Addr})
		}
		return out
	}
	return httpmw.Settings{
		PeerAllowlist:  peers(o.PeerAllowlist),
		TrustedProxies: peers(o.TrustedProxies),
		ClientIPHeader: o.ClientIPHeader,
		AllowedOrigins: slices.Clone(o.CORS.AllowedOrigins),
		RateLimit:      o.Limits.RateLimitEnabled,
		PerMinute:      o.Limits.RateLimitPerMinute,
		Burst:          o.Limits.RateLimitBurst,
		MaxClients:     o.Limits.RateLimitMaxClients,
		JSONMaxBytes:   o.Limits.JSONMaxBytes,
		UploadMaxBytes: o.Limits.UploadMaxBytes,
	}
}

// ClientAddrFrom returns the client address stage 0 resolved for this request
// (peer, or the trusted proxy's client-IP header) and whether it was
// attributed through a trusted proxy. From R1 the legacy gin limiters read
// it instead of re-deriving it (§8.1, SEC2-19). Outside a request the chain
// served it returns the zero Addr and false.
func ClientAddrFrom(ctx context.Context) (addr netip.Addr, attributed bool) {
	return httpmw.ClientAddr(ctx)
}

// record keeps err for Build; r.mu is held.
func (r *Router) record(err error) { r.errs = append(r.errs, err) }

// errBuilt is a registration after Build: it is refused and logged, because
// the handler Build returned can never serve it.
var errBuilt = errors.New("httpapi: registration after Router.Build")

// late reports, and logs at ERROR, a registration made after Build; r.mu
// is held.
func (r *Router) late(what string) error {
	if !r.sealed {
		return nil
	}
	err := fmt.Errorf("%w: %s ignored", errBuilt, what)
	if r.deps.Log != nil {
		r.deps.Log.Error("httpapi: registration after Router.Build ignored", "registration", what)
	}
	return err
}

func (r *Router) add(e *routeEntry) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.late("route "+describe(e.info)) != nil {
		return
	}
	r.routes = append(r.routes, e)
}

// ModuleGroup returns the group of module moduleID at /api/<id>/v1 and claims
// /api/<id>/ for it. Every call for one ID returns the same group.
func (r *Router) ModuleGroup(moduleID string) *Group {
	r.mu.Lock()
	defer r.mu.Unlock()
	if g, ok := r.groups[moduleID]; ok {
		return g
	}
	root := "/api/" + moduleID
	g := &Group{router: r, owner: moduleID, root: root, base: root + "/v1"}
	r.groups[moduleID] = g
	if err := r.late("group " + root); err != nil {
		g.err = err
		return g
	}
	if err := r.claim(moduleID, root+"/"); err != nil {
		r.record(err)
	}
	return g
}

// CoreGroup returns core's group at Options.CoreGroupBase (/api/core/v1),
// used only by core/internal/<capability>http (03 §3.3, COR2-19).
func (r *Router) CoreGroup() *Group {
	r.mu.Lock()
	defer r.mu.Unlock()
	if g, ok := r.groups["core"]; ok {
		return g
	}
	base := r.opts.CoreGroupBase
	root := base[:strings.LastIndexByte(base, '/')]
	g := &Group{router: r, owner: "core", root: root, base: base}
	r.groups["core"] = g
	if err := r.late("group " + root); err != nil {
		g.err = err
		return g
	}
	if err := r.claim("core", root+"/"); err != nil {
		r.record(err)
	}
	return g
}

// AllowPublic records the names of owner's native routes that may use
// rbac.Public: the module's Manifest.PublicRoutes, handed over by the kernel
// (06 §6.4.2, COR3-3). Build refuses rbac.Public on any other module route
// (ErrPublicNotAllowed). Core's own routes need no entry, and no golden
// lists them: archtest.RoutesHavePermissions only checks that each route has
// an admissible requirement, and an app's reviewed list (ABO's
// TestPublicRoutesGolden, internal/server/legacy_manifest_test.go) covers
// its legacy manifest only, so a core Public route is reviewed in the PR
// that adds it.
func (r *Router) AllowPublic(owner string, names ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.late("AllowPublic "+owner) != nil {
		return
	}
	set := r.public[owner]
	if set == nil {
		set = map[string]bool{}
		r.public[owner] = set
	}
	for _, n := range names {
		set[n] = true
	}
}

// Infra registers a core infrastructure route (/livez, /readyz, /metrics),
// with an optional method ("GET /livez"). A non-Public perm is enforced
// like any route's (§4.2, SEC2-14), so before auth exists only Public infra
// routes build (ErrNoAuthService).
func (r *Router) Infra(pattern string, perm rbac.Requirement, h http.Handler) {
	method, p := splitPattern(pattern)
	e := &routeEntry{handler: h}
	e.info = RouteInfo{Owner: "core", Method: method, Pattern: p, Perm: perm, RateClass: RateExempt, Kind: RouteKindInfra}
	if h == nil {
		e.errs = append(e.errs, fmt.Errorf("%w: infra %s: nil handler", ErrSchema, pattern))
	}
	if err := cleanUnder(p, "/"); err != nil || p == "/" {
		e.errs = append(e.errs, fmt.Errorf("%w: infra %s: not a clean path below /", ErrOutsideClaim, pattern))
	}
	r.add(e)
}

// splitPattern splits "GET /x" into its method and path.
func splitPattern(p string) (method, path string) {
	if m, rest, ok := strings.Cut(p, " "); ok {
		return m, strings.TrimSpace(rest)
	}
	return "", p
}

// SPA makes h the owner of "/" (05-http-api §4.10). It returns
// ErrPrefixCollision while a legacy mount ServesSPA or another SPA is set.
// The "/" owner runs no rate limit, body limit, authentication or
// authorization and is recorded as RouteInfo{Kind: SPA, Perm: rbac.Public,
// RateClass: RateExempt}.
func (r *Router) SPA(h http.Handler, o SPAOptions) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.late("SPA"); err != nil {
		return err
	}
	if h == nil {
		err := fmt.Errorf("%w: SPA handler is nil", ErrSchema)
		r.record(err)
		return err
	}
	if r.rootOwned() {
		err := fmt.Errorf("%w: \"/\" already has an owner (FE-1)", ErrPrefixCollision)
		r.record(err)
		return err
	}
	r.spa, r.spaOpt = h, o
	return nil
}

// rootOwned reports a "/" owner; r.mu is held.
func (r *Router) rootOwned() bool {
	if r.spa != nil {
		return true
	}
	return slices.ContainsFunc(r.mounts, func(m LegacyMount) bool { return m.ServesSPA })
}

// rootOwner returns the "/" owner's handler and owner name, or nil; r.mu is
// held.
func (r *Router) rootOwner() (http.Handler, string) {
	if r.spa != nil {
		return r.spa, "core"
	}
	for _, m := range r.mounts {
		if m.ServesSPA {
			return m.Handler, m.Owner
		}
	}
	return nil, ""
}

// Claim records a subtree ("/api/v1/", trailing slash) or exact path
// ("/ping") that owner occupies (05-http-api §4.9). Two owners whose claims
// overlap are ErrPrefixCollision, returned here and again by Build; one rule,
// no claim kinds and no yielding (SIMP-22). A claim must be a clean literal
// path below "/": no ".", ".." or empty segment and no wildcard, because the
// overlap test compares claims as strings.
func (r *Router) Claim(owner, prefix string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.late("Claim " + prefix); err != nil {
		return err
	}
	err := r.claim(owner, prefix)
	if err != nil {
		r.record(err)
	}
	return err
}

// claim is Claim without the recording; r.mu is held.
func (r *Router) claim(owner, prefix string) error {
	if owner == "" || !strings.HasPrefix(prefix, "/") || prefix == "/" || strings.Contains(prefix, "{") ||
		cleanUnder(prefix, "/") != nil {
		return fmt.Errorf("%w: %s: claim %q is not a clean literal path below /", ErrPrefixCollision, owner, prefix)
	}
	for _, o := range r.claims {
		if o.owner != owner && claimsOverlap(o.prefix, prefix) {
			return fmt.Errorf("%w: %q (%s) and %q (%s)", ErrPrefixCollision, o.prefix, o.owner, prefix, owner)
		}
	}
	r.claims = append(r.claims, claim{owner: owner, prefix: prefix})
	return nil
}

func claimsOverlap(a, b string) bool {
	if strings.TrimSuffix(a, "/") == strings.TrimSuffix(b, "/") {
		return true
	}
	return (strings.HasSuffix(a, "/") && strings.HasPrefix(b, a)) ||
		(strings.HasSuffix(b, "/") && strings.HasPrefix(a, b))
}

// ReservedSegments returns the first path segments core itself serves: "api",
// "v<digits>", "livez", "readyz", "metrics", "health", "auth", "events",
// "assets", "static", "ui" (the SPA's hashed-asset and core UI paths,
// FE2-11). It is static: the kernel evaluates it at P1, before any
// MountLegacy (P6), so it carries no app segment (COR2-19). One input of
// module.ReservedIDs() (03 §3.6). A fresh slice per call (R5). "v<digits>"
// is a token for the pattern ^v[0-9]+$, not a literal segment.
func ReservedSegments() []string {
	return []string{"api", "v<digits>", "livez", "readyz", "metrics", "health", "auth", "events", "assets", "static", "ui"}
}

// nonSPAStatic are the core inputs of NonSPA (05-http-api §4.10): the claimed
// /api/ space, health and metrics explicitly (a case or slash variant of a
// probe path must never answer 200 text/html), auth and events.
func nonSPAStatic() []string { return []string{"api", "health", "metrics", "auth", "events"} }

// neverNonSPA are reserved segments that are the SPA handler's own path
// space and therefore never NonSPA.
func neverNonSPA() []string { return []string{"assets", "static", "ui"} }

// NonSPASegments returns the first segments behind NonSPA, sorted: data for
// the kernel's P8 check ProblemSPASegmentCollision (06 §6.10; §4.10, FE2-7,
// FE3-9). It is the union of the core inputs, the first segment of every
// Infra pattern and every mount's TopSegments, minus every mount's SPAShared
// and the SPA's own assets, static and ui.
func (r *Router) NonSPASegments() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.nonSPASegments()
}

// nonSPASegments is NonSPASegments; r.mu is held.
func (r *Router) nonSPASegments() []string {
	set := map[string]bool{}
	for _, s := range nonSPAStatic() {
		set[s] = true
	}
	for _, e := range r.routes {
		if e.info.Kind == RouteKindInfra {
			if seg := firstSegment(e.info.Pattern); seg != "" {
				set[seg] = true
			}
		}
	}
	for _, m := range r.mounts {
		for _, s := range m.TopSegments {
			set[strings.ToLower(s)] = true
		}
	}
	for _, m := range r.mounts {
		for _, s := range m.SPAShared {
			delete(set, strings.ToLower(s))
		}
	}
	for _, s := range neverNonSPA() {
		delete(set, s)
	}
	out := make([]string, 0, len(set))
	for s := range set {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// NonSPA returns the predicate the "/" owner consults (05-http-api §4.10, for
// ui.Options; FE-3, FE2-6): true for a request that must never get the SPA's
// index.html, which is any method but GET and HEAD, and any path whose first
// segment, lower-cased and with trailing slashes ignored, is in
// NonSPASegments. The predicate is a snapshot of the segments at call time.
func (r *Router) NonSPA() func(*http.Request) bool {
	return nonSPAPredicate(r.NonSPASegments())
}

// nonSPAPredicate is NonSPA over a snapshot of the segments.
func nonSPAPredicate(segments []string) func(*http.Request) bool {
	set := map[string]bool{}
	for _, s := range segments {
		set[s] = true
	}
	return func(req *http.Request) bool {
		if req.Method != http.MethodGet && req.Method != http.MethodHead {
			return true
		}
		return set[firstSegment(req.URL.Path)]
	}
}

// firstSegment is the lower-cased first segment of p ("/API/V1/x" -> "api").
func firstSegment(p string) string {
	p = strings.TrimLeft(p, "/")
	if i := strings.IndexByte(p, '/'); i >= 0 {
		p = p[:i]
	}
	return strings.ToLower(p)
}

// Routes returns every registered route: native and infra routes in
// registration order, then the legacy manifest routes of the last successful
// Build (legacy.go), then the "/" owner when one is set (Kind SPA).
// The sequence is a snapshot taken when iteration starts, so a yield that
// calls back into the router cannot deadlock.
func (r *Router) Routes() iter.Seq[RouteInfo] {
	return func(yield func(RouteInfo) bool) {
		r.mu.Lock()
		infos := make([]RouteInfo, 0, len(r.routes)+len(r.legacy.infos)+1)
		for _, e := range r.routes {
			ri := e.info
			if !e.co.IsZero() {
				ri.Perm, ri.CoPerm = e.perm(), e.co
			}
			for _, c := range e.coBy {
				ri.CoValuePerms = append(ri.CoValuePerms, CoValuePerm{Param: c.param, Value: c.value, Perm: c.need})
			}
			infos = append(infos, ri)
		}
		infos = append(infos, r.legacy.infos...)
		if _, owner := r.rootOwner(); owner != "" {
			infos = append(infos, RouteInfo{Owner: owner, Pattern: "/", Name: "spa", Perm: rbac.Public,
				RateClass: RateExempt, Kind: RouteKindSPA})
		}
		r.mu.Unlock()
		for _, ri := range infos {
			if !yield(ri) {
				return
			}
		}
	}
}

// routeSnap is one registered route and the requirement it displays, both
// read under r.mu.
type routeSnap struct {
	entry *routeEntry
	perm  rbac.Requirement // entry.perm(), captured with the lock held (entry.co is written by Build)
	coBy  []coRule         // entry.coBy, a copy taken with the lock held
}

// routeSnapshot is the registered routes at the time of the call, each with
// its displayed requirement captured under r.mu so a concurrent Build cannot
// race a reader of the co-requirement.
func (r *Router) routeSnapshot() []routeSnap {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]routeSnap, len(r.routes))
	for i, e := range r.routes {
		out[i] = routeSnap{entry: e, perm: e.perm(), coBy: slices.Clone(e.coBy)}
	}
	return out
}

// Build validates every registration (05-http-api §5 step 3), registers the
// routes into a fresh ServeMux and returns the root handler, or errors.Join
// of every problem. Build registers inside recover(), so a ServeMux conflict
// is ErrPatternConflict, never a panic (§4.8).
func (r *Router) Build() (http.Handler, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sealed = true
	r.built, r.gateMux, r.gateAssets = false, nil, nil
	r.chain = r.newChain()
	errs := slices.Clone(r.errs)
	errs = append(errs, r.checkCoreFixed()...)
	errs = append(errs, r.checkClaims()...)
	errs = append(errs, r.applyCoRequirements()...)
	mux := http.NewServeMux()
	seen := map[string]string{}
	names := map[string]bool{}
	for _, e := range r.routes {
		errs = append(errs, e.errs...)
		errs = append(errs, r.checkPerm(e)...)
		key := strings.TrimSpace(e.info.Method + " " + e.info.Pattern)
		if prev, dup := seen[key]; dup {
			errs = append(errs, fmt.Errorf("%w: %s registered by %s and %s", ErrDuplicateRoute, key, prev, e.info.Owner))
			continue
		}
		seen[key] = e.info.Owner
		if e.info.Kind == RouteKindNative || e.info.Kind == RouteKindRaw {
			n := e.info.Owner + "_" + e.info.Name
			if names[n] {
				errs = append(errs, fmt.Errorf("%w: %s: route name %q used twice", ErrDuplicateRoute, e.info.Owner, e.info.Name))
			}
			names[n] = true
		}
		if len(e.errs) > 0 || e.handler == nil {
			continue
		}
		// Stage 8's facts ride on the handler Build registers, so the gate
		// reads them from the very pattern this mux serves (basicGateRoutes).
		if err := register(mux, key, gateRoute{Handler: r.wrapRoute(e), facts: basicGateFacts{probe: basicGateProbe(e.info)}}); err != nil {
			errs = append(errs, err)
		}
	}
	errs = append(errs, r.buildLegacy(mux)...)
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	r.built, r.gateMux, r.gateAssets = true, mux, r.rootAssets()
	gate, err := r.basicGateStage()
	if err != nil {
		r.built, r.gateMux, r.gateAssets = false, nil, nil
		return nil, err
	}
	root := r.rootHandler()
	d := &dispatcher{
		mux:            mux,
		root:           root,
		nonSPA:         nonSPAPredicate(r.nonSPASegments()),
		legacyClaims:   r.legacyClaims(),
		legacyPolicies: r.legacyPolicies(),
		redirect:       r.legacyRedirect(),
		redirectPolicy: r.redirectPolicy(),
		chain:          r.chain,
		log:            r.deps.Log,
	}
	return r.chain.OuterGated(d, gate), nil
}

// newChain builds the perimeter for this Build from the router's options and
// dependencies (05-http-api §4.2); r.mu is held. An instrument that cannot
// be created or a perimeter entry that cannot be used is logged: the chain
// serves without it.
func (r *Router) newChain() *httpmw.Chain {
	logger := r.deps.Log
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	d := httpmw.Deps{
		Log:        logger,
		Redactor:   r.deps.Redactor,
		Metrics:    r.deps.Metrics,
		Propagator: r.deps.Propagator,
		ServerName: r.opts.ServerName,
		Problem: func(w http.ResponseWriter, req *http.Request, status int, code string, h http.Header) {
			writeProblem(req.Context(), w, req, Problem{Status: status, Code: code}, h, logger)
		},
		BuildID:  r.buildID(),
		Observe:  r.observe,
		Trace:    r.trace,
		Inner:    r.stage,
		PolicyOf: r.policyOf(),
	}
	if r.deps.MeterProvider != nil {
		d.Meter = r.deps.MeterProvider.Meter("httpapi")
	}
	if r.deps.TracerProvider != nil {
		d.Tracer = r.deps.TracerProvider.Tracer("httpapi")
	}
	c, err := httpmw.New(d, perimeterSettings(r.opts))
	if err != nil {
		logger.Warn("httpapi: perimeter built with problems; the rest of it serves", "error", err)
	}
	return c
}

// buildID is stage 5's X-App-Build: the UI build ID of the bundle the "/"
// owner serves: SPAOptions.BuildID of Router.SPA's handler, or, before the
// shell flip, the ServesSPA mount's LegacyMount.BuildID (FE3-2, FE4-1); ""
// (written "dev") otherwise. r.mu is held.
func (r *Router) buildID() string {
	if r.spa != nil {
		return r.spaOpt.BuildID
	}
	for _, m := range r.mounts {
		if m.ServesSPA {
			return m.BuildID
		}
	}
	return ""
}

// policyOf returns the response policy of the owner whose claim covers a
// request's path, or of the "/" owner for a path outside /api; nil is core's
// own. Stage 5 writes it on an answer given before routing (stage 6's
// preflight, stage 7's refusal), so a legacy path's preflight carries the
// mount's DefaultCSP as HEAD's gin-written one did; stage 7 labels its
// refusal with its Owner. r.mu is held.
func (r *Router) policyOf() func(*http.Request) *httpmw.Policy {
	claims := slices.Clone(r.claims)
	policies := r.legacyPolicies()
	var root *httpmw.Policy
	if _, owner := r.rootOwner(); owner != "" && owner != "core" {
		root = policies[owner]
	}
	// A path a mount's Redirects cover is that mount's answer too: stage 8
	// refuses it before the dispatcher labels the redirect (HEAD's gin chain
	// wrote the same headers on the refusal as on the 301).
	redirect, redirectPolicy := r.legacyRedirect(), r.redirectPolicy()
	of := func(owner string) *httpmw.Policy {
		if p := policies[owner]; p != nil {
			return p
		}
		return &httpmw.Policy{Owner: owner}
	}
	return func(req *http.Request) *httpmw.Policy {
		p := req.URL.Path
		for _, c := range claims {
			if p == strings.TrimSuffix(c.prefix, "/") || (strings.HasSuffix(c.prefix, "/") && strings.HasPrefix(p, c.prefix)) || p == c.prefix {
				return of(c.owner)
			}
		}
		if redirect != nil {
			if _, covered := redirect(req); covered {
				return redirectPolicy
			}
		}
		if root != nil && firstSegment(p) != "api" {
			return root
		}
		return nil
	}
}

// mountPolicy is the response policy of a legacy mount's answers (stage 5's
// DefaultCSP and Reporting-Endpoints, stage 9's NoCompress).
func mountPolicy(m LegacyMount, noCompress bool) *httpmw.Policy {
	return &httpmw.Policy{Owner: m.Owner, CSP: m.DefaultCSP, CSPReport: m.CSPReport, NoCompress: noCompress}
}

// legacyPolicies maps each legacy mount's owner to its policy; r.mu is held.
func (r *Router) legacyPolicies() map[string]*httpmw.Policy {
	out := map[string]*httpmw.Policy{}
	for _, m := range r.mounts {
		out[m.Owner] = mountPolicy(m, false)
	}
	return out
}

// redirectPolicy is the policy of the mount whose Redirects the dispatcher
// answers; r.mu is held.
func (r *Router) redirectPolicy() *httpmw.Policy {
	for _, m := range r.mounts {
		if len(m.Redirects) > 0 {
			return mountPolicy(m, false)
		}
	}
	return nil
}

// rateClassName is the RateClass as stage 10 names its buckets and the
// rate_limited counter's class label.
func rateClassName(c RateClass) string {
	switch c {
	case RateDefault:
		return "default"
	case RateAuth:
		return "auth"
	case RateExpensive:
		return "expensive"
	}
	return "exempt"
}

// register adds one pattern to mux, turning ServeMux's panic (two
// conflicting patterns, or a pattern it cannot parse) into ErrPatternConflict.
func register(mux *http.ServeMux, pattern string, h http.Handler) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("%w: %v", ErrPatternConflict, p)
		}
	}()
	mux.Handle(pattern, h)
	return nil
}

// wrapRoute is a native or infra route's wrapper: it records the route's
// pattern (method and host stripped) and owner in the request's State before
// stages 10-11 and the handler run (05-http-api §4.2 stage 2), so stage 2
// reads it after the handler returns even when a stage in between cloned the
// request. /metrics is never compressed (stage 9: promhttp gzips itself).
// r.mu is held.
func (r *Router) wrapRoute(e *routeEntry) http.Handler {
	h := e.handler
	if r.authRuns(e) {
		h = r.authWrap(e.info.Perm, e.coRules(), e.info.Guards, false, routeLabel(e.info), h)
	}
	return r.chain.Route(httpmw.RouteSpec{
		Pattern: e.info.Pattern,
		Policy:  &httpmw.Policy{Owner: e.info.Owner, NoCompress: e.info.Kind == RouteKindInfra && e.info.Pattern == "/metrics"},
		Class:   rateClassName(e.info.RateClass),
		MaxBody: e.route.MaxBody,
	}, h)
}

// checkClaims reports every pair of overlapping claims of two owners; r.mu
// is held.
func (r *Router) checkClaims() []error {
	var errs []error
	for i, a := range r.claims {
		for _, b := range r.claims[i+1:] {
			if a.owner != b.owner && claimsOverlap(a.prefix, b.prefix) {
				errs = append(errs, fmt.Errorf("%w: %q (%s) and %q (%s)", ErrPrefixCollision, a.prefix, a.owner, b.prefix, b.owner))
			}
		}
	}
	return errs
}

// checkPerm applies R6 and the R1 permission rules to one route: a zero
// requirement is ErrNoPermission; a native route may require only its own
// namespace or core:admin, or Public/AnyAuthenticated (05-rbac §4.9,
// ErrForeignScope; the delegated and legacy kinds are legacy-route only); a
// module route's Public must be listed in its PublicRoutes
// (ErrPublicNotAllowed); and with no auth service every non-Public route is
// ErrNoAuthService. r.mu is held.
func (r *Router) checkPerm(e *routeEntry) []error {
	ri := e.info
	what := describe(ri)
	req := ri.Perm
	if req.IsZero() {
		return []error{fmt.Errorf("%w: %s", ErrNoPermission, what)}
	}
	var errs []error
	switch req.Kind() {
	case rbac.KindPublic:
		if (ri.Kind == RouteKindNative || ri.Kind == RouteKindRaw) && ri.Owner != "core" && !r.public[ri.Owner][ri.Name] {
			errs = append(errs, fmt.Errorf("%w: %s (%s)", ErrPublicNotAllowed, what, ri.Name))
		}
		return errs
	case rbac.KindAuthenticated:
	case rbac.KindAllOf, rbac.KindAnyOf:
		for _, p := range req.Permissions() {
			if p != rbac.CoreAdmin && p.Namespace() != ri.Owner {
				errs = append(errs, fmt.Errorf("%w: %s requires %s", ErrForeignScope, what, p))
			}
		}
	default:
		errs = append(errs, fmt.Errorf("%w: %s: requirement %s is for legacy routes only", ErrForeignScope, what, req))
	}
	if r.auth == nil {
		errs = append(errs, fmt.Errorf("%w: %s requires %s", ErrNoAuthService, what, req))
	}
	return errs
}

// legacyClaims returns the claims of every owner that has a legacy mount;
// r.mu is held.
func (r *Router) legacyClaims() []claim {
	owners := map[string]bool{}
	for _, m := range r.mounts {
		owners[m.Owner] = true
	}
	var out []claim
	for _, c := range r.claims {
		if owners[c.owner] {
			out = append(out, c)
		}
	}
	return out
}
