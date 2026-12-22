// file: internal/server/handlers/audience_request_test.go
// guid: 2f2de4f0-6550-4762-a161-9c7217e2459e

package handlers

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

// AsOwner is asOwner for this package's external tests.
func AsOwner(req *http.Request) *http.Request { return asOwner(req) }
