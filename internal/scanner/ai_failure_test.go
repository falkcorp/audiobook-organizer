// file: internal/scanner/ai_failure_test.go
// guid: 6b3d81e0-5a29-4c74-9e18-7f2a0c46bd35

package scanner

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/books/aitypes"
	"github.com/falkcorp/mediacore/integrations"
	coreai "github.com/falkcorp/mediacore/integrations/ai"
)

func classErr(c integrations.Class, msg string) error {
	return &integrations.Error{Op: "generate", Class: c, Err: errors.New(msg)}
}

// TestIsPermanentAIFailure reads core's classification, never the text. The
// quota and rate-limit pair is the discriminating control: both are HTTP 429,
// and only the provider's classification tells exhausted credits (stop the
// phase) from a burst limit (back off and retry).
func TestIsPermanentAIFailure(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"no capable endpoint", &coreai.NoCapableEndpointError{Capability: "books.filename_parse"}, true},
		{"quota, wrapped", fmt.Errorf("parse batch: %w", classErr(integrations.ClassQuota, "credit_balance_exhausted")), true},
		{"auth", classErr(integrations.ClassAuth, "invalid_api_key"), true},
		{"unsupported", classErr(integrations.ClassUnsupported, "no json mode"), true},
		{"invalid", classErr(integrations.ClassInvalid, "422"), true},
		{"rate limited", classErr(integrations.ClassRateLimited, "rate_limit_exceeded"), false},
		{"transient", classErr(integrations.ClassTransient, "503"), false},
		{"bad output", coreai.Quality(errors.New("not json")), false},
		{"deadline", context.DeadlineExceeded, false},
		// Provider vocabulary in plain text is no longer read: core's
		// providers classify it, and an unclassified error counts toward
		// the ordinary failure threshold.
		{"unclassified quota text", errors.New(`429 {"type": "insufficient_quota"}`), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isPermanentAIFailure(tc.err); got != tc.want {
				t.Errorf("isPermanentAIFailure() = %v, want %v\nerror: %v", got, tc.want, tc.err)
			}
		})
	}
}

// A reply that could not be decoded is never permanent, and its model-written
// excerpt cannot make it so.
func TestIsPermanentAIFailure_ReplyParseErrorIsNeverPermanent(t *testing.T) {
	reply := &aitypes.ReplyParseError{Err: errors.New("invalid character"), Excerpt: `{"title": "permission_error insufficient_quota"}`}
	for _, err := range []error{reply, fmt.Errorf("batch 3: %w", reply), coreai.Quality(reply)} {
		if isPermanentAIFailure(err) {
			t.Errorf("a reply parse error was treated as permanent: %v", err)
		}
	}
}

// A reply error next to a real permanent failure does not mask it.
func TestIsPermanentAIFailure_ReplyParseErrorDoesNotMaskAPermanentBranch(t *testing.T) {
	reply := &aitypes.ReplyParseError{Err: errors.New("invalid character"), Excerpt: "x"}
	err := errors.Join(reply, classErr(integrations.ClassQuota, "credit_balance_exhausted"))
	if !isPermanentAIFailure(err) {
		t.Error("a quota failure joined to a reply error was not recognized as permanent")
	}
}
