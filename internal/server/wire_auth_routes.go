// file: internal/server/wire_auth_routes.go
// guid: a1b2c3d4-e5f6-7890-abcd-ef1234567890

package server

import (
	"net/http"

	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
	"github.com/gin-gonic/gin"
)

// Core's routes that replace HEAD's account routes. Each name is written as it
// should read in a 410's message (gone).
const (
	coreSetupRoute         = "POST /api/core/v1/auth/setup"
	coreLoginRoute         = "POST /api/core/v1/auth/login"
	coreLogoutRoute        = "POST /api/core/v1/auth/logout"
	coreBootstrapRoute     = "POST /api/core/v1/auth/bootstrap"
	coreProvidersRoute     = "GET /api/core/v1/auth/providers"
	coreInviteRoutes       = "POST /api/core/v1/auth/invites/lookup and POST /api/core/v1/auth/invites/accept"
	coreProfileRoute       = "PATCH /api/core/v1/me"
	corePasswordRoutes     = "PUT /api/core/v1/me/password (your own) or POST /api/core/v1/users/{id}/reset-password (another user's)"
	coreSessionsRoute      = "GET /api/core/v1/me/sessions"
	coreSessionRevokeRoute = "DELETE /api/core/v1/me/sessions/{publicID}"
	coreDisableRoute       = "POST /api/core/v1/users/{id}/disable"
	coreEnableRoute        = "POST /api/core/v1/users/{id}/enable"
	coreResetRoute         = "POST /api/core/v1/users/{id}/reset-password"
)

// wireAuthRoutes registers the /auth group (public + protected) routes.
// Handler instantiation stays in wireHandlers; this method only registers.
//
// Accounts, sign-in, sessions, passwords, invitations and first-run setup are
// core's (/api/core/v1/auth, /me and /users). HEAD's routes for them read and
// wrote books' own user and session rows, which the identity cutover retired,
// so each answers 410 and names core's route. A stub touches no account, sets
// or clears no cookie and reads no body: a public one therefore needs no
// limiter, and a protected one keeps the guard its live route had, so who is
// refused before it does not change.
func (s *Server) wireAuthRoutes(
	api *gin.RouterGroup,
	authMiddleware gin.HandlerFunc,
	authH *handlers.AuthHandler,
	apiKeyH *handlers.APIKeyHandler,
) {
	authGroup := api.Group("/auth")
	{
		authGroup.GET("/status", authH.GetStatus)
		authGroup.POST("/setup", gone(coreSetupRoute))
		authGroup.POST("/login", gone(coreLoginRoute))
		authGroup.POST("/accept-invite", gone(coreInviteRoutes))
		authGroup.GET("/invite/:token", gone(coreInviteRoutes))
		authGroup.POST("/bootstrap", gone(coreBootstrapRoute))
		authGroup.GET("/oauth-providers", gone(coreProvidersRoute))
	}

	authProtected := authGroup.Group("")
	authProtected.Use(authMiddleware)
	{
		// s.credRoute refuses an API key (any key, any scope) on routes that
		// change credentials or identity: without it an admin key could
		// reset or mint a sign-in for an admin and hold an interactive
		// session. Inventory and reasons:
		// docs/plans/2026-10-07-apikey-expiry-and-privilege.md.
		authProtected.GET("/me", authH.Me)
		s.credRoute(authProtected, http.MethodPatch, "/me", goneToAUser(coreProfileRoute))
		authProtected.POST("/logout", gone(coreLogoutRoute))
		authProtected.GET("/sessions", goneToAUser(coreSessionsRoute))
		authProtected.DELETE("/sessions/:id", goneToAUser(coreSessionRevokeRoute))
		s.credRoute(authProtected, http.MethodPut, "/me/password", goneToAUser(corePasswordRoutes))
		// The guest's one-time phone-app key under core identity: the page calls it
		// right after core's accept with the session the accept gave it
		// (guest_key_claim.go). A credRoute because it hands out a credential, so
		// an API key or ABS token is refused; the delegated session of an accept
		// passes.
		s.credRoute(authProtected, http.MethodPost, "/phone-key/claim", s.handleClaimGuestKey)
		// A key may manage its own user's keys (clamped to its own expiry);
		// creating a key for ANOTHER user mints a credential for them and is
		// refused at the route. Re-enabling an inactive key is handing a
		// credential back, so PATCH is guarded whoever owns it.
		s.credRouteWhen(authProtected, http.MethodPost, "/api-keys", apiKeyCreateForAnotherUser, apiKeyH.Create)
		authProtected.GET("/api-keys", apiKeyH.List)
		authProtected.GET("/api-keys/:id", apiKeyH.Get)
		s.credRoute(authProtected, http.MethodPatch, "/api-keys/:id", apiKeyH.UpdateStatus)
		authProtected.DELETE("/api-keys/:id", apiKeyH.Revoke)
		// POST /api-keys/:id/rotate was retired by 01-P81k: it answers 410 Gone
		// for one release (owner decision D9) and is then removed. Create a new
		// key and revoke the old one instead. Under core identity the
		// conditional credential guard is a pass-through (credGuardMiddleware,
		// since B10g), so the stub answers 410 to every caller and mints
		// nothing; apiKeyOwnedByAnotherUser is consulted only by the pre-identity
		// guard.
		s.credRouteWhen(authProtected, http.MethodPost, "/api-keys/:id/rotate", s.apiKeyOwnedByAnotherUser,
			gone("POST /api/v1/auth/api-keys (create a new key), then DELETE /api/v1/auth/api-keys/:id (revoke the old one)"))
	}
}
