// file: internal/scanner/ai_failure.go
// guid: 8f2c05d1-47ab-4e93-b60f-1d9a7e3c5482

package scanner

import (
	"context"
	"errors"

	"github.com/falkcorp/audiobook-organizer/internal/books/aitypes"
	"github.com/falkcorp/mediacore/integrations"
	coreai "github.com/falkcorp/mediacore/integrations/ai"
)

// isPermanentAIFailure reports whether an AI backend error will still be true
// on the next call.
//
// The distinction matters because the retry policy above it assumes failures
// are transient. On 2026-08-16 an exhausted OpenAI balance made all 77 batches
// of a library scan fail identically; each burned 3 attempts with backoff, the
// phase reported no progress throughout, and the watchdog cancelled the scan at
// five minutes -- throwing away a completed 3,917-file walk over a condition
// that was fully knowable from the first response.
//
// Since the F7-09 flip every call goes through core's AI router, which has
// already failed over across every capable endpoint by the time an error
// reaches here, and whose providers classify each failure
// (integrations.Class) from the provider's own status and error vocabulary.
// So the classification is read, never re-derived from text:
//
//   - ErrNoCapableEndpoint: no endpoint can serve the capability (none
//     configured, every one benched or refused). The next batch meets the same
//     table.
//   - ClassAuth / ClassQuota: credentials rejected, or the credit/day allowance
//     spent -- permanent until a human acts or the window rolls over.
//   - ClassUnsupported / ClassInvalid: the endpoint cannot serve this request
//     shape at all.
//
// Everything else (transient, rate-limited, canceled, bad output) is not: it
// counts toward the phase's ordinary failure threshold. A reply that could not
// be decoded (*aitypes.ReplyParseError, ClassBadOutput) is never permanent by
// itself; its text quotes the model and was the reason the retired marker-text
// fallback had to skip it. A permanent class anywhere in an errors.Join tree
// still wins, since ClassOf reads the first *integrations.Error in the chain
// and errors.Is walks every branch.
func isPermanentAIFailure(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, coreai.ErrNoCapableEndpoint) {
		return true
	}
	return anyBranch(err, func(e error) bool {
		if _, reply := errors.AsType[*aitypes.ReplyParseError](e); reply {
			return false
		}
		switch integrations.ClassOf(context.Background(), e) {
		case integrations.ClassAuth, integrations.ClassQuota, integrations.ClassUnsupported, integrations.ClassInvalid:
			return true
		}
		return false
	})
}

// anyBranch reports whether pred holds for err or, for a multi-error
// (errors.Join, several %w), for any branch of it.
func anyBranch(err error, pred func(error) bool) bool {
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		for _, b := range j.Unwrap() {
			if b != nil && anyBranch(b, pred) {
				return true
			}
		}
		return false
	}
	if pred(err) {
		return true
	}
	if inner := errors.Unwrap(err); inner != nil {
		return anyBranch(inner, pred)
	}
	return false
}
