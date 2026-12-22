// file: internal/server/wire_access.go
// guid: 5c2e8b04-7a19-4d63-8f05-3b6a0c9e2d47

package server

import (
	"net/http"
)

// accessRecovery is the web UI's service-token browser recovery
// (cfaccess.CFServiceTokenRecovery), over the one Cloudflare Access verifier the
// server was given, or nil when it was given none. It belongs on the page
// routes, not the API. While Access is not configured the verifier is an unbound
// handle, which verifies nothing, so the recovery passes every request through.
//
// Nothing here signs anyone in: core's Access extension (internal/cfaccess)
// authenticates the request before gin sees it.
func (s *Server) accessRecovery() func(http.Handler) http.Handler {
	if s.accessVerifier == nil {
		return nil
	}
	return newCFRecoveryMiddleware(s.accessVerifier)
}
