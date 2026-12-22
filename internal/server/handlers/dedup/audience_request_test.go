// file: internal/server/handlers/dedup/audience_request_test.go
// guid: 78798156-5885-4a9d-9d72-a2ac5288483b

package deduphandler_test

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
