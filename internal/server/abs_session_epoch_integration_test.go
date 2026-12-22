// file: internal/server/abs_session_epoch_integration_test.go
// guid: d943df61-c54b-4621-8c73-dd144fc38af8

package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/server/absauth"
	abshandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/abs"
	servermiddleware "github.com/falkcorp/audiobook-organizer/internal/server/middleware"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"
)

// absPhone is one signed-in ABS client against the test server's REAL store,
// resolved through the same AsCapability chain wireABSRoutes uses.
type absPhone struct {
	router   *gin.Engine
	resolver *servermiddleware.ABSIdentityResolver
	access   string
	refresh  string
}

func signInABSPhone(t *testing.T, s *Server, username, password string) *absPhone {
	t.Helper()
	absStore, ok := database.AsCapability[abshandler.Store](s.Ops())
	require.True(t, ok)
	return signInABSPhoneVia(t, s, absStore, username, password)
}

// signInABSPhoneVia is signInABSPhone with the ABS handler's store supplied, so a
// test can interpose on the login's own writes.
func signInABSPhoneVia(t *testing.T, s *Server, absStore abshandler.Store, username, password string) *absPhone {
	t.Helper()
	gin.SetMode(gin.TestMode)
	cfg, err := absauth.Load(absauth.Settings{Enabled: true, JWTSecret: "0123456789abcdef0123456789abcdef", AuthModes: "jwt"})
	require.NoError(t, err)
	idStore, ok := database.AsCapability[servermiddleware.ABSIdentityStore](s.Ops())
	require.True(t, ok)
	resolver := servermiddleware.NewABSIdentityResolver(cfg, nil, nil, idStore)
	h, err := abshandler.New(abshandler.Options{Config: cfg, Store: absStore, Resolver: resolver})
	require.NoError(t, err)
	h.SetSleep(func(time.Duration) {})
	r := gin.New()
	h.Register(r)

	p := &absPhone{router: r, resolver: resolver}
	raw, _ := json.Marshal(map[string]string{"username": username, "password": password})
	req := httptest.NewRequest(http.MethodPost, "/login", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-return-tokens", "true")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var body struct {
		User struct {
			AccessToken  string `json:"accessToken"`
			RefreshToken string `json:"refreshToken"`
		} `json:"user"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	p.access, p.refresh = body.User.AccessToken, body.User.RefreshToken
	require.NotEmpty(t, p.access)
	require.NotEmpty(t, p.refresh)
	return p
}

// bearerWorks reports whether the phone's access token still authenticates.
func (p *absPhone) bearerWorks(t *testing.T) bool {
	t.Helper()
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodGet, "/api/me", nil)
	c.Request.Header.Set("Authorization", "Bearer "+p.access)
	id, e := p.resolver.ResolveBearer(c)
	return e == nil && id != nil
}

// refreshCode is the status of POST /auth/refresh with the phone's refresh token.
func (p *absPhone) refreshCode(t *testing.T) int {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/auth/refresh", nil)
	req.Header.Set("x-refresh-token", p.refresh)
	w := httptest.NewRecorder()
	p.router.ServeHTTP(w, req)
	return w.Code
}

func (p *absPhone) requireSignedOut(t *testing.T, why string) {
	t.Helper()
	require.False(t, p.bearerWorks(t), "%s: the ABS access token must stop working", why)
	require.Equal(t, http.StatusUnauthorized, p.refreshCode(t), "%s: the ABS refresh token must be dead", why)
}

// createPasswordUser stores a LEGACY bcrypt hash on purpose: the first ABS
// sign-in rehashes it to argon2id, which is the state every phone user's
// account is in when they later change their password on the web.
func createPasswordUser(t *testing.T, s *Server, username, password string) *database.User {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
	require.NoError(t, err)
	u, err := s.storeForWiring().CreateUser(username, username+"@example.com", "bcrypt", string(hash), []string{"viewer"}, "active")
	require.NoError(t, err)
	return u
}

// credentialActions are the store ops every account-security change goes through.
// Each bumps the credential epoch in the same write, and none revokes a session.
func credentialActions(s *Server) map[string]func(database.UserCredentialWriter, string) error {
	return map[string]func(database.UserCredentialWriter, string) error{
		"password change": func(w database.UserCredentialWriter, id string) error {
			// Read now: a login may have rehashed the password since it was set.
			u, err := s.storeForWiring().GetUserByID(id)
			if err != nil {
				return err
			}
			_, err = w.SetUserPassword(id, u.PasswordHash, "argon2id", "new-hash", "")
			return err
		},
		"epoch bump": func(w database.UserCredentialWriter, id string) error {
			_, err := w.BumpUserCredentialEpoch(id)
			return err
		},
		"deactivate": func(w database.UserCredentialWriter, id string) error {
			_, err := w.SetUserStatus(id, "inactive")
			return err
		},
	}
}

func credentialWriter(t *testing.T, s *Server) database.UserCredentialWriter {
	t.Helper()
	w, ok := database.AsCapability[database.UserCredentialWriter](s.storeForWiring())
	require.True(t, ok)
	return w
}

// TestCredentialEpochEndsABSSessions: every credential change signs the phones
// out, because the epoch bump that lands with it is what every refresh and bearer
// request checks. With sliding expiry and no absolute cap, a session that survived
// one would be good indefinitely.
func TestCredentialEpochEndsABSSessions(t *testing.T) {
	const pw = "pw-pw-pw-pw-1"
	for name := range credentialActions(nil) {
		t.Run(name, func(t *testing.T) {
			s, cleanup := setupTestServer(t)
			defer cleanup()
			act := credentialActions(s)[name]
			u := createPasswordUser(t, s, "phoneuser", pw)
			phoneA := signInABSPhone(t, s, "phoneuser", pw)
			phoneB := signInABSPhone(t, s, "phoneuser", pw)
			require.True(t, phoneA.bearerWorks(t), "precondition: signed in")

			require.NoError(t, act(credentialWriter(t, s), u.ID))

			phoneA.requireSignedOut(t, name)
			phoneB.requireSignedOut(t, name)
		})
	}
}

// TestReactivationDoesNotReviveABSSessions: unlocking an account must not bring
// back the sessions it had before it was locked.
func TestReactivationDoesNotReviveABSSessions(t *testing.T) {
	s, cleanup := setupTestServer(t)
	defer cleanup()
	const pw = "pw-pw-pw-pw-1"
	u := createPasswordUser(t, s, "phoneuser", pw)
	phone := signInABSPhone(t, s, "phoneuser", pw)
	w := credentialWriter(t, s)
	for _, status := range []string{"inactive", "active"} {
		_, err := w.SetUserStatus(u.ID, status)
		require.NoError(t, err)
	}
	phone.requireSignedOut(t, "after reactivation")
	fresh := signInABSPhone(t, s, "phoneuser", pw)
	require.True(t, fresh.bearerWorks(t), "the reactivated account signs in normally")
}

// racingLoginStore holds an ABS login between verifying the password and writing
// its session, and runs a credential change in that gap: the window a revoke can
// never reach, since the session does not exist yet when the revoke runs.
type racingLoginStore struct {
	abshandler.Store
	during func()
	once   sync.Once
}

func (r *racingLoginStore) CreateABSSession(sess *database.ABSSession) error {
	r.once.Do(r.during)
	return r.Store.CreateABSSession(sess)
}

// TestLoginRacingACredentialChangeIsRefused: a phone that signed in with the old
// password while the password was being changed (or the account reset or
// deactivated) gets a session, but it never works: it carries the old epoch. The
// row is not revoked (the revoke ran before it existed), so the epoch check is
// the only thing refusing it.
func TestLoginRacingACredentialChangeIsRefused(t *testing.T) {
	const pw = "pw-pw-pw-pw-1"
	for name := range credentialActions(nil) {
		t.Run(name, func(t *testing.T) {
			s, cleanup := setupTestServer(t)
			defer cleanup()
			act := credentialActions(s)[name]
			u := createPasswordUser(t, s, "phoneuser", pw)
			absStore, ok := database.AsCapability[abshandler.Store](s.Ops())
			require.True(t, ok)
			racing := &racingLoginStore{Store: absStore, during: func() { require.NoError(t, act(credentialWriter(t, s), u.ID)) }}

			phone := signInABSPhoneVia(t, s, racing, "phoneuser", pw)

			phone.requireSignedOut(t, name+" racing a login")
			lister, ok := database.AsCapability[interface {
				ListABSSessionsForUser(string) ([]database.ABSSession, error)
			}](s.Ops())
			require.True(t, ok)
			sessions, err := lister.ListABSSessionsForUser(u.ID)
			require.NoError(t, err)
			require.Len(t, sessions, 1)
			require.False(t, sessions[0].Revoked, "the revoke ran before this session existed; only the epoch can refuse it")
		})
	}
}
