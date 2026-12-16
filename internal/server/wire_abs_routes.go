// file: internal/server/wire_abs_routes.go
// guid: 9c6b13f8-40a2-4e57-b18d-72e0a5c4d396

package server

import (
	"context"
	"errors"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/audience"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/cfaccess"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/legacyoauth"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/server/absauth"
	abshandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/abs"
	servermiddleware "github.com/falkcorp/audiobook-organizer/internal/server/middleware"
	"github.com/gin-gonic/gin"
)

// Compile-time proof that the production store satisfies the Phase 6 capability the
// block in wireABSRoutes asserts at runtime. Without this, a signature drift on
// either side would turn into a refused boot instead of a build failure —
// and the failure mode it guards is the /api/me empty-list data loss of §1.8.1.
var _ abshandler.ProgressListStore = (*database.PebbleStore)(nil)

// Same proof for the Phase 6 write half. ProgressStore gained ClearUserPositions
// (DELETE /api/me/progress/:id) and BookmarkStore is asserted at runtime below; a
// signature drift on either would otherwise surface as a refused boot — or,
// for ProgressStore, as a SILENTLY DISABLED write surface, since asProgressStore
// answers nil on a failed assertion rather than exiting.
var (
	_ abshandler.ProgressStore = (*database.PebbleStore)(nil)
	_ abshandler.BookmarkStore = (*database.PebbleStore)(nil)
	// LibraryStore is resolved at boot with database.AsCapability, which looks
	// through any decorator to the PebbleStore. Its methods beyond
	// database.Store (SearchBooksFiltered, GetBookFilesForIDsCore, GetBooksByTag)
	// would otherwise surface only as a refused boot there; this makes a missing
	// or drifted method a build failure instead.
	//
	// Resolution lands on the bare *PebbleStore, never a Store-embedding
	// decorator (it would carry none of those three methods). Verified harmless
	// on 2026-09-19 against the then-installed indexedStore, which overrode only
	// WRITE methods; LibraryStore is read-only, so every read the ABS surface
	// makes is the same call either way.
	_ abshandler.LibraryStore = (*database.PebbleStore)(nil)
)

// absReservedPaths are the exact top-level paths the Audiobookshelf-compatible surface
// owns under /api/. They must be EXCLUDED from the global /api/* → /api/v1/* redirect
// in setupRoutes: without the exclusion, GET /api/me 301s to /api/v1/me and the ABS
// clients follow the redirect into the app API, which answers a completely different
// shape (or 401s) — the endpoint would look implemented and behave broken.
//
// Kept as an explicit list rather than a broad prefix so adding an ABS endpoint is a
// deliberate act, and so a future /api/v1 route can never be captured by accident.
var absReservedPaths = []string{
	// POST. Omitting it let gin 301 the call into /api/v1/authorize; the client
	// downgraded the redirected POST to GET, took a 404, and never refreshed its
	// session — "connected", then 401 on the next call. Observed in prod 2026-08-01.
	"/api/authorize",
	"/api/me",
	"/api/libraries",
	// Send-to-e-reader (handlers/abs/unsupported.go answers it with an honest 400).
	// Exact path, and unconditional because there is no /api/v1/emails twin: with
	// ABS off it 404s instead of 301ing into a route that does not exist either.
	"/api/emails/send-ebook-to-device",
	// NOTE: /api/collections is deliberately NOT here. It has a live /api/v1 twin, so
	// it belongs in absAppAPICollisions + absCollisionDetailRoutes, which are
	// method-aware and gated on ABSAPIEnabled. See the comment on that list.
}

// absReservedPathPrefixes covers ABS sub-trees (e.g. /api/me/sessions/:id).
//
// Adding a route to Handler.Register WITHOUT adding it here is the single most
// dangerous mistake on this surface, because it fails in the most misleading possible
// way: the endpoint exists, the route log lists it, a curl against it appears to work
// (301 → 200), and the client silently receives the /api/v1 app-API shape or a 401.
// It looks implemented and behaves broken.
var absReservedPathPrefixes = []string{
	"/api/me/",
	"/api/libraries/",
	"/api/items/",
	"/api/session/",
	// NOTE: "/api/collections/" was here for exactly one commit, 2026-08-16, and the
	// comment justifying its width said "there is no /api/v1/collections twin — grep
	// confirms this namespace has exactly one implementation". That was TRUE WHEN
	// WRITTEN and FALSE ONE COMMIT LATER, when the native API in
	// handlers/collections.go created the twin — retroactively converting this into
	// the playlists defect, in the same PR that cited the playlists defect.
	//
	// The lesson generalises: "no /api/v1 twin exists" is a fact about a MOMENT, not
	// a property of a namespace, so it cannot justify a permanently wider
	// reservation. The method-aware, flag-gated list is correct whether or not a twin
	// exists today, which is why collections now lives there instead.
}

// absCollisionDetailRoutes are routes inside an absAppAPICollisions namespace that
// ABS serves natively — but ONLY when the ABS surface is actually enabled.
//
// 🔴 THIS LIST IS SEPARATE FROM THE ONE ABOVE FOR ONE REASON: the redirect
// middleware is NOT gated on ABSAPIEnabled. Putting "/api/playlists/" in
// absReservedPathPrefixes reserves it unconditionally, so on an ABS-DISABLED
// deployment — which is the default — GET /api/playlists/123 stops redirecting and
// starts 404ing, because the ABS route that would answer it was never registered.
// That is a working app route broken to make an unimplemented ABS one honest: the
// exact defect that took out 46 live app routes twice (#2332 → #2333 → #2335).
// TestCollidingNamespacesStillRedirect caught it here on the first run.
//
// Gating on the flag means: ABS off → redirect, byte-for-byte as before. ABS on →
// ABS serves it, which is what an ABS deployment asked for.
//
// THE TRAILING SLASH IS LOAD-BEARING. "/api/playlists" itself is NOT reserved even
// with ABS on, so the bare LIST keeps redirecting to the app-API twin; only
// "/api/playlists/<id>" is claimed.
//
// Why the detail path needed claiming at all: opening a playlist in the app calls
// GET /api/playlists/:id, which 301'd into /api/v1/playlists/:id and answered
// {"book_ids":[...]} instead of ABS's {"items":[{"libraryItem":…}]}. The client
// cannot parse that, so every playlist opened EMPTY — reported from the app
// 2026-08-13. The web UI is unaffected either way: it hardcodes an /api/v1 base
// (e.g. DelugeSettingsTab.tsx:24) and never uses the unversioned form.
// 🔴 THIS IS A ROUTE LIST, NOT A PREFIX LIST, AND THE DIFFERENCE WAS A LIVE BUG.
//
// It was written as a prefix subtree match — HasPrefix(path, "/api/playlists/") —
// which reserved the WHOLE subtree for ABS while ABS answers exactly one route in
// it, GET /api/playlists/:id. Measured against production 2026-08-13 immediately
// after that shipped, six working app routes had started 404ing instead of
// redirecting:
//
//	PUT    /api/playlists/:id              DELETE /api/playlists/:id
//	POST   /api/playlists/:id/books        DELETE /api/playlists/:id/books/:bookID
//	POST   /api/playlists/:id/reorder      POST   /api/playlists/:id/materialize
//
// That is the same defect as #2332 → #2333 → #2335 (46 app routes 404'd), recurring
// one level down, inside the very change whose comment warns about it. Reserving a
// namespace for ABS must be as narrow as what ABS actually serves: a reservation
// wider than the implementation converts working routes into 404s silently, because
// a 404 on a redirect is indistinguishable from a route that never existed.
//
// So the match is on METHOD plus the EXACT route shape. A deeper path or a different
// verb belongs to the app API and keeps redirecting.
//
// Originally this was method + "exactly one remaining segment", which was all
// playlists needed. Collections needs two-segment routes
// (/api/collections/:id/book/:bookId), so the rule is now a literal gin-style pattern
// match — which yields the one-segment behaviour as a special case rather than
// loosening it. Widening the matcher is safe in a way that widening a PREFIX is not:
// every route still has to be named explicitly, one line each.
type absCollisionDetailRoute struct {
	Method  string
	Pattern string // gin-style; ":name" matches exactly one non-empty segment
}

var absCollisionDetailRoutes = []absCollisionDetailRoute{
	{Method: http.MethodGet, Pattern: "/api/playlists/:id"},
	{Method: http.MethodGet, Pattern: "/api/authors/:id"},
	// Author portrait (an honest 404; handlers/abs/lissen_endpoints.go). /api/v1/authors
	// is live, so this is claimed by exact shape like the narrator image below.
	{Method: http.MethodGet, Pattern: "/api/authors/:id/image"},
	{Method: http.MethodHead, Pattern: "/api/authors/:id/image"},
	{Method: http.MethodGet, Pattern: "/api/series/:id"},

	// Collections, added 2026-08-16 with the ABS surface in handlers/abs/collections.go.
	// This list is EXACTLY the set registered there — no more (a wider claim 404s the
	// native twin) and no less (a narrower one 301s an ABS client into the app-API
	// shape). The routes the NATIVE api owns alone are deliberately absent and must
	// stay absent: GET /api/collections (ABS lists per-library), PUT
	// /api/collections/:id (ABS uses PATCH), POST /api/collections/:id/materialize.
	//
	// Caveat on POST /api/collections with the ABS surface OFF: it redirects, and a
	// 301 drops the body on many clients, so a create can arrive empty. That is the
	// pre-existing behaviour of the compat redirect for every app-API POST, not
	// something specific to collections, and the alternative — reserving it
	// unconditionally — is strictly worse, because it 404s a route the native twin
	// answers. Fixing it properly means 308 for non-GET across the whole redirect.
	{Method: http.MethodPost, Pattern: "/api/collections"},
	{Method: http.MethodGet, Pattern: "/api/collections/:id"},
	{Method: http.MethodPatch, Pattern: "/api/collections/:id"},
	{Method: http.MethodDelete, Pattern: "/api/collections/:id"},
	{Method: http.MethodPost, Pattern: "/api/collections/:id/book"},
	{Method: http.MethodDelete, Pattern: "/api/collections/:id/book/:bookId"},
	// Batch membership edits, added 2026-09-19. The native API has no
	// /collections/:id/batch/* routes, so claiming them costs no app route.
	{Method: http.MethodPost, Pattern: "/api/collections/:id/batch/add"},
	{Method: http.MethodPost, Pattern: "/api/collections/:id/batch/remove"},

	// Playlist mutations, added 2026-09-19 (handlers/abs/playlists_write.go). Until
	// then every one of these 301'd into /api/v1 and the app re-issued the POST /
	// PATCH / DELETE as a GET, so nothing was ever written.
	//
	// 🔴 TWO OF THESE SHAPES ARE ALSO APP-API ROUTES: POST /api/playlists and
	// DELETE /api/playlists/:id (wire_library_routes.go). With the ABS surface on,
	// the UNVERSIONED form of those two now belongs to ABS — the same trade already
	// made for POST /api/collections and DELETE /api/collections/:id above. Nothing
	// in this repo calls the unversioned form (the web UI's playlistApi.ts uses an
	// /api/v1 base, pinned by TestWebUIUsesOnlyVersionedPlaylistAndCollectionPaths),
	// and /api/v1/playlists itself never passes through the redirect. With ABS off
	// both keep redirecting to the app API exactly as before.
	//
	// Every OTHER app playlist route stays unclaimed and keeps redirecting —
	// PUT /:id, /:id/books, /:id/books/:bookID, /:id/reorder, /:id/materialize —
	// pinned by TestPlaylistReservationDoesNotSwallowAppSubRoutes.
	{Method: http.MethodPost, Pattern: "/api/playlists"},
	{Method: http.MethodPatch, Pattern: "/api/playlists/:id"},
	{Method: http.MethodDelete, Pattern: "/api/playlists/:id"},
	{Method: http.MethodPost, Pattern: "/api/playlists/:id/batch/add"},
	{Method: http.MethodPost, Pattern: "/api/playlists/:id/batch/remove"},
	{Method: http.MethodDelete, Pattern: "/api/playlists/:id/item/:libraryItemId"},

	// Narrator image (an honest 404; see handlers/abs/unsupported.go). The
	// namespace has a live app twin (/api/v1/narrators, /api/v1/narrators/count), so
	// it is claimed by exact shape: /api/narrators/count has one segment fewer and
	// can never match.
	{Method: http.MethodGet, Pattern: "/api/narrators/:id/image"},
	{Method: http.MethodHead, Pattern: "/api/narrators/:id/image"},
}

// absCollisionDetailReserved reports whether (method, path) is a route ABS serves
// natively inside a colliding namespace. The caller must AND this with ABSAPIEnabled.
func absCollisionDetailReserved(method, path string) bool {
	for _, r := range absCollisionDetailRoutes {
		if method == r.Method && absPatternMatches(r.Pattern, path) {
			return true
		}
	}
	return false
}

// absPatternMatches reports whether path matches a gin-style route pattern, where a
// ":name" segment matches exactly one non-empty path segment.
//
// Segment-COUNT equality is the load-bearing part: it is what stops
// "/api/collections/:id" from claiming "/api/collections/abc/materialize", which is a
// native-only route. A HasPrefix match would claim it, and that is precisely the bug
// this whole mechanism exists to prevent.
func absPatternMatches(pattern, path string) bool {
	ps := strings.Split(pattern, "/")
	xs := strings.Split(path, "/")
	if len(ps) != len(xs) {
		return false
	}
	for i, seg := range ps {
		if strings.HasPrefix(seg, ":") {
			if xs[i] == "" {
				return false
			}
			continue
		}
		if seg != xs[i] {
			return false
		}
	}
	return true
}

// absUnimplementedNamespaces are ABS endpoints we do NOT implement, reserved for the
// opposite reason to the lists above: not to protect a route we serve, but to make sure
// the ones we DON'T serve fail honestly.
//
// Without these, an ABS client probing /api/collections gets a 301 into
// /api/v1/collections — the app API — and meets a different JSON shape or a 401. That is
// the exact "looks implemented, behaves broken" failure the comment above warns about,
// arrived at from the other direction. An honest 404 lets a client hide the feature;
// a 301 into a foreign shape makes it look present and broken, and any non-2xx flips
// AudioBooth's connection indicator.
//
// Matched as exact path OR subtree, so /api/collections and /api/collections/:id both 404.
//
// # Why this list is SHORTER than the set of ABS namespaces we lack
//
// A namespace only belongs here if the redirect leads nowhere. Three ABS namespaces —
// authors, series, playlists — collide with namespaces the APP API really serves under
// /api/v1 (19, 18 and 9 routes respectively, see wire_entities_routes.go and
// wire_dedup_routes.go). For those, the 301 is not a lie: it lands on a working handler.
// Listing them here 404s a live route to make an unimplemented one honest, which is a
// strictly worse trade — and because this middleware is NOT gated on ABSAPIEnabled
// (server_lifecycle.go:1219), it would do that on every deployment, including ones with
// the ABS surface switched off.
//
// That is not hypothetical: they WERE listed here when this shipped in #2332, and the
// original justification — "nothing in-repo requests these without the /v1 prefix" —
// checked the CALLER side of the boundary and never the TARGET side. The compatibility
// shim exists precisely for callers that are not in this repo.
//
// So the rule for adding a namespace here is: no /api/v1 twin → honest 404 belongs
// here; a twin exists → leave it out and let the redirect work, which
// TestCollidingNamespacesStillRedirect pins.
//
// # Do NOT check for a twin with grep — it cannot see one
//
// The #2333 fix said "grep for app-API routes under the same name first", and that
// advice was itself wrong: it missed /api/users, which has SEVEN live app routes
// (wire_library_routes.go:88). gin composes a route's path from its RouterGroup at
// registration time, so a grouped route's final path — `users := protected.Group("/users")`
// then `users.GET("", ...)` — exists as a literal NOWHERE in the source. Any text search
// for a route path is structurally blind to grouped registrations, and this codebase
// registers both ways: six prefixed groups today (/auth, /bench, /deluge, /itunes,
// /plugins, /users), everything else direct. Six is enough — /users was one of them.
//
// The only complete oracle is the flattened router: s.router.Routes(). That is what
// TestUnimplementedNamespacesHaveNoAppAPITwin walks, so the check no longer depends on
// anyone remembering to run the right grep.
//
// If one of these is ever implemented on the ABS surface, MOVE it to the lists above
// rather than deleting it — it must stay excluded from the redirect either way.
var absUnimplementedNamespaces = []string{
	// "/api/collections" was here until 2026-08-16, when the surface was actually
	// implemented (handlers/abs/collections.go). It moved to absReservedPaths +
	// absReservedPathPrefixes below. Leaving it here would have been harmless to
	// ROUTING — absReservedPath() matches either list, so the redirect is skipped
	// either way — but it would have left a list titled "endpoints we do NOT
	// implement" naming one we do, and TestUnimplementedABSNamespacesAre404NotRedirect
	// derives its assertions from this list, so it would have demanded a 404 from
	// the route that now answers.
	"/api/podcasts",
}

// absAppAPICollisions are ABS namespaces we do NOT implement but must NOT 404, because
// the app API serves the same name under /api/v1 and the compatibility redirect is the
// only way an unversioned caller reaches it. Declared as data rather than left implicit
// so the regression test can iterate it, and so the next person to extend the list above
// sees the exclusion instead of rediscovering it.
var absAppAPICollisions = []string{
	"/api/authors",
	"/api/series",
	"/api/playlists",
	// Added 2026-08-12, a second instance of the same defect: #2332 404'd this too and
	// #2333 did not catch it, because its twin is registered through a RouterGroup
	// (`protected.Group("/users")`, wire_library_routes.go:88) and the grep used only
	// matched direct registrations. Seven routes, including reset-password — an
	// account-recovery path.
	"/api/users",
	// Added 2026-08-16. Unlike its neighbours here, collections IS implemented on the
	// ABS surface — but only partly, and the partial overlap is the whole point: ABS
	// serves six routes in this namespace and the app API serves six DIFFERENT ones,
	// with only three shared. The namespace as a whole therefore belongs to the app
	// API (redirect by default) and ABS claims its six routes individually, by method
	// and shape, in absCollisionDetailRoutes.
	"/api/collections",
	// Added 2026-09-19 with the ABS narrator-image route. The app API serves
	// /api/v1/narrators and /api/v1/narrators/count (wire_entities_routes.go), so
	// the namespace redirects by default and ABS claims only
	// /api/narrators/:id/image, in absCollisionDetailRoutes.
	"/api/narrators",
}

// absReservedPath reports whether a request path belongs to the ABS surface and must
// therefore skip the /api/* → /api/v1/* compatibility redirect.
func absReservedPath(path string) bool {
	if slices.Contains(absReservedPaths, path) {
		return true
	}
	for _, prefix := range absReservedPathPrefixes {
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	for _, ns := range absUnimplementedNamespaces {
		if path == ns || strings.HasPrefix(path, ns+"/") {
			return true
		}
	}
	return false
}

// errABSCFNeedsAccess is why a boot whose only ABS auth mode is cf is refused
// without the Cloudflare Access team domain and AUD.
var errABSCFNeedsAccess = errors.New("absauth: ABS_AUTH_MODES=cf requires CF_ACCESS_TEAM_DOMAIN and CF_ACCESS_AUD; " +
	"without them no request could ever authenticate")

// The refusals of wireABSRoutes that name a store or a built handler that cannot
// serve the surface. Each is returned from NewServer, which never exits the
// process: the boot stops with the reason, and the caller tears down what it
// had built. They are sentinels so a test (and a caller) can tell one from the
// next with errors.Is.
var (
	errABSNoSessionKeyspace = errors.New("abs: refusing to start: the configured store does not implement the ABS " +
		"session keyspace (PebbleDB is the only supported backend)")
	errABSNoIdentityResolver = errors.New("abs: refusing to start: the configured store cannot resolve ABS identities")
	errABSNoBrowseStore      = errors.New("abs: refusing to start: the configured store cannot serve the library " +
		"browse surface (PebbleDB is the only supported backend)")
	errABSNoSyncKeyspaces = errors.New("abs: refusing to start: the configured store lacks the sync_item/sync_file " +
		"keyspaces. Every client-visible id (libraryItemId, ino) must come from them: a raw Book ULID is 26 chars and " +
		"Absorb splits ids at a fixed offset of 36, and a filesystem inode does not survive a file move")
	errABSNoProgressList = errors.New("abs: refusing to start: the configured store cannot enumerate a user's " +
		"listening positions, so /api/me could only ever report an EMPTY mediaProgress list. Clients DELETE local " +
		"progress rows absent from that list, so serving it would destroy the owner's place in every book")
	errABSNoBookmarkKeyspace = errors.New("abs: refusing to start: the configured store lacks the named-bookmark " +
		"keyspace, so /api/me could only ever report an EMPTY bookmarks list")
	errABSNoAliasUseKeyspace = errors.New("abs: refusing to start: the configured store lacks the sync_alias_use " +
		"keyspace, so progress rows for merged books opened by an old item id could not be kept")
	errABSUserDataNotWired = errors.New("abs: the media-progress provider was NOT wired: /api/me would report an " +
		"EMPTY mediaProgress list, and clients DELETE local progress rows absent from it")
	errABSBookmarkSurfaceMissing = errors.New("abs: the bookmark CRUD routes were NOT registered: creating or " +
		"deleting a bookmark would 404")
	errABSBrowseSurfaceMissing = errors.New("abs: the browse + playback routes were NOT registered: /api/libraries, " +
		"/api/items and /public/session would answer 404")
)

// loadABSConfig validates the ABS settings of snap into the config the surface
// is built from. It is pure (it reads snap and nothing else), so a caller that
// can return an error checks it before building anything: books' Register does
// (ValidateABSConfig), and wireABSRoutes returns the same error for every
// other caller of NewServer. A snap that leaves the surface off is valid.
func loadABSConfig(snap config.Config) (*absauth.Config, error) {
	cfg, err := absauth.Load(absauth.Settings{
		Enabled:          snap.ABSAPIEnabled,
		AuthModes:        snap.ABSAuthModes,
		JWTSecret:        snap.ABSJWTSecret,
		AccessTokenTTL:   snap.ABSAccessTokenTTL,
		RefreshTokenTTL:  snap.ABSRefreshTokenTTL,
		RefreshGrace:     snap.ABSRefreshGrace,
		SessionMaxTTL:    snap.ABSSessionMaxTTL,
		ServerVersion:    snap.ABSServerVersion,
		DefaultLibraryID: snap.ABSDefaultLibraryID,
	})
	if err != nil {
		return nil, err
	}
	if cfg.Enabled && cfg.Modes.CF && !cfg.Modes.JWT && (snap.CFAccessTeamDomain == "" || snap.CFAccessAUD == "") {
		return nil, errABSCFNeedsAccess
	}
	return cfg, nil
}

// ValidateABSConfig is the error a boot with snap's ABS settings is refused
// with in wireABSRoutes: a missing or short ABS_JWT_SECRET, an unparseable
// duration, an unknown auth mode, or cf as the only mode without its Access
// settings. nil when the surface is off or valid. books' Register calls it
// before NewServer so that the refusal is checked ahead of any construction
// and carries errABSMisconfigured; NewServer returns the same error if a caller
// skips it.
func ValidateABSConfig(snap config.Config) error {
	_, err := loadABSConfig(snap)
	return err
}

// wireABSRoutes builds and registers the Audiobookshelf-compatible router group.
//
// It is a NEW TOP-LEVEL GROUP, not a child of /api/v1 (spec §3.6), with its own
// fail-closed identity middleware. Nothing about the existing auth paths changes: the
// `abk_` API-key scheme, browser `sess:` sessions, OAuth, and the fail-open
// Cloudflare-Access middleware on /api/v1 all keep working untouched.
//
// FAIL-CLOSED AT BOOT: if the ABS API is enabled but its configuration is invalid —
// most importantly a missing or too-short ABS_JWT_SECRET — it returns an error, and
// NewServer fails with it, rather than starting a partially-wired auth surface. Starting with a generated secret would
// invalidate every client token on each restart; starting with the surface silently
// disabled would be worse, because the operator would think it was live.
//
// When the flag is off (the default) this registers nothing and returns nil
// immediately.
func (s *Server) wireABSRoutes() error {
	snap := config.Snapshot()
	slog.Info("abs: Audiobookshelf-compatible surface", "enabled", snap.ABSAPIEnabled)
	if !snap.ABSAPIEnabled {
		return nil
	}

	cfg, err := loadABSConfig(snap)
	if err != nil {
		return fmt.Errorf("abs: refusing to start: the Audiobookshelf API is enabled but misconfigured: %w", err)
	}
	for _, w := range cfg.Warnings {
		logger.New("abs").Warn("abs: %s", w)
	}

	// Cloudflare-Access verifier for resolver step 1. It is built independently of
	// buildOAuthWiring's verifier so the ABS group is not coupled to the /api/v1
	// passthrough, and with context.Background() because the remote keyset refreshes
	// lazily in the background as Cloudflare rotates signing keys.
	var verifier cfaccess.CFAssertionVerifier
	oauthCfg := legacyoauth.New(legacyoauth.Config{
		AllowedEmails:    legacyoauth.ParseAllowedEmails(snap.OAuthAllowedEmails),
		DefaultRole:      snap.OAuthDefaultRole,
		ExtraAllowed:     inviteGrantAllowed(s.storeForWiring()),
		OnEmailDisplaced: s.recordEmailDisplaced,
	})
	if cfg.Modes.CF {
		if snap.CFAccessTeamDomain == "" || snap.CFAccessAUD == "" {
			// Not fatal when the JWT resolver can still serve requests; it IS fatal
			// when cf is the only enabled mode (nothing could ever authenticate), and
			// loadABSConfig has already refused that.
			slog.Warn("abs: Cloudflare Access mode is enabled but CF_ACCESS_TEAM_DOMAIN/CF_ACCESS_AUD are unset — " +
				"assertions cannot be verified, so only the JWT resolver will authenticate")
		} else if v, verr := s.absCFVerifier(snap.CFAccessTeamDomain, snap.CFAccessAUD); verr == nil {
			verifier = v
			if len(oauthCfg.AllowedEmails) == 0 {
				// Fail-closed consequence worth shouting about: with an empty allowlist
				// every verified identity is a 403 and nothing is ever provisioned.
				slog.Warn("abs: OAUTH_ALLOWED_EMAILS is empty — every Cloudflare-Access identity will be rejected with 403 " +
					"and no user will be provisioned")
			}
		} else {
			if !cfg.Modes.JWT {
				return fmt.Errorf("abs: refusing to start: Cloudflare Access verifier init failed and cf is the only enabled auth mode: %w", verr)
			}
			slog.Error("abs: Cloudflare Access verifier init failed — only the JWT resolver will authenticate", "err", verr)
		}
	}

	// Every capability below is resolved through database.AsCapability, never a
	// bare assertion: a decorator on s.store (the indexedStore, from NewServer on,
	// until 07-S3) embeds database.Store, so it carries none of these ABS keyspace
	// methods itself. A bare assertion here is a refused boot on a healthy server.
	absStore, ok := database.AsCapability[abshandler.Store](s.Ops())
	if !ok {
		return errABSNoSessionKeyspace
	}
	identityStore, ok := database.AsCapability[servermiddleware.ABSIdentityStore](s.Ops())
	if !ok {
		return errABSNoIdentityResolver
	}
	backfillABSSessionExpiry(s.Ops(), cfg, time.Now())

	// Phase 3 / Phase 5b capabilities. Each is a type assertion rather than a Store
	// interface change (repo rule: store.go stays untouched, new capabilities live in
	// their own file and are obtained by assertion). PebbleDB is the only supported
	// backend and satisfies all of them.
	//
	// FAIL CLOSED on the two that gate the surface: without them the browse + playback
	// routes would not be registered at all, so /api/libraries would answer a JSON 404
	// while the startup log claimed the ABS API was up. Refusing the boot is the correct outcome.
	libraryStore, ok := database.AsCapability[abshandler.LibraryStore](s.Ops())
	if !ok {
		return errABSNoBrowseStore
	}
	syncIdentity := database.AsSyncIdentityStore(s.Ops())
	syncFiles := database.AsSyncFileStore(s.Ops())
	if syncIdentity == nil || syncFiles == nil {
		return errABSNoSyncKeyspaces
	}

	// Phase 6: the user-scoped payload of /api/me, /login and /auth/refresh.
	//
	// FAIL CLOSED, and harder than the rest of this function does. Once the store
	// holds a single ABS progress record, a nil provider is not "not implemented yet"
	// — it is active data destruction: /api/me would answer a 200 with an empty
	// mediaProgress, and AudioBooth DELETES every local progress row absent from that
	// list (§1.8.1). Refusing the boot is the only correct outcome, and it is unreachable in
	// practice because PebbleDB (the only supported backend) satisfies both
	// capabilities asserted here, as well as the sync-identity and library ones
	// already asserted above.
	progressList, ok := database.AsCapability[abshandler.ProgressListStore](s.Ops())
	if !ok {
		return errABSNoProgressList
	}
	bookmarkStore := database.AsBookmarkStore(s.Ops())
	if bookmarkStore == nil {
		return errABSNoBookmarkKeyspace
	}
	// Which merge-loser item ids each user's client has addressed. Required: the
	// client-facing progress list carries a row for exactly those ids, and
	// without the record a client that opened a merged book by its old id loses
	// that book's progress row on its next refresh (abs/item_ref.go).
	aliasUses := database.AsSyncAliasUseStore(s.Ops())
	if aliasUses == nil {
		return errABSNoAliasUseKeyspace
	}
	// The upper bound of the one-time per-user alias seed (abs/userdata.go
	// aliasSeedSince): the moment this server first ran with alias-use
	// tracking. Written once, on this first start, and read back unchanged on
	// every later one; from then on every alias use is recorded as it
	// happens, so seeding rows touched after it would record aliases the
	// client never held. Unreadable means refuse to start: a guessed cutoff
	// would either drop aliases the client holds or re-create the stats
	// double count.
	aliasSeedCutoff, err := aliasUses.SyncAliasUseSeedCutoff(time.Now())
	if err != nil {
		return fmt.Errorf("abs: refusing to start: the alias seed cutoff could not be read or recorded: %w", err)
	}
	userData, err := abshandler.NewUserData(abshandler.UserDataOptions{
		Progress:  progressList,
		Bookmarks: bookmarkStore,
		// syncIdentity supplies libraryItemId. It MUST be the 36-char sync UUID: a raw
		// 26-char Book ULID mis-truncates at Absorb's fixed offset of 36.
		Identity: syncIdentity,
		// libraryStore is the duration source (sum-of-tracks, §5b). `isFinished:true`
		// with a zero duration sets the client's currentTime to 0.
		Library:         libraryStore,
		AliasUses:       aliasUses,
		AliasSeedCutoff: aliasSeedCutoff,
	})
	if err != nil {
		return fmt.Errorf("abs: refusing to start: the media-progress provider could not be built: %w", err)
	}

	resolver := servermiddleware.NewABSIdentityResolver(cfg, verifier, oauthCfg, identityStore)
	handler, err := abshandler.New(abshandler.Options{
		Config:   cfg,
		Store:    absStore,
		Resolver: resolver,
		// The COMPLETE per-user progress + bookmark lists. Never nil, never paginated:
		// see the fail-closed block above and internal/server/handlers/abs/userdata.go.
		UserData: userData,

		Library: libraryStore,
		// Book hits come from the shared search result cache (nil = direct).
		SearchResults: s.searchResults,
		// Each user's explicit-content opt-in (internal/audience). A store
		// without the per-user preference keyspace reads every user as not
		// opted in: the narrow default.
		Prefs:    absAudiencePrefs(s.Ops()),
		Identity: absIdentityAdapter{SyncIdentityStore: syncIdentity, SyncFileStore: syncFiles},
		// Chapters and Progress are OPTIONAL by design: without chapters the mapper
		// synthesizes one per track (what real ABS does for a multi-file book anyway),
		// and without progress a session still plays, it just starts at 0.
		Chapters:    asChapterStore(s.Ops()),
		Playlists:   asPlaylistStore(s.Ops()),
		Collections: asCollectionStore(s.Ops()),
		// A dynamic collection with a per-user rule is evaluated for the signed-in
		// user on every read; the stored list is never served for it. It is the same
		// handler the native routes use, resolved on first use.
		CollectionViewerMembers: func(ctx context.Context, cols []database.Collection, viewerID string) (abshandler.ViewerMembers, error) {
			viewer, err := s.collectionHandler().ViewerMembers(ctx, cols, viewerID)
			unavailable := make(map[string]struct{}, len(viewer.Unavailable))
			for id := range viewer.Unavailable {
				unavailable[id] = struct{}{}
			}
			return abshandler.ViewerMembers{Sets: viewer.Sets, Unavailable: unavailable}, err
		},
		Progress: asProgressStore(s.Ops()),
		// Phase 6 write half. Already asserted non-nil above (bookmarkStore), so
		// the CRUD routes always register on the supported backend.
		Bookmarks: bookmarkStore,
		// The failure throttle's bucket is the tunnel visitor, not the connector.
		ThrottleKey: loginThrottleKey,
		// Under core identity the bucket is the visitor ClientBucket names; nil
		// (HEAD's gin copy decides) on a server built without an identity.
		IdentityThrottleKey: s.identityThrottleKey(),
		// One throttle for both password logins (see s.loginThrottle).
		Throttle:    s.loginThrottle(),
		AliasUses:   aliasUses,
		CoverRoot:   libroot.Dir(),
		LibraryName: "Books",
		// SSO's browser hop prefers a configured public URL over the request Host
		// (openid.go oidcOrigin), in the same order buildOAuthWiring uses for
		// provider redirects. Read per request: s.externalURL is set in Start,
		// after routes are wired.
		PublicOrigin: func() string {
			if base := strings.TrimSpace(config.Snapshot().OAuthRedirectBaseURL); base != "" {
				return base
			}
			return s.externalURL
		},
	})
	if err != nil {
		return fmt.Errorf("abs: refusing to start: handler construction failed: %w", err)
	}

	// Warm the contributor cache in the background. Building it is a full-library
	// scan (~6s here), so without this the FIRST request after every restart pays
	// it — and that request is normally the client's Authors tab, which then looks
	// like a hang. Measured: 6,104ms cold vs 105ms warm.
	//
	// 🔑 Waits for the memdb warmup first. The cache stores the set of authors of
	// VISIBLE books; building it against a half-published memdb would cache a view
	// of a library that does not exist yet, and it would then be served for the
	// whole TTL. A slow-but-correct warm beats a fast wrong one.
	//
	// The store is passed as an ARGUMENT, so it is read here, synchronously, and
	// cannot be read inside the goroutine. See spawnContributorWarm for why that
	// is a parameter rather than a closure capture.
	spawnContributorWarm(s.Ops(), handler.WarmContributors)

	// Own group so the ABS surface carries its own body limit, distinct from /api/v1.
	// Rate limiting for /login and /auth/refresh is enforced inside the handler (per
	// source IP, counting FAILURES only) rather than as a blanket per-request limiter:
	// §1.9.4 item 3 — Absorb polls /ping every 20 s and syncs every 15 s, and a client
	// retry storm must not be able to lock out a real user or trip an edge WAF ban.
	absGroup := s.router.Group("")
	absGroup.Use(servermiddleware.MaxRequestBodySize(
		int64(config.AppConfig.JSONBodyLimitMB)*1024*1024,
		int64(config.AppConfig.UploadBodyLimitMB)*1024*1024,
	))

	// Opt-in diagnostic: log which credentials each ABS client actually sends. Off
	// unless ABS_AUTH_PROBE is set, because these routes are polled every 15-20s and
	// an always-on per-request line is journal noise outside a diagnostic window.
	// Registered FIRST so it observes every request, including ones the identity
	// middleware then rejects — a request that 401s is exactly the one worth seeing.
	if config.AppConfig.ABSAuthProbeEnabled {
		absGroup.Use(servermiddleware.ABSAuthProbe())
		slog.Warn("abs: auth probe ENABLED — every ABS request logs which credentials it carried. " +
			"Credential VALUES are never logged (booleans and lengths only), but this is verbose; " +
			"unset " + servermiddleware.ABSAuthProbeEnvVar + " when the diagnostic window is over")
	}
	// Aggregate password-guessing ceilings (login_gate.go) in front of the ABS
	// password login only; /auth/refresh does no password work.
	absGroup.Use(s.loginCeilingMiddleware(func(c *gin.Context) bool {
		return c.Request.Method == http.MethodPost && c.FullPath() == "/login"
	}, respondABSLoginError)) // ABS clients parse {"error": msg}, not the web envelope
	handler.Register(absGroup)

	// Each of the three is unreachable while the assertions and NewUserData
	// above refuse the boot first; they stay as the belt for a handler change
	// that stops registering what it was given.
	if !handler.HasUserDataProvider() {
		return errABSUserDataNotWired
	}
	if !handler.HasBookmarkSurface() {
		return errABSBookmarkSurfaceMissing
	}
	if !handler.HasBrowseSurface() {
		return errABSBrowseSurfaceMissing
	}
	if asProgressStore(s.Ops()) == nil {
		slog.Warn("abs: no listening-progress store is wired — every play session will report currentTime 0. " +
			"AudioBooth takes max() on position at session start while ignoring timestamps, so a 0 there silently " +
			"rewinds the listener to the start of the book.")
	}

	slog.Info("abs: Audiobookshelf-compatible surface enabled (auth + library browse + direct playback + user progress/bookmarks)",
		"modes", strings.Join(cfg.ModeNames(), ","),
		"server_version", cfg.ServerVersion,
		"access_token_ttl", cfg.AccessTTL.String(),
		"refresh_token_ttl", cfg.RefreshTTL.String(),
		"refresh_grace", cfg.RefreshGrace.String(),
		"library_id", cfg.DefaultLibraryID,
		"library_root", libroot.Dir(),
		"routes", len(absRouteList()),
	)
	// Logged individually so an operator can diff the live surface against the ABS
	// protocol without reading the source, and so a route that exists but was never
	// added to absReservedPath is visible next to the ones that were.
	for _, route := range absRouteList() {
		slog.Info("abs: route registered", "route", route)
	}
	return nil
}

// absIdentityAdapter joins the two independent sync keyspaces into the single
// interface the handler consumes. They are separate store files on purpose (separate
// locks, separate concerns); the handler only cares that both are present.
type absIdentityAdapter struct {
	database.SyncIdentityStore
	database.SyncFileStore
}

// asChapterStore returns the persisted-chapter capability, or nil when the store does
// not have it. Optional: the mapper synthesizes chapters from track durations
// otherwise.
func asChapterStore(s any) abshandler.ChapterStore {
	if cs, ok := database.AsCapability[abshandler.ChapterStore](s); ok {
		return cs
	}
	return nil
}

// asProgressStore returns the listening-progress capability, or nil. Optional, but a
// nil one means PlaySession.currentTime is always 0 — which silently rewinds the user
// (§1.8.7) — so the caller warns about it.
func asProgressStore(s any) abshandler.ProgressStore {
	if ps, ok := database.AsCapability[abshandler.ProgressStore](s); ok {
		return ps
	}
	return nil
}

// absRouteList is the registered ABS surface, for tests and for the startup log.
//
// Every entry here must also be covered by absReservedPath above (unversioned /api
// paths only) or it 301s into /api/v1 and looks implemented while behaving broken.
func absRouteList() []string {
	return []string{
		"GET /ping",
		"GET /status",
		"POST /login",
		"POST /auth/refresh",
		// OpenID web-flow endpoints (Handler.Register). Absent from this
		// list from their introduction until 2026-08-14, which made the list's
		// "every registered route" claim false — the N-8 audit finding, confirmed
		// against a runtime router.Routes() dump (47 listed vs 49 real; see
		// docs/reference/abs-implementation-status.md). Root paths, so the /api
		// reserved-path guard ignores them by design.
		"GET /auth/openid",
		// Hop 2 of the SSO flow (2026-10-19): the system-browser hop where
		// Cloudflare Access authenticates the person. See handlers/abs/openid.go.
		"GET " + abshandler.OIDCBrowserPath,
		"POST " + abshandler.OIDCBrowserPath, // the consent page's Allow/Deny
		"GET /auth/openid/callback",
		"POST /logout",
		"POST /api/authorize",
		"GET /api/me",
		"GET /api/me/sessions",
		"DELETE /api/me/sessions/:id",
		// Phase 3 — library browse.
		"GET /api/libraries",
		"GET /api/libraries/:libraryId",
		"GET /api/libraries/:libraryId/items",
		"GET /api/libraries/:libraryId/personalized",
		"GET /api/libraries/:libraryId/series",
		"GET /api/libraries/:libraryId/collections",
		"GET /api/libraries/:libraryId/playlists", // real data since 2026-08-13; was h.EmptyPage
		// Detail route. The list shipped without it, so opening a playlist 301'd
		// into the app API and rendered empty — reported from the app 2026-08-13.
		"GET /api/playlists/:id",
		// Playlist mutations (2026-09-19). Reserved in absCollisionDetailRoutes.
		"POST /api/playlists",
		"PATCH /api/playlists/:id",
		"DELETE /api/playlists/:id",
		"POST /api/playlists/:id/batch/add",
		"POST /api/playlists/:id/batch/remove",
		"DELETE /api/playlists/:id/item/:libraryItemId",
		// Collections (Handler.Register). Absent from this list until 2026-09-19,
		// so the reservation guard never checked them; listed now with the batch
		// routes added the same day.
		"GET /api/collections/:id",
		"POST /api/collections",
		"PATCH /api/collections/:id",
		"DELETE /api/collections/:id",
		"POST /api/collections/:id/book",
		"DELETE /api/collections/:id/book/:bookId",
		"POST /api/collections/:id/batch/add",
		"POST /api/collections/:id/batch/remove",
		"GET /api/libraries/:libraryId/authors",
		"GET /api/authors/:id",
		"GET /api/authors/:id/image",
		"HEAD /api/authors/:id/image",
		"GET /api/series/:id",
		"GET /api/libraries/:libraryId/narrators",
		"GET /api/narrators/:id/image",
		"HEAD /api/narrators/:id/image",
		"POST /api/emails/send-ebook-to-device",
		"GET /api/libraries/:libraryId/filterdata",
		"GET /api/libraries/:libraryId/stats",
		"GET /api/libraries/:libraryId/search",
		"GET /api/libraries/:libraryId/recent-episodes",
		"GET /api/items/:id",
		"POST /api/items/batch/get",
		"GET /api/items/:id/cover (no credentials required)",
		// Phase 5b — playback, direct play only.
		"POST /api/items/:id/play",
		"GET /api/items/:id/file/:ino",
		"GET /api/items/:id/file/:ino/download",
		"POST /api/session/:id/sync",
		"POST /api/session/:id/close",
		// Offline upload, single-session half (§1.8.8 item 1). A 2xx stub: it
		// exists so ShelfPlayer's maxAttempts:1 probe cannot 404 the connection
		// offline. Covered by the "/api/session/" entry in
		// absReservedPathPrefixes — listed HERE because
		// TestABSReservedPath_CoversEVERYRegisteredUnversionedRoute walks this
		// list, so a route missing from it is a route the guard never checks.
		"POST /api/session/local",
		// Offline upload, bulk half (2026-09-19). Covered by "/api/session/".
		"POST /api/session/local-all",
		"GET /public/session/:id/track/:index (unauthenticated)",
		// Phase 6 — progress mutation. Every one is covered by the "/api/me/"
		// entry in absReservedPathPrefixes; they are listed here because
		// TestABSReservedPath_CoversEVERYRegisteredUnversionedRoute walks THIS
		// list, so a route missing from it is a route the guard never checks.
		"GET /api/me/progress",
		"GET /api/me/progress/:id",
		"PATCH /api/me/progress/:id",
		"PATCH /api/me/progress/batch/update",
		"DELETE /api/me/progress/:id",
		// The shape AudioBooth actually sends (GET, under /api/me/progress) plus
		// tolerated aliases — see Handler.Register.
		"GET /api/me/progress/:id/remove-from-continue-listening",
		"POST /api/me/progress/:id/remove-from-continue-listening",
		"POST /api/me/item/:id/remove-from-continue-listening",
		"GET /api/me/item/:id/remove-from-continue-listening",
		// Phase 6 — listening statistics. 200, not 404: any non-2xx flips the
		// client's connection indicator orange (see stats.go).
		"GET /api/me/listening-stats",
		"GET /api/me/listening-sessions",
		"GET /api/me/stats/year/:year",
		"GET /api/me/item/listening-sessions/:id",
		// Phase 6 — bookmarks CRUD.
		"GET /api/me/bookmarks/:id",
		"POST /api/me/item/:id/bookmark",
		"PATCH /api/me/item/:id/bookmark",
		"DELETE /api/me/item/:id/bookmark/:time",
	}
}

// asPlaylistStore returns the user-playlist capability, or nil when the store does
// not have it. Optional: a nil store keeps GET /api/libraries/:id/playlists
// answering the empty page it answered before this was wired, which is a valid
// Page<T> — never a 500.
func asPlaylistStore(s any) abshandler.PlaylistStore {
	if ps, ok := database.AsCapability[abshandler.PlaylistStore](s); ok {
		return ps
	}
	return nil
}

// asCollectionStore narrows the store to the collection slice, or nil when the
// backend does not implement it. Nil is a supported state: the list route falls
// back to the empty page and the write routes report the feature unavailable,
// rather than the whole ABS surface failing to build.
func asCollectionStore(s any) abshandler.CollectionStore {
	if cs, ok := database.AsCapability[abshandler.CollectionStore](s); ok {
		return cs
	}
	return nil
}

// spawnContributorWarm waits for the memdb warmup, then builds the contributor
// cache, on a background goroutine.
//
// The store is a PARAMETER, and that is the entire reason this function exists.
//
// s.store is a plain field, and until 2026-09-13 Server.Start overwrote it with the
// Bleve indexedStore wrapper (server_lifecycle.go; NewServer installed it from
// then until 07-S3). This goroutine is spawned at
// route-wiring time, from NewServer, BEFORE Start runs. So reading s.Ops()
// from the goroutine body is an unsynchronized read racing any such write, and
// the two outcomes used to disagree: the old bare store.(*database.PebbleStore)
// assertion succeeded against the bare store and failed against the wrapper, so
// whether the warm waited at all was decided by scheduling. Losing that race
// means building the cache against a half-published memdb and serving a view of
// a library that does not exist for the whole TTL.
//
// resolveWarmupWaiter alone would only make both outcomes CORRECT; it leaves the
// unsynchronized read in place. Hoisting the read out of the goroutine removes
// the race -- but a hoist inside the caller is held in place by nothing except a
// comment asking the next editor not to move one line. That is not a guarantee,
// and the failure it protects against is silent.
//
// Passing the store as an argument makes it a language guarantee instead: Go
// evaluates arguments in the CALLER, before the callee runs, so the goroutine
// has no expression that could reach s.store however this is later edited.
//
// This also makes the ordering testable, which it previously was not. The old
// shape could only be exercised through wireABSRoutes, which returns early
// unless ABSAPIEnabled is set and refuses a misconfigured ABS
// block -- so -race never entered this path at all, and the detector's silence
// on the racy version was absence of coverage, not absence of a race.
func spawnContributorWarm(store any, warm func(context.Context)) {
	go func() {
		if w, ok := resolveWarmupWaiter(store); ok {
			w.WaitForWarmup()
		}
		warm(context.Background())
	}()
}

// warmupWaiter is the one method the contributor-cache warm needs before it may
// read the memdb.
type warmupWaiter interface {
	WaitForWarmup()
}

// resolveWarmupWaiter finds the memdb warmup gate through any store decorator
// (Server.Start installed the Bleve indexedStore until 2026-09-13, NewServer until
// 07-S3).
//
// This is a named function rather than an inline assertion for the same reason
// resolveVGBackfiller is: a guard that cannot reach the production call site does
// not guard it. TestWarmupWaiterResolvesThroughDecorator calls THIS, so reverting
// it to a bare `s.Ops().(*database.PebbleStore)` turns that test red.
//
// The bare form was live until 2026-08-19 and its failure mode is the one the
// comment at the call site describes: skip the wait, build the contributor cache
// against a half-published memdb, and serve that view of a library that does not
// exist for the whole TTL. Its argument is now captured synchronously at wire
// time, so the value reaching here is the bare store deterministically and this
// resolves trivially; going through the chain is what keeps that true if the
// wiring order ever changes and a decorated store starts arriving instead.
func resolveWarmupWaiter(s any) (warmupWaiter, bool) {
	return database.AsCapability[warmupWaiter](s)
}

// errAccessVerifierUnbound is absCFVerifier's answer under core identity when
// books bound no Access verifier (its own build failed): the ABS surface then
// has no verifier, exactly as when its own build failed at HEAD.
var errAccessVerifierUnbound = errors.New("abs: the Cloudflare Access verifier books wired under core identity is not bound")

// absCFVerifier is the Cloudflare Access verifier of the ABS surface's resolver
// step 1, for a team domain and AUD both set.
//
// Off identity it is HEAD's own: a network JWKS verifier built here, independent
// of the /api/v1 passthrough's. Under core identity (WithIdentity) it is the
// handle books built for the Access extension and WithAccessVerifier hands this
// server: the same NewCFAccessVerifier over the same team domain and AUD, bound
// before NewServer runs (identityFor), so a request is verified against the same
// Cloudflare key set with the same issuer and audience checks, only through one
// verifier instead of two. The handle is late (cfaccess.LateVerifier): a test
// that boots the whole module rebinds it to a fake of its own, and nothing else
// can, so production changes nothing but which of two identical verifiers answers.
//
// A handle that is absent or unbound is a build failure, as at HEAD (the caller
// takes its verifier-init-failed branch: JWT only, or a refusal to start when cf
// is the only mode). It is never handed on: an unbound handle would count as an
// enabled verifier and answer 401 to every assertion where HEAD fell through to
// the bearer.
func (s *Server) absCFVerifier(teamDomain, aud string) (cfaccess.CFAssertionVerifier, error) {
	if s.identity == nil {
		return cfaccess.NewCFAccessVerifier(context.Background(), teamDomain, aud)
	}
	if b, ok := s.accessVerifier.(interface{ Bound() bool }); !ok || !b.Bound() {
		return nil, errAccessVerifierUnbound
	}
	return s.accessVerifier, nil
}

// absAudiencePrefs is the per-user preference reader the ABS surface resolves
// explicit-content opt-ins through, or nil when the store has none.
func absAudiencePrefs(ops any) audience.PrefReader {
	if r, ok := database.AsCapability[audience.PrefReader](ops); ok {
		return r
	}
	return nil
}
