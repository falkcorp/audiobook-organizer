// file: internal/server/wire_oauth.go
// guid: 5c2e8b04-7a19-4d63-8f05-3b6a0c9e2d47

package server

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/falkcorp/audiobook-organizer/internal/cfaccess"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/legacyoauth"
	servermiddleware "github.com/falkcorp/audiobook-organizer/internal/server/middleware"
)

// cfAccessVerifierOverride, when set, replaces Cloudflare's JWT verifier in
// the Access middleware. Set only by tests in this package (before
// NewServer), so the real router can be driven with Access identities
// without Cloudflare's keys; production never assigns it.
var cfAccessVerifierOverride cfaccess.CFAssertionVerifier

// buildAccessWiring constructs the gin chain's Cloudflare Access middleware and
// the web UI's service-token browser recovery (cfaccess.CFServiceTokenRecovery)
// over one verifier, or (nil, nil) when Access is not configured. The recovery
// belongs on the SPA page routes, not the API. A verifier that fails to
// initialize is logged and skipped rather than aborting startup.
//
// Social sign-in is not here: core owns it (core/auth/oidc) and serves the
// provider start and callback paths itself.
func (s *Server) buildAccessWiring() (gin.HandlerFunc, func(http.Handler) http.Handler) {
	cfgSnap := config.Snapshot()
	cfg := legacyoauth.New(legacyoauth.Config{
		AllowedEmails:      legacyoauth.ParseAllowedEmails(cfgSnap.OAuthAllowedEmails),
		DefaultRole:        cfgSnap.OAuthDefaultRole,
		CFAccessTeamDomain: cfgSnap.CFAccessTeamDomain,
		CFAccessAUD:        cfgSnap.CFAccessAUD,
		ExtraAllowed:       inviteGrantAllowed(s.storeForWiring()),
		OnEmailDisplaced:   s.recordEmailDisplaced,
	})

	// Cloudflare Access middleware. NewCFAccessVerifier uses a lazy remote keyset that
	// refreshes in the BACKGROUND, so it must get a long-lived context.
	var cfMW gin.HandlerFunc
	var cfRecoveryMW func(http.Handler) http.Handler
	if cfAccessVerifierOverride != nil {
		cfMW = s.accessMiddleware(cfAccessVerifierOverride, cfg)
		cfRecoveryMW = newCFRecoveryMiddleware(cfAccessVerifierOverride)
	} else if cfg.CFAccessTeamDomain != "" && cfg.CFAccessAUD != "" {
		if v, verr := cfaccess.NewCFAccessVerifier(context.Background(), cfg.CFAccessTeamDomain, cfg.CFAccessAUD); verr == nil {
			cfMW = s.accessMiddleware(v, cfg)
			cfRecoveryMW = newCFRecoveryMiddleware(v)
			slog.Info("oauth: Cloudflare Access identity passthrough enabled", "team", cfg.CFAccessTeamDomain)
		} else {
			slog.Error("oauth: Cloudflare Access verifier init failed — passthrough disabled", "err", verr)
		}
	}

	return cfMW, cfRecoveryMW
}

// accessMiddleware is the gin chain's Cloudflare Access stage over v (cfMW).
// Without core identity it is HEAD's binder: a verified, allow-listed identity
// is resolved to a books user (linked or created) and bound for RequireAuth.
// Under core identity it is the verification alone
// (cfaccess.CloudflareAccessVerifyOnly): core's Access extension authenticates
// the request at stage 12 and the bridge (requireAuth) reads only the principal
// it bound, and the families HEAD's resolver reads and writes are retired, so
// the binder could only attempt a refused write. The verified marker, which
// core does not set and trustedClientIP reads, is still set. Neither form
// refuses a request; the auth stage after it does.
func (s *Server) accessMiddleware(v cfaccess.CFAssertionVerifier, cfg *legacyoauth.Config) gin.HandlerFunc {
	if s.identity != nil {
		return cfaccess.CloudflareAccessVerifyOnly(v, servermiddleware.KeyPresented)
	}
	return cfaccess.CloudflareAccessAuth(
		cfaccess.NewCFAccessAuthenticatorWithVerifier(v, cfg, s.storeForWiring(), servermiddleware.CFAccessHooks(s.storeForWiring())))
}
