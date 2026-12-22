// file: internal/server/handlers/repairs/audience_request_test.go
// guid: 77a53a22-b690-4696-9318-380e5d2289d9

package repairs

import (
	"net/http"

	"github.com/falkcorp/audiobook-organizer/internal/audience"
)

// asAudience is req as the server's audience middleware hands it on for a
// caller of audience a.
func asAudience(req *http.Request, a audience.Audience) *http.Request {
	return req.WithContext(audience.WithResolver(req.Context(), func() audience.Audience { return a }))
}

// asOwner is req made by the library owner.
func asOwner(req *http.Request) *http.Request { return asAudience(req, audience.Everything) }
