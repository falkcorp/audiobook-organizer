// file: internal/server/toplevel_auth_chain.go
// version: 2.0.0
// guid: 7a1c4f28-95d6-4b03-8e2f-c61d0a8b3947
// last-edited: 2026-08-01

package server

import "github.com/gin-gonic/gin"

// buildTopLevelAuthChain composes the gin handler chain for an authenticated
// route registered directly on the router rather than inside the /api/v1 group.
//
// Used by /api/events, which must sit ahead of the /api/* redirect middleware.
// (/metrics used it too until F8-04a moved it to the kernel's mount; the second
// of F8-04a and F6-03 to land deletes this file.) It inherits none of the
// /api/v1 group's middleware and has to assemble an equivalent chain by hand.
// The ordering mirrors /api/v1 exactly:
//
//	cfMW (fail-open Access stage)  →  authGuard (RequireAuth)  →  handler
//
// cfMW is optional and is nil whenever Cloudflare Access is not configured
// (CF_ACCESS_TEAM_DOMAIN / CF_ACCESS_AUD unset), so it is appended only when
// present — a nil gin.HandlerFunc in the chain would panic on dispatch.
//
// Why cfMW has to be here at all: under Cloudflare Access SSO the browser holds
// no application session cookie. Identity arrives solely as a verified
// Cf-Access-Jwt-Assertion header. Without core identity cfMW is the only stage
// that reads it and binds the resolved user; without cfMW the authGuard sees an
// anonymous request and 401s, so EventSource enters a permanent reconnect loop
// and the UI shows "Connection lost" even though every /api/v1 request
// succeeds. Under core identity core's Access extension authenticates the
// header at stage 12 and the authGuard reads that principal; cfMW only verifies
// the assertion and sets the marker trustedClientIP reads
// (cfaccess.CloudflareAccessVerifyOnly) and binds no one.
func buildTopLevelAuthChain(cfMW, authGuard, handler gin.HandlerFunc) []gin.HandlerFunc {
	chain := make([]gin.HandlerFunc, 0, 3)
	if cfMW != nil {
		chain = append(chain, cfMW)
	}
	return append(chain, authGuard, handler)
}
