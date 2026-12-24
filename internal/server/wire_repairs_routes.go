// file: internal/server/wire_repairs_routes.go
// guid: 4a9c1e62-3f75-4d08-b8a6-5e2d7c0b9f13

package server

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	coreauth "github.com/falkcorp/mediacore/auth"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/server/authbridge"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers/opaccess"
	repairshandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/repairs"
	servermiddleware "github.com/falkcorp/audiobook-organizer/internal/server/middleware"
)

// wireRepairsRoutes registers the Repairs lane routes on the protected group.
// The route gates are library.view for the two list reads and the rows read,
// and library.edit_metadata for starting a plan or an apply (which change, or
// lead to changing, the library), matching the review-queue mutations. They
// are only the floor: once the handler knows the fixer it checks every
// permission the fixer requires (repairs.RequiredPermissions: the lane's
// library.edit_metadata, or what a repairs.PermissionScoped fixer names, e.g.
// the missing-files fixer's settings.manage), with the same semantics as
// s.perm, on the plan, apply and owner-apply POSTs and also on the rows read,
// because plan rows carry other users' data and a guest holds library.view.
// GET /repairs lists every fixer to a library.view caller but leaves the
// last-run pointers off the ones the caller may not use.
func (s *Server) wireRepairsRoutes(protected *gin.RouterGroup) {
	var enq repairshandler.Enqueuer
	if s.opRegistry != nil {
		enq = s.opRegistry
	}
	h := repairshandler.New(s.repairFixers, enq, s.storeForWiring()).WithPermissionCheck(s.permHolds()).WithOpAccess(s.repairsOpAccess()).
		WithCoreLane(s.repairsCoreLane())
	s.repairsLaneH = h
	protected.GET("/repairs", s.perm(auth.PermLibraryView), h.ListFixers)
	protected.GET("/repairs/owner-status", s.perm(auth.PermLibraryView), h.GetOwnerStatus)
	protected.POST("/repairs/:fixer/plan", s.perm(auth.PermLibraryEditMetadata), h.StartPlan)
	protected.GET("/repairs/:fixer/plan/:op_id/rows", s.perm(auth.PermLibraryView), h.ListPlanRows)
	protected.POST("/repairs/:fixer/apply", s.perm(auth.PermLibraryEditMetadata), h.StartApply)
	// The owner's own apply of one owner-only row: the handler also requires
	// a verified Cloudflare Access sign-in as owner_email, the admin role and
	// a same-origin request.
	protected.POST("/repairs/:fixer/owner-apply", s.perm(auth.PermLibraryEditMetadata), h.OwnerApply)
}

// permCheck is s.perm as a check a handler runs inline, for a permission it
// learns only from the request: every permission is held with auth disabled
// (read once, as s.perm does) and while no user exists (first run). When the
// caller does not hold the permission it writes the 401/403 itself, which is
// what the ops v3 handlers (opsV3Authz.Require) rely on: they return on false
// and write nothing else. A caller that must ask without answering the
// request uses permHolds.
func (s *Server) permCheck() func(*gin.Context, auth.Permission) bool {
	holds := s.permHolds()
	return func(c *gin.Context, p auth.Permission) bool {
		if holds(c, p) {
			return true
		}
		servermiddleware.RespondPermissionDenied(c, p)
		return false
	}
}

// permHolds is permCheck's question without the answer: it reports whether the
// caller holds p and writes nothing, for a handler that decides what to do on
// a refusal itself (the Repairs lane, which lists a fixer the caller may not
// use without its last runs, and refuses a read with its own 403).
func (s *Server) permHolds() repairshandler.PermissionCheck {
	// Under core identity (F4-08 B7) auth off is the auth-disabled principal,
	// not books' EnableAuth, and the atom is judged through the principal stage
	// 12 bound; there is no first-run bypass. A context the identity's Bind did
	// not mark holds nothing there: HEAD's chain would count books' user rows,
	// which M3 drains, and take its first-run bypass on every migrated install.
	if s.identity != nil {
		return func(c *gin.Context, p auth.Permission) bool {
			held, bridged := authbridge.HeldOrAuthOff(c.Request.Context(), string(p))
			return bridged && held
		}
	}
	head := s.permHoldsHead()
	return func(c *gin.Context, p auth.Permission) bool {
		return head(c, p)
	}
}

// permHoldsHead is permHolds under HEAD's own chain (LegacyAuthGin): books'
// EnableAuth read once when the server wires it, and HoldsPermission's
// first-run bypass.
func (s *Server) permHoldsHead() repairshandler.PermissionCheck {
	if !config.AppConfig.EnableAuth {
		return func(*gin.Context, auth.Permission) bool { return true }
	}
	store := s.storeForWiring()
	return func(c *gin.Context, p auth.Permission) bool {
		return servermiddleware.HoldsPermission(store, c, p)
	}
}

// permHoldsLive is permHolds for a request that outlives its permission check:
// an event stream, which stays open for hours. It answers permHolds' question
// (the permissions the request was authenticated with, which for an API key are
// already narrowed to the key's scopes) and then asks the account's current
// roles, so a caller whose role was lowered, or whose account was disabled or
// removed after the stream opened, stops holding what it lost. It can only
// narrow: a permission granted after the stream opened is not held until the
// caller reconnects. Auth disabled and a first run hold everything, as
// permHolds does.
func (s *Server) permHoldsLive() repairshandler.PermissionCheck {
	connected := s.permHolds()
	authOn := config.Snapshot().EnableAuth
	store := s.storeForWiring()
	return func(c *gin.Context, p auth.Permission) bool {
		// Under core identity (F4-08 B7) the recheck is core's: the principal is
		// re-resolved (Identity.Refresh), so a disabled, removed or demoted
		// account stops holding what it lost, as HEAD's recheck below did
		// against books' store, which is no longer the account record.
		if held, bridged := authbridge.HeldLive(c.Request.Context(), string(p)); bridged {
			return held
		}
		if !authOn {
			return connected(c, p)
		}
		// The account count is read only for a request with no user on it (a
		// first run): an authenticated request has users by definition, and the
		// count walks the whole user keyspace.
		u, ok := auth.UserFromContext(c.Request.Context())
		if !ok || u == nil {
			return connected(c, p)
		}
		if !auth.Can(c.Request.Context(), p) {
			return false
		}
		fresh, err := store.GetUserByID(u.ID)
		if err != nil || fresh == nil {
			return false
		}
		if status := strings.ToLower(strings.TrimSpace(fresh.Status)); status != "" && status != "active" {
			return false
		}
		return slices.Contains(servermiddleware.EffectivePermissionsFor(store, fresh), p)
	}
}

// liveRecheckTTL is the shortest time between two live questions an open event
// stream puts to the store about its caller (opaccess.Repairs.WithLiveRecheck).
// It is also how long a role lowered after a stream opened keeps being served,
// and a disabled account or revoked key keeps its stream open.
const liveRecheckTTL = 5 * time.Second

// sessionStillStands reports whether the credential a request came in on still
// stands, for a stream that outlives it: its account exists and is active, the
// API key it came in on (if any) is not revoked, inactive or expired, and the
// session (if any) is not revoked or expired. It fails closed, a store failure
// included: the stream ends and the client reconnects, which re-authenticates
// it. Auth disabled, and a first run with no accounts yet, stand.
func (s *Server) sessionStillStands() func(c *gin.Context) bool {
	// Under core identity (F4-08 B10b2) the question goes to core: the
	// principal stage 12 bound is re-resolved (Identity.Refresh), which fails
	// when its user is disabled or removed, its session or key is gone or
	// expired, its credential epoch moved, or an extension's token ended, and
	// answers for the auth-disabled principal too, so books' EnableAuth is not
	// read. Books' store is no longer the account record there, so HEAD's reads
	// below would answer about rows M3 deletes. It fails closed: no principal
	// is not a first run (HEAD's no-accounts bypass reads books' user count),
	// it is a request core did not authenticate. Identity is the wiring's
	// (WithIdentity), never the request's.
	if id := s.identity; id != nil {
		return func(c *gin.Context) bool {
			p, ok := coreauth.PrincipalFrom(c.Request.Context())
			if !ok || p == nil || id.Refresh == nil {
				return false
			}
			np, err := id.Refresh(c.Request.Context(), p)
			return err == nil && np != nil
		}
	}
	if !config.Snapshot().EnableAuth {
		return func(*gin.Context) bool { return true }
	}
	store := s.storeForWiring()
	return func(c *gin.Context) bool {
		u, ok := auth.UserFromContext(c.Request.Context())
		if !ok || u == nil {
			n, err := store.CountUsers()
			return err == nil && n == 0
		}
		fresh, err := store.GetUserByID(u.ID)
		if err != nil || fresh == nil {
			return false
		}
		if status := strings.ToLower(strings.TrimSpace(fresh.Status)); status != "" && status != "active" {
			return false
		}
		if key, ok := servermiddleware.CurrentAPIKey(c); ok {
			k, err := store.GetAPIKey(key.ID)
			if err != nil || k == nil || k.Status == "revoked" || k.Status == "inactive" {
				return false
			}
			if _, _, refused := servermiddleware.APIKeyExpiryRefusal(k, time.Now()); refused {
				return false
			}
		}
		if sess, ok := servermiddleware.CurrentSession(c); ok {
			freshSess, err := store.GetSession(sess.ID)
			if err != nil || freshSess == nil || freshSess.Revoked || time.Now().After(freshSess.ExpiresAt) {
				return false
			}
			// An open stream outlives the request that authenticated it, so a
			// password change or reset after it opened must end it too: the
			// session's stamp against the user's epoch, both freshly read.
			if !freshSess.CredentialsCurrent(fresh) {
				return false
			}
		}
		return true
	}
}

// repairsOpAccess is the check the generic operations routes apply to a
// Repairs operation's data (result, logs, change journal, listings): the
// caller must hold the op's fixer's permissions, as the Repairs routes require
// (see opaccess.Repairs). It asks permHolds, so auth disabled and a first run
// hold everything, as everywhere else.
//
// There is one instance per server (every route family asks the same one), so a
// route family cannot be left on a stale or differently built check.
func (s *Server) repairsOpAccess() *opaccess.Repairs {
	s.repairsOpAccessOnce.Do(func() {
		s.repairsOpAccessCheck = s.newRepairsOpAccess(s.permHolds()).
			WithLiveHolds(s.permHoldsLive()).
			WithLiveSession(s.sessionStillStands()).
			WithLiveRecheck(liveRecheckTTL, nil)
	})
	return s.repairsOpAccessCheck
}

// newRepairsOpAccess builds the opaccess check over this server's fixers and
// store for a given way of answering "does the caller hold p". repairsOpAccess
// passes the request's own (permHolds); a job that runs after its request is
// gone (the diagnostics export) passes the permissions of the account that
// queued it (opActorHolds).
func (s *Server) newRepairsOpAccess(holds func(c *gin.Context, p auth.Permission) bool) *opaccess.Repairs {
	// A nil *repairs.Registry must not become a non-nil interface: the check
	// then refuses every repairs op rather than calling Get on nil.
	var fixers opaccess.FixerLookup
	if s.repairFixers != nil {
		fixers = s.repairFixers
	}
	// The op lookup scopes a journal row journaled before Source stamping by
	// its op row. Same typed-nil care: no store leaves the check unwired.
	var ops opaccess.OpLookup
	if s.store != nil {
		ops = s.Ops()
	}
	return opaccess.NewRepairs(fixers, ops, holds).WithHiddenBooks(func(ctx context.Context, text string) bool {
		if s.store == nil {
			return false
		}
		hidden, err := s.hiddenBookNames(ctx)
		return err != nil || hidden.Mentions(text)
	})
}

// holdsAccess is the opaccess reader for a fixed permission set.
func (s *Server) holdsAccess(holds func(auth.Permission) bool) *opaccess.Reader {
	return s.newRepairsOpAccess(func(_ *gin.Context, p auth.Permission) bool { return holds(p) }).For(nil)
}

// exportNarrowingPermissions is every permission an export's contents depend
// on: users.manage (user data) and each registered fixer's required permissions
// (which Repairs operations a reader may see). Two accounts that hold the same
// subset of these get the same export.
func (s *Server) exportNarrowingPermissions() []auth.Permission {
	set := map[auth.Permission]bool{auth.PermUsersManage: true}
	if s.repairFixers != nil {
		for _, f := range s.repairFixers.List() {
			for _, p := range repairs.RequiredPermissions(f) {
				set[p] = true
			}
		}
	}
	out := make([]auth.Permission, 0, len(set))
	for p := range set {
		out = append(out, p)
	}
	slices.Sort(out)
	return out
}

// exportNarrowedTo is the part of exportNarrowingPermissions that holds
// reports as held: the set a bundle built for that reader is narrowed to, and
// (as core scopes, diagnosticsNarrowing) the set the download holds the
// downloader to.
func (s *Server) exportNarrowedTo(holds func(auth.Permission) bool) []string {
	out := []string{}
	for _, p := range s.exportNarrowingPermissions() {
		if holds(p) {
			out = append(out, string(p))
		}
	}
	return out
}

// othersUserDataAccess reports whether the request's caller may read other
// users' own data -- their listening state and positions -- where a
// library.view route serves it alongside library data (the merge journals'
// progress, the trash purge's activity row). users.manage, the same
// permission opaccess.Reader.MayReadChange requires for a user-data journal
// row (owner decision, 2026-10-24). It asks permHolds, so auth disabled and a
// first run hold it, as everywhere else.
func (s *Server) othersUserDataAccess() func(*gin.Context) bool {
	holds := s.permHolds()
	return func(c *gin.Context) bool { return holds(c, auth.PermUsersManage) }
}
