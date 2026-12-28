// file: internal/server/wire_repairs_routes.go
// guid: 4a9c1e62-3f75-4d08-b8a6-5e2d7c0b9f13

package server

import (
	"context"
	"slices"

	"github.com/gin-gonic/gin"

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
		s.repairsOpAccessCheck = s.newRepairsOpAccess(s.permHolds())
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
