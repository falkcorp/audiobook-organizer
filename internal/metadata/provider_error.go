// file: internal/metadata/provider_error.go
// guid: fa58b130-5ad4-4cfc-b726-728a75522364

package metadata

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/falkcorp/mediacore/integrations"
)

// ErrASINNotFound is a provider's answer that it has no product for an ASIN:
// an empty product body. A 404 means the same (IsNotFound).
var ErrASINNotFound = errors.New("no product for this ASIN")

// IsNotFound reports whether err is a provider saying it has no such item --
// ErrASINNotFound, or a 404 or 410 whose body is the provider's own JSON. It
// is an answer about the QUERY, not a provider failure: the gate
// sets no hold for it, and a caller must not record it as the provider
// failing. A 404 with an HTML or empty body is NOT one: that is a proxy, an
// edge or a misrouted request answering for a provider that never saw the
// question, and it stays a failure.
func IsNotFound(err error) bool {
	if errors.Is(err, ErrASINNotFound) {
		return true
	}
	var se *ProviderStatusError
	if !errors.As(err, &se) || (se.Status != http.StatusNotFound && se.Status != http.StatusGone) || se.BodyUnreadable {
		return false
	}
	body := strings.TrimSpace(se.Body)
	return strings.HasPrefix(body, "{") || strings.HasPrefix(body, "[")
}

// ErrBadASIN is a provider's refusal of an ASIN it will not look up at all:
// Audnexus answers HTTP 400 {"error":{"code":"BAD_REQUEST","message":"Bad ASIN"}}
// for a value outside the ASIN grammar (asin.go). It is a permanent answer about
// the QUERY, in every region: unlike IsNotFound it must not be retried in other
// regions, and unlike a failure it must not mark the provider failed.
var ErrBadASIN = errors.New("not a valid ASIN")

// IsBadASIN reports whether err is ErrBadASIN, or Audnexus's own refusal of an
// ASIN: a 400 whose JSON body says "Bad ASIN" (code BAD_REQUEST). Any other 400
// -- a proxy's or an edge's HTML page, or the provider's JSON about something
// else (a region or a parameter it rejects) -- says nothing about the ASIN and
// stays a failure: caching it as "this ASIN is permanently bad" would hide a
// request we got wrong behind a 14-day negative row.
func IsBadASIN(err error) bool {
	if errors.Is(err, ErrBadASIN) {
		return true
	}
	var se *ProviderStatusError
	if !errors.As(err, &se) || se.Status != http.StatusBadRequest || se.BodyUnreadable {
		return false
	}
	body := strings.TrimSpace(se.Body)
	if !strings.HasPrefix(body, "{") {
		return false
	}
	return strings.Contains(strings.ToLower(body), `"bad asin"`)
}

// Failure causes, as reported in a run's refresh summary and a result row's
// error_cause. They name WHY a provider call failed in a few stable words, never
// the provider's text, so a summary carries no title, ASIN or URL.
const (
	CauseBadASIN     = "bad_asin"
	CauseTimeout     = "timeout"
	CauseRateLimited = "rate_limited"
	CauseQuota       = "quota"
	CauseHeld        = "provider_held"
	CauseUpstream    = "upstream_5xx"
	CauseClientError = "client_4xx"
	CauseCanceled    = "canceled"
	CauseTransport   = "transport"
	CauseOther       = "other"
)

// limiterDeadlineMessage is what golang.org/x/time/rate's Limiter.Wait says when
// the next token would arrive after the caller's context deadline: a plain
// fmt.Errorf with no sentinel and no wrapped context error, so only its text
// identifies it. TestFailureCause_LimiterDeadlineRefusal builds the error with a
// real limiter, so a library that rewords it fails there, not in production.
const limiterDeadlineMessage = "would exceed context deadline"

// isLimiterDeadlineRefusal reports whether err is the rate limiter declining to
// queue a call that could not get its token before the caller's deadline. The
// call was never sent: the time budget ran out waiting in the queue, which is a
// timeout in the only sense a caller can act on (fewer workers, a longer
// deadline), not an "other". providerhttp and the ASIN lookup's own limiter wait
// both return it, wrapped, so the match is on the text.
func isLimiterDeadlineRefusal(err error) bool {
	return err != nil && strings.Contains(err.Error(), limiterDeadlineMessage)
}

// FailureCause classifies a provider error into one of the Cause* words. A
// spent daily budget is quota; a hold or an open breaker is provider_held (we
// did not ask: an earlier failure, whatever it was, put the provider on hold).
func FailureCause(err error) string {
	switch {
	case err == nil:
		return ""
	case IsBadASIN(err):
		return CauseBadASIN
	case IsDailyBudgetRefusal(err):
		return CauseQuota
	case IsHeld(err):
		return CauseHeld
	case errors.Is(err, context.Canceled):
		return CauseCanceled
	case errors.Is(err, context.DeadlineExceeded), isLimiterDeadlineRefusal(err):
		return CauseTimeout
	}
	if se, ok := errors.AsType[*ProviderStatusError](err); ok {
		switch {
		case se.Status == http.StatusTooManyRequests:
			return CauseRateLimited
		case se.Status >= 500:
			return CauseUpstream
		case se.Status >= 400:
			switch StatusClass(se) {
			case integrations.ClassQuota:
				return CauseQuota
			case integrations.ClassRateLimited:
				return CauseRateLimited
			}
			return CauseClientError
		}
	}
	if ne, ok := errors.AsType[net.Error](err); ok {
		if ne.Timeout() {
			return CauseTimeout
		}
		return CauseTransport
	}
	return CauseOther
}

// providerErrorBodyLimit bounds how much of a failing response we keep. Enough
// to carry a quota message, far short of a full error page.
const providerErrorBodyLimit = 512

// ProviderStatusError is a non-2xx response from a metadata provider, carrying
// enough of the body to tell one refusal from another.
//
// The body is the point. Google Books answers a burst overrun and an exhausted
// DAILY quota with the same 429, and only the body distinguishes them:
//
//	Quota exceeded for quota metric 'Queries' and limit 'Queries per day'
//
// Before this type the providers returned fmt.Errorf("... returned status %d")
// and threw the body away, so nothing downstream could tell a 15-minute
// problem from a 24-hour one. That is why the circuit breaker re-probed an
// exhausted daily quota every 30 seconds for hours.
type ProviderStatusError struct {
	Provider   string
	Status     int
	Body       string
	RetryAfter time.Duration // from Retry-After, 0 when absent

	// BodyUnreadable marks a response whose body could not be read, so a caller
	// can tell "the provider did not mention a quota" from "we never saw what
	// the provider said".
	BodyUnreadable bool
}

func (e *ProviderStatusError) Error() string {
	if e.Body == "" {
		return fmt.Sprintf("%s returned status %d", e.Provider, e.Status)
	}
	return fmt.Sprintf("%s returned status %d: %s", e.Provider, e.Status, e.Body)
}

// StatusError builds a ProviderStatusError from a failing response, reading a
// bounded prefix of the body. Callers must not use resp.Body afterwards.
func StatusError(provider string, resp *http.Response) *ProviderStatusError {
	e := &ProviderStatusError{Provider: provider, Status: resp.StatusCode}
	if resp.Body != nil {
		b, err := io.ReadAll(io.LimitReader(resp.Body, providerErrorBodyLimit))
		// Record a read failure instead of leaving Body empty.
		//
		// The classifier decides a 4-hour hold or a 15-minute one by looking for
		// a quota phrase in this body. Swallowing the read error made "the body
		// said nothing about a quota" indistinguishable from "we never saw the
		// body", so a truncated 429 silently became a 15-minute hold on an
		// exhausted daily quota -- and the run resumed hammering a quarter of an
		// hour later. A classification made on absent evidence must not look
		// like one made on present evidence.
		switch {
		case err != nil:
			e.BodyUnreadable = true
			e.Body = "<body unreadable: " + err.Error() + ">"
		default:
			e.Body = strings.TrimSpace(strings.Join(strings.Fields(string(b)), " "))
		}
	}
	if v := resp.Header.Get("Retry-After"); v != "" {
		if secs, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && secs >= 0 {
			e.RetryAfter = time.Duration(secs) * time.Second
		} else if t, err := http.ParseTime(strings.TrimSpace(v)); err == nil {
			if d := time.Until(t); d > 0 {
				e.RetryAfter = d
			}
		}
	}
	return e
}

// graphQLAuthMarkers are the phrases a GraphQL API uses to refuse on
// credentials, as opposed to a field or schema error.
var graphQLAuthMarkers = []string{
	"unauthorized", "unauthenticated", "invalid token", "invalid api key",
	"forbidden", "permission denied", "not authorized",
}

// GraphQLRefusal turns a GraphQL error message into a ProviderStatusError when
// the message names a refusal the throttle should act on, and returns a plain
// error otherwise.
//
// GraphQL answers 200 for everything, including "your key is wrong" and "you are
// going too fast". Without this, a provider reached over GraphQL can never be
// throttled: the classifier sees a bare fmt.Errorf and declines it. Mapping to a
// synthetic status is what lets one classifier serve both transports.
//
// A schema or field error stays a plain error on purpose -- it is a bug in our
// query, not a refusal, and throttling the provider for it would take a healthy
// source out of the chain until someone noticed.
func GraphQLRefusal(provider, message string) error {
	switch {
	case graphQLNamesLimit(message):
		return &ProviderStatusError{Provider: provider, Status: 429, Body: message}
	case containsAnyFold(message, graphQLAuthMarkers):
		return &ProviderStatusError{Provider: provider, Status: 401, Body: message}
	default:
		return fmt.Errorf("%s GraphQL error: %s", provider, message)
	}
}

// graphQLNamesLimit reports whether a GraphQL error message names a daily
// quota or a burst limit, by core's vocabulary (providerhttp.Classify reads a
// 403 body for it).
func graphQLNamesLimit(message string) bool {
	switch StatusClass(&ProviderStatusError{Status: http.StatusForbidden, Body: message}) {
	case integrations.ClassQuota, integrations.ClassRateLimited:
		return true
	}
	return false
}

// containsAnyFold reports whether s contains any of markers, ignoring case.
func containsAnyFold(s string, markers []string) bool {
	low := strings.ToLower(s)
	for _, m := range markers {
		if strings.Contains(low, m) {
			return true
		}
	}
	return false
}
