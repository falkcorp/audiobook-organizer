// file: internal/transcribe/inflight.go
// guid: 55d73cef-7ffe-4cc4-bc48-434789153386

package transcribe

import (
	"context"
	"errors"

	"github.com/falkcorp/audiobook-organizer/internal/config"
)

// ErrSlotWait marks a failure to ACQUIRE a slot, as distinct from a failure of
// the endpoint itself. It is ErrSlotWait (the same value, so
// errors.Is matches either name); see the dispatcher's cooldown handling for
// why the distinction matters.
var ErrSlotWait = errors.New("in-flight slot not acquired")

// The in-flight registry is endpoint_slots.go's, keyed by endpoint ID (it came
// back here from internal/aidispatch when the F7-09 flip deleted that
// package). These wrappers keep transcribe's URL-keyed call sites unchanged
// until transcription moves onto core's AI router.
//
// Endpoint.Concurrency is enforced HERE, at the request. allocateJobs also
// reads it, as the slot count it subtracts the in-flight depth from to find an
// endpoint's FREE slots (and as the queue weight once every slot is taken). A
// per-endpoint limit < 1 means 1, while whisper_max_in_flight < 1 means no
// pool-wide cap.

// whisperTotalGroup names the pool-wide cap whisper_max_in_flight governs.
const whisperTotalGroup = "whisper"

// endpointIDForURL is the URL→ID shim. Every slot and cooldown wrapper goes
// through it, so a URL maps to exactly one endpoint ID.
func endpointIDForURL(url string) string { return "url:" + url }

// acquireInFlight blocks until this endpoint has a free request slot, or ctx is
// done. It returns a release function that is safe to call more than once.
func acquireInFlight(ctx context.Context, url string, limit int) (func(), error) {
	return defaultSlots.Acquire(ctx, endpointIDForURL(url), limit, TotalCap{
		Group: whisperTotalGroup,
		Limit: config.AppConfig.WhisperMaxInFlight,
	})
}

// inFlightDepth reports how many slots are currently held for url. Test and
// telemetry helper; returns 0 for an endpoint that has never been dispatched to.
func inFlightDepth(url string) int {
	return defaultSlots.Depth(endpointIDForURL(url))
}

// inFlightPoolExists reports whether url has ever been given a slot pool.
func inFlightPoolExists(url string) bool {
	return defaultSlots.HasPool(endpointIDForURL(url))
}

// resetInFlightState clears the process-wide slot registry. Tests only.
func resetInFlightState() { defaultSlots.Reset() }
