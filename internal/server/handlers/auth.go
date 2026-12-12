// file: internal/server/handlers/auth.go
// version: 3.3.4
// guid: c3d4e5f6-a7b8-9012-cdef-012345678901
// last-edited: 2026-12-12

package handlers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/httputil"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/server/absauth"
	"github.com/falkcorp/audiobook-organizer/internal/server/legacyauth"
	servermiddleware "github.com/falkcorp/audiobook-organizer/internal/server/middleware"
	coreauth "github.com/falkcorp/mediacore/auth"
	"github.com/gin-gonic/gin"
)

// AuthUserResponse is the JSON shape returned after login and token refresh.
type AuthUserResponse struct {
	ID        string    `json:"id"`
	Username  string    `json:"username"`
	Email     string    `json:"email"`
	Roles     []string  `json:"roles"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"created_at"`
	// Permissions is the caller's effective permission set, sorted, so the web UI
	// can hide controls the server would refuse. Only Login and Me fill it: the
	// same struct describes OTHER users in the admin user routes, where a
	// "permissions" key would read as that person's set, so it is omitted there
	// (and omitted for an empty set, which a client reads as none: it defaults an
	// absent field to []). Advisory for the UI only; every route still enforces
	// its own permission.
	Permissions []string `json:"permissions,omitempty"`
}

// AuthUserReader looks up users and counts them for the first-run check.
type AuthUserReader interface {
	GetUserByID(id string) (*database.User, error)
	GetUserByUsername(username string) (*database.User, error)
	CountUsers() (int, error)
}

// AuthUserWriter creates and updates users. UpdateUser writes ordinary fields
// (the profile email); the password changes only through the
// database.UserCredentialWriter capability (AuthHandler.creds), which bumps the
// credential epoch on the fresh row.
type AuthUserWriter interface {
	CreateUser(username, email, passwordHashAlgo, passwordHash string, roles []string, status string) (*database.User, error)
	UpdateUser(user *database.User) error
}

// AuthRoleReader resolves a role by id. Login needs it to report the user's
// effective permissions before any middleware has bound them to a request.
type AuthRoleReader interface {
	GetRoleByID(id string) (*database.Role, error)
}

// AuthSessionStore issues, reads, lists and revokes sessions.
type AuthSessionStore interface {
	CreateSession(userID, ip, userAgent string, ttl time.Duration, credentialEpoch int64) (*database.Session, error)
	CreateSessionWithOrigin(userID, ip, userAgent string, ttl time.Duration, origin string, credentialEpoch int64) (*database.Session, error)
	GetSession(id string) (*database.Session, error)
	ListUserSessions(userID string) ([]database.Session, error)
	RevokeSession(id string) error
}

// AuthStore is the narrow database interface AuthHandler requires.
// Only the methods actually called by the handler are listed here.
//
// Split into interfaces on 2026-08-18. This name is retained as their
// composition so no consumer moves. AuthRoleReader was dropped on 2026-10-07
// (ChangePassword's role lookups were replaced by the request's effective
// permissions, auth.Can) and returned on 2026-10-18 for Login alone, which
// answers before the auth middleware has bound any permissions.
type AuthStore interface {
	AuthUserReader
	AuthUserWriter
	AuthRoleReader
	AuthSessionStore
}

const (
	// DefaultSessionTTL is the session lifetime for a normal login.
	DefaultSessionTTL = 24 * time.Hour
	// TempLoginTokenTTL is the lifetime of a single-use temp-login token.
	TempLoginTokenTTL = 15 * time.Minute

	rememberMeSessionTTL = 7 * 24 * time.Hour // unexported; only used within this package
	defaultSessionTTL    = DefaultSessionTTL
)

// AuthHandler handles all /auth routes (login, sessions, password management).
type AuthHandler struct {
	store      AuthStore
	enableAuth bool
	// throttle is the failed-login throttle: per-source hard limit, per-account soft
	// delay. The server shares ONE with the Audiobookshelf-compatible /login
	// (SetThrottle), so a guess through either door counts toward the same
	// account. Its delay function defaults to time.Sleep (SetFailureDelay).
	throttle *coreauth.Throttle
	// absSessions signs a user out of every ABS client when their password
	// changes. nil when the store has no ABS keyspace (no ABS session can exist).
	absSessions ABSSessionRevoker
	// creds is the only path that changes a password (SetUserPassword bumps the
	// credential epoch with it). nil when the store lacks the capability, in
	// which case ChangePassword refuses.
	creds database.UserCredentialWriter
	// rehasher re-stores a legacy bcrypt password as argon2id after it verifies
	// (spec §3.5, as the ABS /login and core's sign-in do), so bcrypt rows drain
	// on their owners' next sign-in. nil when the store lacks the capability:
	// the sign-in still succeeds and the row stays bcrypt.
	rehasher database.UserPasswordRehasher
	// revokeGuestAccess ends invite-granted SSO / Cloudflare access for an
	// email the user gave up in UpdateMe; nil = nothing to revoke.
	revokeGuestAccess GuestAccessRevoker
	// throttleKeyFn names the bucket of the per-IP failure throttle for a
	// request (SetThrottleKeyFunc); nil keys on c.ClientIP().
	throttleKeyFn func(*gin.Context) string
}

// NewAuthHandler constructs an AuthHandler.
// enableAuth should be set from config.AppConfig.EnableAuth at wire time.
func NewAuthHandler(store AuthStore, enableAuth bool) *AuthHandler {
	return &AuthHandler{
		store:       store,
		enableAuth:  enableAuth,
		throttle:    coreauth.NewThrottle(coreauth.ThrottleLimits{}, nil, nil),
		absSessions: ResolveABSSessionRevoker(store),
		creds:       ResolveUserCredentialWriter(store),
		rehasher:    resolveUserPasswordRehasher(store),
	}
}

// resolveUserPasswordRehasher finds database.UserPasswordRehasher through the
// store's decorator chain, or nil.
func resolveUserPasswordRehasher(store any) database.UserPasswordRehasher {
	r, ok := database.AsCapability[database.UserPasswordRehasher](store)
	if !ok {
		return nil
	}
	return r
}

// SetThrottleKeyFunc sets how the per-IP failed-login throttle keys a request.
// The router trusts no proxy headers, so behind the Cloudflare tunnel c.ClientIP()
// is the connector's address, shared by every visitor: three buckets for the
// whole site, and one caller spending one of them locks out everyone behind
// that connector. The server wires a function that returns the visitor's own
// address when that can be believed (see server.loginThrottleKey) and the peer's
// address otherwise. nil, or an empty answer, keeps c.ClientIP(). It decides
// only the throttle bucket; sessions still record c.ClientIP().
func (h *AuthHandler) SetThrottleKeyFunc(fn func(*gin.Context) string) {
	h.throttleKeyFn = fn
}

// throttleKey is the bucket the failed-login throttle charges this request to.
func (h *AuthHandler) throttleKey(c *gin.Context) string {
	if h.throttleKeyFn != nil {
		if k := strings.TrimSpace(h.throttleKeyFn(c)); k != "" {
			return k
		}
	}
	return strings.TrimSpace(c.ClientIP())
}

// SetThrottle replaces the failed-login throttle. The server calls it with the
// one Throttle the Audiobookshelf-compatible login also uses, so both logins
// share their per-account and per-source counters.
func (h *AuthHandler) SetThrottle(t *coreauth.Throttle) {
	if t != nil {
		h.throttle = t
	}
}

// SetFailureDelay replaces the per-account soft-delay function of the throttle.
// The only intended caller is test code in the external handlers_test package;
// inject a no-op (func(time.Duration) {}) to keep the suite fast and
// deterministic.
func (h *AuthHandler) SetFailureDelay(fn func(time.Duration)) {
	h.throttle.SetSleep(fn)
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

// BuildAuthUserResponse is the exported form of buildAuthUserResponse for
// callers in sibling packages (e.g. the server package's accept-invite handler).
// Always use this instead of returning a raw *database.User, which would leak
// the password hash (pen-test finding CRIT-2).
func BuildAuthUserResponse(user *database.User) AuthUserResponse {
	return buildAuthUserResponse(user)
}

func isHTTPSRequest(c *gin.Context) bool {
	if c.Request.TLS != nil {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(c.GetHeader("X-Forwarded-Proto")), "https")
}

// SetSessionCookie writes a session cookie to the response.
func SetSessionCookie(c *gin.Context, token string, expiresAt time.Time) {
	setSessionCookie(c, token, expiresAt)
}

// setSessionCookie writes a session cookie to the response.
func setSessionCookie(c *gin.Context, token string, expiresAt time.Time) {
	if c == nil {
		return
	}
	maxAge := max(int(time.Until(expiresAt).Seconds()), 0)
	http.SetCookie(c.Writer, &http.Cookie{
		Name:     servermiddleware.SessionCookieName,
		Value:    token,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   isHTTPSRequest(c),
		SameSite: http.SameSiteStrictMode,
	})
}

// clearSessionCookie clears the session cookie.
func clearSessionCookie(c *gin.Context) {
	http.SetCookie(c.Writer, &http.Cookie{
		Name:     servermiddleware.SessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   isHTTPSRequest(c),
		SameSite: http.SameSiteStrictMode,
	})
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
	if id, ok := legacyauth.IdentityFrom(c.Request.Context()); ok {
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
func identityHasUsers(ctx context.Context, id *legacyauth.Identity) (bool, error) {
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

// SetupInitialAdmin handles POST /auth/setup.
func (h *AuthHandler) SetupInitialAdmin(c *gin.Context) {
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
		Email    string `json:"email"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}
	req.Username = strings.TrimSpace(req.Username)
	req.Email = strings.TrimSpace(req.Email)
	if req.Username == "" || len(req.Password) < 8 {
		httputil.RespondWithBadRequest(c, "username and password (min 8 chars) are required")
		return
	}
	if req.Email == "" {
		req.Email = req.Username + "@local"
	}
	count, err := h.store.CountUsers()
	if err != nil {
		httputil.RespondWithInternalError(c, "failed to check existing users")
		return
	}
	if count > 0 {
		httputil.RespondWithConflict(c, "initial setup already completed")
		return
	}
	algo, hash, err := absauth.Passwords.Hash(req.Password)
	if err != nil {
		httputil.RespondWithInternalError(c, "failed to hash password")
		return
	}
	created, err := h.store.CreateUser(req.Username, req.Email, algo, hash, []string{"admin"}, "active")
	if err != nil {
		httputil.RespondWithBadRequest(c, "failed to create initial user")
		return
	}
	httputil.RespondWithCreated(c, gin.H{
		"message": "admin user created",
		"user":    buildAuthUserResponse(created),
	})
}

var authLoginLog = logger.New("handlers.auth")

// Login handles POST /auth/login.
func (h *AuthHandler) Login(c *gin.Context) {
	var req struct {
		Username   string `json:"username"`
		Password   string `json:"password"`
		RememberMe bool   `json:"remember_me"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}
	req.Username = strings.TrimSpace(req.Username)
	if req.Username == "" || req.Password == "" {
		httputil.RespondWithBadRequest(c, "username and password are required")
		return
	}
	// Everything below is keyed on the normalised SUBMITTED username, never on the
	// user row, so a name that does not exist behaves exactly like one that does.
	accountKey := coreauth.AccountKey(req.Username)
	absauth.NoteLoginAccount(c, accountKey) // for the login ceilings' same-account refund
	ip := h.throttleKey(c)
	// Per-IP throttle first: a source that has burned through its failure budget
	// is rejected before any credential work, so it can't keep probing (HIGH-3).
	if h.throttle.SourceBlocked(ip) {
		absauth.SetRetryAfter(c)
		httputil.RespondWithError(c, http.StatusTooManyRequests, "too many failed login attempts from this source — try again later", "TOO_MANY_REQUESTS")
		return
	}
	// While the aggregate login ceilings are spent (absauth.MarkLoginSaturated) the
	// login is delayed before any password work, and refused only when the
	// submitted name has already failed SoftThreshold times. The decision uses the
	// counter for the submitted name alone, so the answer does not tell a caller
	// whether the name exists.
	if absauth.LoginSaturated(c) &&
		absauth.RefuseSaturatedLogin(c, h.throttle, accountKey) {
		absauth.SetRetryAfter(c)
		httputil.RespondWithError(c, http.StatusTooManyRequests, "too many failed login attempts — try again later", "TOO_MANY_REQUESTS")
		return
	}
	user, err := h.store.GetUserByUsername(req.Username)
	if err != nil {
		// A store failure is not a credential verdict: nothing is charged to the
		// source or the name, and the caller is told it was our fault. The cause
		// goes to the log, because the response deliberately carries none.
		authLoginLog.Error("login: user lookup failed: %s", logger.SanitizeLogValue(err.Error()))
		httputil.RespondWithInternalError(c, "could not verify credentials")
		return
	}
	if user == nil {
		// Counted against the source AND the submitted name even when the user
		// does not exist, so username guessing can't dodge the throttle and an
		// unknown name slows down exactly like a real one. The same password work
		// is spent first, so the response time does not give the name away either.
		absauth.Passwords.SpendVerification(req.Password)
		h.throttle.Delay(h.throttle.RecordFailure(accountKey, ip))
		httputil.RespondWithUnauthorized(c, "invalid credentials")
		return
	}
	ok, needsRehash := absauth.Passwords.VerifyLogin(user.PasswordHashAlgo, user.PasswordHash, req.Password)
	if !ok {
		// Soft, progressive per-account slowdown — never a hard lock, so the
		// real user with the correct password is never denied (HIGH-3). An account
		// with no password credential at all spends the same verification work.
		h.throttle.Delay(h.throttle.RecordFailure(accountKey, ip))
		httputil.RespondWithUnauthorized(c, "invalid credentials")
		return
	}
	// A correct password for a disabled account is 403, as on the ABS door: the
	// credential is fine, the authorization is not. It is checked AFTER the
	// verification (so a disabled account costs the same password work as any
	// other and the response time does not reveal its status) and BEFORE the
	// success bookkeeping and the session: a disabled account must not mint a
	// session, hand back this source's failures, or clear its own counter. It is
	// not charged as a credential failure either.
	if !auth.UserIsActive(user) {
		httputil.RespondWithForbidden(c, "account is not active")
		return
	}
	// A success clears this account's counter and takes back only this source's
	// own failures against this account (capped), never its failures against
	// other accounts.
	h.throttle.Clear(accountKey, ip)
	// spec §3.5: a verified legacy bcrypt password is re-stored as argon2id.
	// Best effort, after the status check so a disabled account's row is left
	// alone: a store hiccup here must never deny a correct password.
	if needsRehash {
		h.rehashPassword(user, req.Password)
	}
	ttl := defaultSessionTTL
	if req.RememberMe {
		ttl = rememberMeSessionTTL
	}
	// The user's own password sign-in: the one session origin (with OAuth)
	// that counts as an interactive login (auth.MethodSession).
	session, err := h.store.CreateSessionWithOrigin(
		user.ID,
		strings.TrimSpace(c.ClientIP()),
		strings.TrimSpace(c.Request.UserAgent()),
		ttl,
		database.SessionOriginPassword,
		// The epoch of the record the password was just verified against, not a
		// fresh read: a password change landing between the check above and this
		// write leaves the session with the old stamp, refused on first use.
		user.CredentialEpoch,
	)
	if err != nil {
		httputil.RespondWithInternalError(c, "failed to create session")
		return
	}
	setSessionCookie(c, session.ID, session.ExpiresAt)
	// The session token lives only in the HttpOnly cookie set above. Do NOT
	// return session.ID in the JSON body — that would expose the bearer token
	// to page JavaScript and defeat the HttpOnly protection against XSS theft.
	// Expose non-authenticating metadata only (expiry) for UI display.
	// Login answers before the auth middleware binds permissions, so they are
	// computed from the user's roles with the middleware's own union
	// (EffectivePermissionsFor). A password sign-in is never key-scoped, so this
	// is exactly the set a request on the new session will carry.
	resp := buildAuthUserResponse(user)
	resp.Permissions = permissionStrings(servermiddleware.EffectivePermissionsFor(h.store, user))
	httputil.RespondWithOK(c, gin.H{
		"user":       resp,
		"expires_at": session.ExpiresAt,
	})
}

// rehashPassword re-stores a verified password as argon2id. The write is
// conditional on the stored hash still being the one just verified
// (RehashUserPassword) and touches only the hash fields of the fresh row, so a
// concurrent password change or deactivation is never overwritten. Failures
// are logged, never returned: the sign-in has already succeeded.
func (h *AuthHandler) rehashPassword(user *database.User, plain string) {
	if h.rehasher == nil {
		return
	}
	algo, hash, err := absauth.Passwords.Hash(plain)
	if err != nil {
		authLoginLog.Warn("login: rehash of user %s failed: %s", logger.SanitizeLogValue(user.ID), logger.SanitizeLogValue(err.Error()))
		return
	}
	if _, err := h.rehasher.RehashUserPassword(user.ID, user.PasswordHash, algo, hash); err != nil {
		authLoginLog.Warn("login: rehash of user %s not stored: %s", logger.SanitizeLogValue(user.ID), logger.SanitizeLogValue(err.Error()))
	}
}

// Me handles GET /auth/me.
func (h *AuthHandler) Me(c *gin.Context) {
	user, ok := servermiddleware.CurrentUser(c)
	if !ok {
		legacyauth.RespondNoUser(c, "not authenticated")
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

// UpdateMe handles PATCH /auth/me.
func (h *AuthHandler) UpdateMe(c *gin.Context) {
	user, ok := servermiddleware.CurrentUser(c)
	if !ok {
		legacyauth.RespondNoUser(c, "not authenticated")
		return
	}
	var req struct {
		Email string `json:"email"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}
	email := strings.TrimSpace(req.Email)
	if email == "" {
		httputil.RespondWithBadRequest(c, "email is required")
		return
	}
	oldEmail := user.Email
	user.Email = email
	if err := h.store.UpdateUser(user); err != nil {
		if errors.Is(err, database.ErrUserProtectedField) {
			// The copy was read before a password or status change landed.
			httputil.RespondWithConflict(c, "the account changed while the profile was being saved; reload and try again")
			return
		}
		if errors.Is(err, database.ErrUserNotFound) {
			// Defensive: nothing deletes users today, but the store reports a
			// missing row as ErrUserNotFound, and that is a 404, not a 500.
			httputil.RespondWithNotFound(c, "user", user.ID)
			return
		}
		httputil.RespondWithInternalError(c, "failed to update profile")
		return
	}
	// The old address no longer belongs to this account, so neither does any
	// SSO or Cloudflare access an accepted invite granted to it.
	if h.revokeGuestAccess != nil && oldEmail != "" && !coreauth.SameEmail(oldEmail, email) {
		h.revokeGuestAccess(user.ID, oldEmail, "email changed")
	}
	httputil.RespondWithOK(c, gin.H{"user": buildAuthUserResponse(user)})
}

// Logout handles POST /auth/logout.
func (h *AuthHandler) Logout(c *gin.Context) {
	session, ok := servermiddleware.CurrentSession(c)
	if ok && session != nil {
		_ = h.store.RevokeSession(session.ID)
	}
	clearSessionCookie(c)
	httputil.RespondWithOK(c, gin.H{"message": "logged out"})
}

// sessionHandle is the revoke handle the sessions list shows instead of the
// session ID, which is the bearer token (05-authn §11.1 item 1): the first 16
// hex characters of SHA-256(id). Derived, never stored, never equal to the token.
func sessionHandle(id string) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:])[:16]
}

// ListMySessions handles GET /auth/sessions. It lists the caller's sessions as
// views that carry a revoke handle and never the session ID (the bearer token).
func (h *AuthHandler) ListMySessions(c *gin.Context) {
	user, ok := servermiddleware.CurrentUser(c)
	if !ok {
		legacyauth.RespondNoUser(c, "not authenticated")
		return
	}
	currentSession, _ := servermiddleware.CurrentSession(c)
	sessions, err := h.store.ListUserSessions(user.ID)
	if err != nil {
		httputil.RespondWithInternalError(c, "failed to list sessions")
		return
	}
	type sessionView struct {
		Handle    string    `json:"handle"`
		UserID    string    `json:"user_id"`
		CreatedAt time.Time `json:"created_at"`
		ExpiresAt time.Time `json:"expires_at"`
		IP        string    `json:"ip"`
		UserAgent string    `json:"user_agent"`
		Revoked   bool      `json:"revoked"`
		Origin    string    `json:"origin,omitempty"`
		Current   bool      `json:"current"`
	}
	response := make([]sessionView, 0, len(sessions))
	for _, s := range sessions {
		response = append(response, sessionView{
			Handle:    sessionHandle(s.ID),
			UserID:    s.UserID,
			CreatedAt: s.CreatedAt,
			ExpiresAt: s.ExpiresAt,
			IP:        s.IP,
			UserAgent: s.UserAgent,
			Revoked:   s.Revoked,
			Origin:    s.Origin,
			Current:   currentSession != nil && s.ID == currentSession.ID,
		})
	}
	httputil.RespondWithOK(c, gin.H{"sessions": response})
}

// RevokeMySession handles DELETE /auth/sessions/:id, where :id is the handle
// the sessions list returned (never the session ID). Only the caller's own
// sessions are searched, so another user's session cannot be addressed.
func (h *AuthHandler) RevokeMySession(c *gin.Context) {
	user, ok := servermiddleware.CurrentUser(c)
	if !ok {
		legacyauth.RespondNoUser(c, "not authenticated")
		return
	}
	currentSession, _ := servermiddleware.CurrentSession(c)
	handle := strings.TrimSpace(c.Param("id"))
	if handle == "" {
		httputil.RespondWithBadRequest(c, "session handle required")
		return
	}
	sessions, err := h.store.ListUserSessions(user.ID)
	if err != nil {
		httputil.RespondWithInternalError(c, "failed to list sessions")
		return
	}
	var target *database.Session
	for i := range sessions {
		if sessionHandle(sessions[i].ID) == handle {
			target = &sessions[i]
			break
		}
	}
	if target == nil {
		httputil.RespondWithNotFound(c, "session", handle)
		return
	}
	if err := h.store.RevokeSession(target.ID); err != nil {
		httputil.RespondWithInternalError(c, "failed to revoke session")
		return
	}
	if currentSession != nil && currentSession.ID == target.ID {
		clearSessionCookie(c)
	}
	httputil.RespondWithNoContent(c)
}

// ChangePassword handles PUT /auth/me/password.
func (h *AuthHandler) ChangePassword(c *gin.Context) {
	caller, _ := servermiddleware.CurrentUser(c)
	if caller == nil {
		legacyauth.RespondNoUser(c, "not authenticated")
		return
	}
	// API keys are refused at the route (server.credRoute), the one place
	// every credential-changing route is guarded and recorded.
	var req struct {
		UserID          string `json:"user_id"`
		CurrentPassword string `json:"current_password"`
		NewPassword     string `json:"new_password"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}
	if len(req.NewPassword) < 8 {
		httputil.RespondWithBadRequest(c, "new password must be at least 8 characters")
		return
	}
	targetID := caller.ID
	isAdminReset := false
	if req.UserID != "" && req.UserID != caller.ID {
		// The request's effective permissions (the auth middleware's union of
		// the caller's roles), not a fresh walk of the user's roles: the walk
		// ignored everything about how the request was authenticated.
		//
		// Under core identity (F4-08 B7) the atom's table entry is judged
		// through the principal stage 12 bound instead.
		held, bridged := legacyauth.Held(c.Request.Context(), string(auth.PermUsersManage))
		if !bridged {
			held = auth.Can(c.Request.Context(), auth.PermUsersManage)
		}
		if !held {
			httputil.RespondWithForbidden(c, "only admins can reset another user's password")
			return
		}
		targetID = req.UserID
		isAdminReset = true
	}
	target, err := h.store.GetUserByID(targetID)
	if err != nil || target == nil {
		httputil.RespondWithNotFound(c, "user", targetID)
		return
	}
	if !isAdminReset {
		if req.CurrentPassword == "" {
			httputil.RespondWithBadRequest(c, "current_password is required")
			return
		}
		if ok, _ := absauth.Passwords.Verify(target.PasswordHashAlgo, target.PasswordHash, req.CurrentPassword); !ok {
			httputil.RespondWithUnauthorized(c, "current password is incorrect")
			return
		}
	}
	newAlgo, newHash, err := absauth.Passwords.Hash(req.NewPassword)
	if err != nil {
		httputil.RespondWithInternalError(c, "failed to hash password")
		return
	}
	// SetUserPassword writes the new hash and bumps CredentialEpoch on the FRESH
	// row in one write. Every ABS session stamped with an earlier epoch is
	// refused from that instant, including one minted with the old password
	// between our read of target and this write; a revoke issued before the
	// write could not reach that one. A self-service change passes the hash it
	// verified the current password against, so it lands only if that is still
	// the password (ErrUserStale otherwise); an admin reset verifies nothing and
	// passes "".
	if h.creds == nil {
		httputil.RespondWithInternalError(c, "password changes are not supported by this store")
		return
	}
	// Web sessions die the same way: each is stamped with the epoch it was
	// signed in under and the auth middleware refuses a mismatch. On a
	// self-service change the caller's own session is passed as keepSessionID, so
	// the store re-stamps it with the new epoch in the same batch as the password
	// and the person who just changed their password stays signed in (every
	// other web and ABS session of the account dies). An admin reset keeps
	// nothing: the admin's session is another user's.
	expected, keepSessionID := "", ""
	if !isAdminReset {
		expected = target.PasswordHash
		if sess, ok := servermiddleware.CurrentSession(c); ok && sess != nil {
			keepSessionID = sess.ID
		}
	}
	updated, err := h.creds.SetUserPassword(target.ID, expected, newAlgo, newHash, keepSessionID)
	if err != nil {
		switch {
		case errors.Is(err, database.ErrUserStale):
			httputil.RespondWithConflict(c, "the password changed while this request was in flight; nothing was changed, try again")
		case errors.Is(err, database.ErrUserNotFound):
			httputil.RespondWithNotFound(c, "user", target.ID)
		default:
			httputil.RespondWithInternalError(c, "failed to update password")
		}
		return
	}
	reason := "password-changed"
	if isAdminReset {
		reason = "admin-password-reset"
	}
	RevokeAllABSSessions(h.absSessions, target.ID, reason)
	RevokeStaleWebSessions(h.store, target.ID, updated.CredentialEpoch, reason)
	httputil.RespondWithNoContent(c)
}
