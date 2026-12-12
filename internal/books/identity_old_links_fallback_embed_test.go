//go:build embed_frontend

// file: internal/books/identity_old_links_fallback_embed_test.go
// guid: 9cf7a250-a1f3-46d4-a83f-3d8e01cda526

package books

import "net/http"

// The page fallback of a build that embeds the SPA (internal/server
// static_embed.go): a navigation path no route matches is answered with the SPA
// document itself, 200 and no Location. TestOldLinkFormsNotServed holds an old
// /invite/<token> link to it.
const (
	oldInviteFallbackStatus   = http.StatusOK
	oldInviteFallbackLocation = ""
)
