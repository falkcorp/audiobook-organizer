// file: internal/server/wire_mcp_routes.go
// guid: 0c8a5c27-2031-48c4-ab28-fc05f958b12f

package server

import (
	"net/http"
	"slices"

	"github.com/gin-gonic/gin"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/playlist"
	audiobookshandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/audiobooks"
	metadatahandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/server/mcp"
	servermiddleware "github.com/falkcorp/audiobook-organizer/internal/server/middleware"
)

// wireMCPRoutes registers the endpoint AI apps connect to. The routes take any
// signed-in caller: each tool asks for its own permissions.
func (s *Server) wireMCPRoutes(protected *gin.RouterGroup, names mcp.Names, books *audiobookshandler.Handler, meta *metadatahandler.Handler, imports *mcpImporter) {
	if s.audiobookService == nil {
		return
	}
	h := mcp.New(&mcp.Deps{
		Version:   appVersion,
		Enabled:   func() bool { return s.mcpEnabled != nil && s.mcpEnabled() },
		Caller:    s.mcpCaller(),
		Library:   s.audiobookService,
		Store:     s.storeForWiring(),
		Names:     names,
		Elsewhere: s.elsewhereStore(),
		Playlists: playlist.NewService(s.storeForWiring(), s.SearchIndex),
		Editor:    &mcpEditor{s: s, books: books, meta: meta},
		Importer:  imports,
	})
	protected.POST("/mcp", h.Serve)
	// The protocol's other two methods, which a server that keeps no sessions
	// answers 405.
	protected.GET("/mcp", h.Serve)
	protected.DELETE("/mcp", h.Serve)
	protected.GET("/me/ai-access", h.GetAccess)
	protected.GET("/me/ai-edits", h.GetEdits)
	// A person in the web app only: a key or an AI app must not widen its own reach.
	s.credRoute(protected, http.MethodPut, "/me/ai-access", h.PutAccess)
}

// mcpCaller says who an AI app acts as: the signed-in person, narrowed to the
// key's scopes when a key signed them in (permHolds judges the request's own
// principal, not the person's roles).
func (s *Server) mcpCaller() func(*gin.Context) mcp.Caller {
	holds := s.permHolds()
	return func(c *gin.Context) mcp.Caller {
		// The copy, never c: gin reuses c for another request once this one
		// is answered, and a call can still be running then.
		own := c.Copy()
		caller := mcp.Caller{Name: "the local user", Via: "authentication is off",
			Can: func(p auth.Permission) bool { return holds(own, p) }}
		u, ok := auth.UserFromContext(own.Request.Context())
		if !ok {
			u, ok = servermiddleware.CurrentUser(own)
		}
		if !ok || s.mcpAuthOff(own) {
			return caller
		}
		caller.UserID, caller.Name, caller.SignedIn = u.ID, u.Username, true
		caller.Via = string(servermiddleware.CurrentAuthMethod(own))
		if k, ok := servermiddleware.CurrentAPIKey(own); ok {
			caller.Via = "key:" + k.Name
		}
		if servermiddleware.CurrentAuthMethod(own) == auth.MethodAPIKey {
			caller.ViewOnly = !slices.ContainsFunc(auth.All(), func(p auth.Permission) bool {
				return p != auth.PermLibraryView && caller.Can(p)
			})
		}
		return caller
	}
}

func (s *Server) mcpAuthOff(c *gin.Context) bool {
	if s.identity != nil {
		return s.identity.Bridge.AuthOff(c.Request.Context())
	}
	return !config.AppConfig.EnableAuth
}
