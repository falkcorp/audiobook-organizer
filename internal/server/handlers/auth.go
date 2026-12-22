// file: internal/server/handlers/auth.go
// guid: c3d4e5f6-a7b8-9012-cdef-012345678901

package handlers

import (
	"context"
	"errors"
	"sort"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/httputil"
	"github.com/falkcorp/audiobook-organizer/internal/server/authbridge"
	servermiddleware "github.com/falkcorp/audiobook-organizer/internal/server/middleware"
	coreauth "github.com/falkcorp/mediacore/auth"
	"github.com/gin-gonic/gin"
)

// AuthUserResponse is the JSON shape of an account in the auth and user routes.
type AuthUserResponse struct {
	ID        string    `json:"id"`
	Username  string    `json:"username"`
	Email     string    `json:"email"`
	Roles     []string  `json:"roles"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"created_at"`
	// Permissions is the caller's effective permission set, sorted, so the web UI
	// can hide controls the server would refuse. Only Me fills it: the
	// same struct describes OTHER users in the admin user routes, where a
	// "permissions" key would read as that person's set, so it is omitted there
	// (and omitted for an empty set, which a client reads as none: it defaults an
	// absent field to []). Advisory for the UI only; every route still enforces
	// its own permission.
	Permissions []string `json:"permissions,omitempty"`
}

// AuthStore is the one read of books' store AuthHandler makes: the first-run
// check of a server built without core identity.
type AuthStore interface {
	CountUsers() (int, error)
}

// AuthHandler handles the /auth routes books still serves: the status probe
// and the signed-in user. Sign-in, sessions and passwords are core's.
type AuthHandler struct {
	store      AuthStore
	enableAuth bool
}

// NewAuthHandler constructs an AuthHandler.
// enableAuth should be set from config.AppConfig.EnableAuth at wire time.
func NewAuthHandler(store AuthStore, enableAuth bool) *AuthHandler {
	return &AuthHandler{store: store, enableAuth: enableAuth}
}

// buildAuthUserResponse converts a database User to the API response shape.
// It deliberately omits sensitive fields (password_hash, password_hash_algo)
// so they can never leak into a JSON response.
func buildAuthUserResponse(user *database.User) AuthUserResponse {
	return AuthUserResponse{
		ID:        user.ID,
		Username:  user.Username,
		Email:     user.Email,
		Roles:     user.Roles,
		Status:    user.Status,
		CreatedAt: user.CreatedAt,
	}
}

// permissionStrings flattens a permission set into a sorted slice, [] when
// empty.
func permissionStrings(perms []auth.Permission) []string {
	out := make([]string, 0, len(perms))
	for _, p := range perms {
		out = append(out, string(p))
	}
	sort.Strings(out)
	return out
}

// GetStatus handles GET /auth/status.
//
// Under core identity the accounts are core's: after M3 books' store holds no
// user row, so HEAD's CountUsers would answer 0 on every migrated install and
// the route would report a fresh install (has_users false, bootstrap_ready
// true, requires_auth false). There the count is whether core holds an account
// other than _system (identityHasUsers), core's own has_users rule (05-authn
// §4.2 item 1): _system is seeded by every core boot and is never a person, so
// a store holding only _system still needs its first admin. The three formulas
// are HEAD's over that answer.
func (h *AuthHandler) GetStatus(c *gin.Context) {
	var hasUsers bool
	if id, ok := authbridge.IdentityFrom(c.Request.Context()); ok {
		has, err := identityHasUsers(c.Request.Context(), id)
		if err != nil {
			httputil.RespondWithInternalError(c, "failed to read auth status")
			return
		}
		hasUsers = has
	} else {
		count, err := h.store.CountUsers()
		if err != nil {
			httputil.RespondWithInternalError(c, "failed to read auth status")
			return
		}
		hasUsers = count > 0
	}
	h.respondStatus(c, hasUsers)
}

// respondStatus is GET /auth/status's body for whether any account exists.
func (h *AuthHandler) respondStatus(c *gin.Context, hasUsers bool) {
	httputil.RespondWithOK(c, gin.H{
		"has_users":       hasUsers,
		"auth_enabled":    h.enableAuth,
		"requires_auth":   h.enableAuth && hasUsers,
		"bootstrap_ready": h.enableAuth && !hasUsers,
	})
}

// errNoIdentityUsers: the server runs under core identity but was given no
// read of core's accounts (Identity.Users). The routes that need it refuse;
// they never fall back to books' store, which holds no account after M3.
var errNoIdentityUsers = errors.New("this server was given no read of core's accounts")

// identityHasUsers reports whether core holds an account other than _system,
// stopping at the first one. A record core cannot decode counts as an account:
// it is a stored row, which HEAD's CountUsers counted too, and counting it
// keeps the answer on the side that requires sign-in. Any other read error is
// returned.
func identityHasUsers(ctx context.Context, id *authbridge.Identity) (bool, error) {
	if id.Users == nil {
		return false, errNoIdentityUsers
	}
	for u, err := range id.Users.Users(ctx, coreauth.UserFilter{}) {
		switch {
		case errors.Is(err, coreauth.ErrUndecodableRecord):
			return true, nil
		case err != nil:
			return false, err
		case u != nil && u.ID != coreauth.SystemUserID:
			// Keyed on the ID, as core's own rule is: a row in the system
			// status under any other ID is an account.
			return true, nil
		}
	}
	return false, nil
}

// Me handles GET /auth/me.
func (h *AuthHandler) Me(c *gin.Context) {
	user, ok := servermiddleware.CurrentUser(c)
	if !ok {
		authbridge.RespondNoUser(c, "not authenticated")
		return
	}
	// The request's effective permissions, the set auth.Can reads: the role union
	// the middleware bound, already narrowed by an API key's scopes when the
	// request came in on a key. A fresh walk of the roles here would report
	// permissions a scoped key cannot actually use.
	resp := buildAuthUserResponse(user)
	resp.Permissions = permissionStrings(requestPermissions(c))
	httputil.RespondWithOK(c, gin.H{"user": resp})
}

// requestPermissions lists the permissions bound to c's request context.
func requestPermissions(c *gin.Context) []auth.Permission {
	set := auth.PermissionsFromContext(c.Request.Context())
	out := make([]auth.Permission, 0, len(set))
	for p := range set {
		out = append(out, p)
	}
	return out
}
