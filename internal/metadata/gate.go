// file: internal/metadata/gate.go
// guid: 62b5baed-650d-4f7e-a9b6-18edfc767a4a

package metadata

import (
	"context"
	"errors"
	"net/http"

	"github.com/falkcorp/mediacore/integrations"
	cphttp "github.com/falkcorp/mediacore/integrations/providerhttp"
)

// A metadata instance's requests go through core's gate (integrations
// providerhttp, the instance's Env.HTTP): its token bucket, retries, holds,
// circuit breaker and daily quota replace HEAD's providerhttp, dailyquota,
// throttle registry and circuit breaker (F7-09 flip stage 4b). A request the
// gate refuses comes back as an error carrying a providerhttp.Reason; these
// read it.

// IsHeld reports whether err is the gate refusing a request because the
// instance is held (a hold set by an earlier refusal) or its breaker is open:
// nothing was sent, and the instance is down for every caller until the hold
// expires or is released (DELETE /api/core/v1/integrations/metadata/{id}/hold).
func IsHeld(err error) bool {
	r, ok := cphttp.ReasonOf(err)
	return ok && (r == cphttp.ReasonHold || r == cphttp.ReasonBreaker)
}

// IsDailyBudgetRefusal reports whether err is the gate refusing a request
// because the instance's daily quota for the caller's tier is spent, or its
// count could not be read or saved: nothing was sent, so it says nothing about
// the provider.
func IsDailyBudgetRefusal(err error) bool {
	if r, ok := cphttp.ReasonOf(err); ok && r == cphttp.ReasonQuota {
		return true
	}
	return errors.Is(err, cphttp.ErrQuotaSpent) || errors.Is(err, cphttp.ErrBudgetUnavailable)
}

// IsGateRefusal reports whether err is any refusal before sending: a hold, an
// open breaker, a spent quota, or no usable instance (ErrNoProvider).
func IsGateRefusal(err error) bool {
	return IsHeld(err) || IsDailyBudgetRefusal(err) || errors.Is(err, ErrNoProvider)
}

// StatusClass is core's classification (providerhttp.Classify) of a provider's
// non-2xx answer: the body is read before the status, so Google's 403 for a
// spent day is ClassQuota and its 403 for a burst ClassRateLimited.
func StatusClass(se *ProviderStatusError) integrations.Class {
	if se == nil {
		return integrations.ClassUnknown
	}
	return cphttp.Classify(context.Background(), &http.Response{StatusCode: se.Status}, []byte(se.Body), nil)
}
