// file: internal/server/handlers/metadata/provider_throttles.go
// guid: 9631cf4b-f3a1-4989-ba56-688854cbe69e

package metadatahandler

import (
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/httputil"
	metadatapkg "github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/gin-gonic/gin"
)

// providerThrottleView is one hold as the UI sees it.
//
// SecondsRemaining is served alongside Until because the UI polls on a slow
// cadence (the user asked for something like every four hours) and a countdown
// it can render without doing clock arithmetic against a server timestamp is
// less to get wrong -- a client whose clock is off would otherwise show a hold
// as expired while the server is still enforcing it.
type providerThrottleView struct {
	ProviderID       string `json:"provider_id"`
	Reason           string `json:"reason"`
	Detail           string `json:"detail,omitempty"`
	Until            string `json:"until"`
	SetAt            string `json:"set_at"`
	SecondsRemaining int64  `json:"seconds_remaining"`
}

func toThrottleView(t metadatapkg.ProviderHold, now time.Time) providerThrottleView {
	return providerThrottleView{
		ProviderID:       t.ProviderID,
		Reason:           t.Reason,
		Detail:           metadatapkg.RedactProviderDetail(t.Detail),
		Until:            t.Until.UTC().Format(time.RFC3339),
		SetAt:            t.SetAt.UTC().Format(time.RFC3339),
		SecondsRemaining: int64(t.Remaining(now).Seconds()),
	}
}

// listProviderThrottlesImpl handles GET /api/v1/metadata/providers/throttles:
// the active gate holds of the metadata instances (core providerhttp
// HoldFor), in HEAD's shape. A hold is released with
// DELETE /api/core/v1/integrations/metadata/instances/{id}/hold.
func (h *Handler) listProviderThrottlesImpl(c *gin.Context) {
	now := time.Now()
	active := metadatapkg.Installed().Holds()
	views := make([]providerThrottleView, 0, len(active))
	for _, t := range active {
		views = append(views, toThrottleView(t, now))
	}
	httputil.RespondWithOK(c, gin.H{
		"throttles": views,
		"count":     len(views),
	})
}
