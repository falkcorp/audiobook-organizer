// file: internal/server/handlers/abs/audience.go
// guid: 82c347fe-43d5-457e-a92e-e6cff7b34ce3

package abs

import (
	"github.com/falkcorp/audiobook-organizer/internal/audience"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/server/authbridge"
	servermiddleware "github.com/falkcorp/audiobook-organizer/internal/server/middleware"
	"github.com/gin-gonic/gin"
)

// audienceKey memoizes the caller's audience on the gin context: one
// permission check and one preference read per request, however many
// list, cache and gate calls the request makes.
const audienceKey = "abs.audience"

var audienceLog = logger.New("abs")

// audienceOf resolves which books the caller may see (internal/audience).
//
// The owner is whoever holds users.manage, judged the way every other in-handler
// check on this surface is (canManageCollections): through the core-identity
// bridge, else the request's effective permissions. Holding it shows every
// book. Anyone else sees no hidden book, and explicit books only once the owner allowed them,
// except the books the owner shared with them (WithShares).
// Any failure to tell resolves to audience.Clean: a request this cannot place
// sees less, never more.
func (h *Handler) audienceOf(c *gin.Context) audience.Audience {
	if c == nil {
		return audience.Clean
	}
	if v, ok := c.Get(audienceKey); ok {
		if a, ok := v.(audience.Audience); ok {
			return a
		}
	}
	a := h.resolveAudience(c)
	c.Set(audienceKey, a)
	return a
}

func (h *Handler) resolveAudience(c *gin.Context) audience.Audience {
	if c.Request == nil {
		return audience.Clean
	}
	ctx := c.Request.Context()
	held, bridged := authbridge.HeldOrAuthOff(ctx, string(auth.PermUsersManage))
	if !bridged {
		held = auth.Can(ctx, auth.PermUsersManage)
	}
	if held {
		return audience.Everything
	}
	u, found := servermiddleware.CurrentUser(c)
	if !found || u == nil {
		return audience.Clean
	}
	return h.audienceOfUser(u.ID)
}

// audienceOfUser is the audience of a user who is not the owner.
func (h *Handler) audienceOfUser(userID string) audience.Audience {
	on, err := audience.SeesExplicit(h.prefs, userID)
	if err != nil {
		audienceLog.Warn("abs: reading the explicit-content preference for user %s failed; serving the clean view: %v", userID, err)
		return audience.Clean
	}
	return audience.For(false, on).WithShares(h.store, userID)
}
