// file: internal/server/handlers/system/config_owner_proof_test.go
// version: 1.0.0
// guid: 4a7c1e95-b028-4d36-9f5a-e1d8c3b60a27
// last-edited: 2026-11-29

package system_test

import (
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	coreauth "github.com/falkcorp/mediacore/auth"
	coreconfig "github.com/falkcorp/mediacore/config"
	"github.com/falkcorp/mediacore/rbac"

	"github.com/falkcorp/audiobook-organizer/internal/cfaccess"
	"github.com/falkcorp/audiobook-organizer/internal/server/legacyauth"
)

// TestUpdateConfig_OwnerRefusalWordsItWithTheCorePrincipalUnderCoreIdentity: on
// the identity build the owner proof is the core principal's (the Access
// extension's, carrying AssuranceOwner), the one configActor decides
// Actor.Owner with. The refusal's explanation reads the same proof: HEAD's
// request context is never filled there, so reading it would call the owner and
// the Access-verified non-owner alike strangers to Cloudflare Access.
func TestUpdateConfig_OwnerRefusalWordsItWithTheCorePrincipalUnderCoreIdentity(t *testing.T) {
	const owner = "bruce.wayne@wayne.example"
	refusal := &coreconfig.ProtectedError{Path: "owner_email", Need: coreconfig.ProtectOwner}
	for _, c := range []struct {
		name      string
		method    coreauth.Method
		assurance coreauth.Assurance
		want      string
		notWant   string
	}{
		{"the Access-verified owner", cfaccess.CoreMethod, coreauth.AssuranceOwner,
			"the owner's sign-in is required to change owner_email", "unknown identity"},
		{"an Access-verified person who is not the owner", cfaccess.CoreMethod, 0,
			"this request is signed in as an unknown identity", "sign in through Cloudflare Access"},
		{"a password session", coreauth.MethodSession, 0,
			"Owner actions need you to sign in through Cloudflare Access", "unknown identity"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := &stubFacade{owner: owner, err: refusal}
			bind := func(ctx *gin.Context) {
				chk := bridgeChecker{rbac.CoreAdmin}
				p := &coreauth.Principal{Method: c.method, Assurance: c.assurance, Perms: chk}
				rctx := legacyauth.WithIdentity(ctx.Request.Context(), bridgeIdentity(t))
				ctx.Request = ctx.Request.WithContext(coreauth.WithPrincipal(rctx, p))
				ctx.Next()
			}
			code, body := configHandler(t, f, bind)(http.MethodPut, `{"set":{"owner_email":"x@wayne.example"}}`)
			require.Equal(t, http.StatusForbidden, code)
			msg, _ := body["error"].(string)
			assert.Contains(t, msg, c.want)
			assert.NotContains(t, msg, c.notWant)
		})
	}
}
