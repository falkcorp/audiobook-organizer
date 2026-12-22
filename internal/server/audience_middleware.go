// file: internal/server/audience_middleware.go
// guid: c1ac487f-d33f-406d-abc1-df58ea5b6081

package server

import (
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/audience"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/httputil"
	"github.com/falkcorp/audiobook-organizer/internal/server/authbridge"
	servermiddleware "github.com/falkcorp/audiobook-organizer/internal/server/middleware"
	"github.com/gin-gonic/gin"
)

// bookRoutePrefixes are the /api/v1 route patterns whose :id is a book id.
// Every route under them answers 404 for a book the caller's audience may not
// see, exactly as if the book did not exist.
var bookRoutePrefixes = []string{
	"/api/v1/audiobooks/:id",
	"/api/v1/books/:id",
}

// audienceMiddleware puts the caller's audience (internal/audience) on the
// request context for the web API, and hides single-book routes from callers
// who may not see that book.
//
// The audience is resolved lazily: a request that never lists books and never
// names one pays for no permission check or preference read. It is the rule
// the Audiobookshelf surface applies: the owner (users.manage) sees every
// book; anyone else sees no book hidden from others, and explicit books only
// once the owner allowed them (audience.SeesExplicit). Runs after
// authMiddleware, so the caller is bound.
func (s *Server) audienceMiddleware() gin.HandlerFunc {
	ops := s.Ops()
	prefs := absAudiencePrefs(ops)
	books, _ := database.AsCapability[bookByIDReader](ops)
	counter, _ := database.AsCapability[servermiddleware.UserCounter](ops)
	return newAudienceMiddleware(func(c *gin.Context) audience.Audience {
		if s.holdsUsersManage(c, counter) {
			return audience.Everything
		}
		u, ok := servermiddleware.CurrentUser(c)
		if !ok || u == nil {
			return audience.Clean
		}
		on, err := audience.SeesExplicit(prefs, u.ID)
		if err != nil {
			return audience.Clean
		}
		return audience.For(false, on).WithShares(ops, u.ID)
	}, books)
}

// holdsUsersManage is s.perm(users.manage)'s own decision, so the owner is
// exactly whoever that gate admits: under core identity the bridge (auth off
// included); with authentication off, everyone; otherwise the caller's
// permissions, with HEAD's first-run bypass (no user exists yet).
func (s *Server) holdsUsersManage(c *gin.Context, counter servermiddleware.UserCounter) bool {
	if s.identity != nil {
		held, _ := authbridge.HeldOrAuthOff(c.Request.Context(), string(auth.PermUsersManage))
		return held
	}
	if !config.AppConfig.EnableAuth {
		return true
	}
	return servermiddleware.HoldsPermission(counter, c, auth.PermUsersManage)
}

// newAudienceMiddleware is audienceMiddleware with its two dependencies
// injected: resolve places the caller, books loads a book by id (nil refuses
// every single-book route to anyone but the owner).
func newAudienceMiddleware(resolve func(*gin.Context) audience.Audience, books bookByIDReader) gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx := audience.WithResolver(c.Request.Context(), func() audience.Audience {
			return resolve(c)
		})
		c.Request = c.Request.WithContext(ctx)
		if id := c.Param("id"); id != "" && isBookRoute(c.FullPath()) {
			if a := audience.FromContext(ctx); a != audience.Everything {
				if books == nil {
					httputil.RespondWithNotFound(c, "audiobook", id)
					c.Abort()
					return
				}
				// A lookup error or a missing book is left to the handler,
				// which answers it as it always has; only a book that exists
				// and is out of the caller's view is refused here.
				if b, err := books.GetBookByID(id); err == nil && b != nil && !a.Allows(b) {
					httputil.RespondWithNotFound(c, "audiobook", id)
					c.Abort()
					return
				}
			}
		}
		c.Next()
	}
}

type bookByIDReader interface {
	GetBookByID(id string) (*database.Book, error)
}

func isBookRoute(fullPath string) bool {
	for _, p := range bookRoutePrefixes {
		if fullPath == p || strings.HasPrefix(fullPath, p+"/") {
			return true
		}
	}
	return false
}
