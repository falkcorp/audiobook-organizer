// file: internal/server/metadata_ops_throttle_test.go
// guid: 11f72a9a-9bd0-4e67-925a-1e1b498f9baf

package server

import (
	"sync"
	"time"

	"github.com/falkcorp/mediacore/integrations"

	"context"
	"strings"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
)

// throttleTestSource is a minimal chain member with a stable provider id.
type throttleTestSource struct{ id string }

// Name deliberately DIFFERS from ProviderID: every real source has that
// divergence ("Audible" vs "audible").
func (s *throttleTestSource) Name() string       { return "Stub " + s.id }
func (s *throttleTestSource) ProviderID() string { return s.id }
func (s *throttleTestSource) SearchByTitle(context.Context, string) ([]metadata.BookMetadata, error) {
	return nil, nil
}

func (s *throttleTestSource) SearchByTitleAndAuthor(context.Context, string, string) ([]metadata.BookMetadata, error) {
	return nil, nil
}

// serverHolds are the gate holds the tests install, by instance ID, read
// through holdsProviders (metadata.Installed().Hold and Holds).
var serverHolds sync.Map

// holdsProviders is metadata.Providers whose holds are serverHolds.
type holdsProviders struct{ metadata.Providers }

func (holdsProviders) Hold(id string) (metadata.ProviderHold, bool) {
	v, ok := serverHolds.Load(id)
	if !ok {
		return metadata.ProviderHold{}, false
	}
	return v.(metadata.ProviderHold), true
}

func (holdsProviders) Holds() []metadata.ProviderHold {
	var out []metadata.ProviderHold
	serverHolds.Range(func(_, v any) bool { out = append(out, v.(metadata.ProviderHold)); return true })
	return out
}

// throttleProvider holds instance id, as the gate does after the refusal
// status and body name.
func throttleProvider(t *testing.T, id string, status int, body string) {
	t.Helper()
	se := &metadata.ProviderStatusError{Provider: id, Status: status, Body: body}
	// The reason is the one the books providers give the class (holdReason in
	// internal/books/adapters/metadata/providers.go).
	reason := map[integrations.Class]string{integrations.ClassQuota: "daily-quota", integrations.ClassRateLimited: "rate-limit", integrations.ClassAuth: "auth"}[metadata.StatusClass(se)]
	if reason == "" {
		t.Fatalf("setup: %d %q classifies %v, which sets no hold", status, body, metadata.StatusClass(se))
	}
	serverHolds.Store(id, metadata.ProviderHold{ProviderID: id, Reason: reason, Until: time.Now().Add(time.Hour), SetAt: time.Now()})
}

// resetThrottles starts the test with no holds and installs holdsProviders.
func resetThrottles(t *testing.T) {
	t.Helper()
	serverHolds.Clear()
	t.Cleanup(serverHolds.Clear)
	t.Cleanup(metadata.InstallProviders(holdsProviders{metadata.Installed()}))
}

const quotaBody = `{"error":{"message":"Quota exceeded for quota metric 'Queries' and limit 'Queries per day'"}}`

// The load-bearing case. On 2026-09-03 a run over 22,934 books was cancelled
// after ~99% errors because the chain kept calling a provider whose daily quota
// was gone. Refusing to start is the difference between 22,934 wrong ledger rows
// and zero books touched.
func TestPrepareFetchChain_AllThrottledRefusesToStart(t *testing.T) {
	resetThrottles(t)
	chain := []metadata.MetadataSource{
		&throttleTestSource{id: "google-books"},
		&throttleTestSource{id: "hardcover"},
	}
	throttleProvider(t, "google-books", 429, quotaBody)
	throttleProvider(t, "hardcover", 401, "bad token")

	got, err := prepareFetchChain(context.Background(), chain, false)
	if err == nil {
		t.Fatal("an all-throttled chain was allowed to start; every book would be ledgered a failure")
	}
	if got != nil {
		t.Fatalf("chain returned alongside the error: %v", got)
	}
	// The message has to name the holds, or the operator sees a failed op with
	// no route to the cause and no idea which reset to press.
	for _, want := range []string{"google-books", "hardcover", "daily-quota", "throttles"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error message does not mention %q: %v", want, err)
		}
	}
	// HEAD's DELETE reset routes are retired (01-P81f); the release is core's
	// instance hold route.
	assertNamesOnlyTheCoreHoldRelease(t, err)
}

// A partial throttle must NOT stop the run — the remaining providers can still
// answer, and stopping would be its own kind of silent data loss.
func TestPrepareFetchChain_PartialThrottleKeepsTheRest(t *testing.T) {
	resetThrottles(t)
	chain := []metadata.MetadataSource{
		&throttleTestSource{id: "google-books"},
		&throttleTestSource{id: "hardcover"},
	}
	throttleProvider(t, "google-books", 429, quotaBody)

	got, err := prepareFetchChain(context.Background(), chain, false)
	if err != nil {
		t.Fatalf("a partially throttled chain was refused: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("len(chain) = %d, want 1", len(got))
	}
	if id := metadata.ProviderIDOf(got[0]); id != "hardcover" {
		t.Fatalf("surviving provider = %q, want hardcover", id)
	}
}

func TestPrepareFetchChain_CleanChainIsUntouched(t *testing.T) {
	resetThrottles(t)
	chain := []metadata.MetadataSource{
		&throttleTestSource{id: "google-books"},
		&throttleTestSource{id: "hardcover"},
	}
	got, err := prepareFetchChain(context.Background(), chain, false)
	if err != nil {
		t.Fatalf("clean chain refused: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("len(chain) = %d, want 2", len(got))
	}
}

// prefer_audible prepended a BARE client until 2026-09-03 — the one source in
// the chain with neither a circuit breaker nor a throttle, on the exact flag the
// quota-exhausted run was dispatched with.
func TestPrepareFetchChain_PreferAudibleIsWrappedAndThrottleable(t *testing.T) {
	resetThrottles(t)
	chain := []metadata.MetadataSource{&throttleTestSource{id: "hardcover"}}

	got, err := prepareFetchChain(context.Background(), chain, true)
	if err != nil {
		t.Fatalf("prepareFetchChain: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("len(chain) = %d, want 2", len(got))
	}
	if id := metadata.ProviderIDOf(got[0]); id != metadata.SourceIDAudible {
		t.Fatalf("front of chain = %q, want %q — a bare client reports no provider id at all",
			id, metadata.SourceIDAudible)
	}

	// And being identified is what makes it excludable.
	throttleProvider(t, metadata.SourceIDAudible, 429, quotaBody)
	got, err = prepareFetchChain(context.Background(), chain, true)
	if err != nil {
		t.Fatalf("prepareFetchChain: %v", err)
	}
	if len(got) != 1 || metadata.ProviderIDOf(got[0]) != "hardcover" {
		t.Fatalf("throttled audible was not excluded: %v", got)
	}
}

// The prefer-audible dedupe filter had no fixture containing an Audible source,
// so replacing the filter with an unconditional append left every test passing
// while production called Audible TWICE for every book.
func TestPrepareFetchChain_PreferAudibleDoesNotDuplicateAnExistingAudible(t *testing.T) {
	resetThrottles(t)
	chain := []metadata.MetadataSource{
		metadata.Installed().Source(metadata.SourceIDAudible),
		&throttleTestSource{id: "hardcover"},
	}
	got, err := prepareFetchChain(context.Background(), chain, true)
	if err != nil {
		t.Fatalf("prepareFetchChain: %v", err)
	}
	if len(got) != 2 {
		var ids []string
		for _, s := range got {
			ids = append(ids, metadata.ProviderIDOf(s))
		}
		t.Fatalf("len(chain) = %d, want 2 — audible duplicated: %v", len(got), ids)
	}
	seen := map[string]int{}
	for _, s := range got {
		seen[metadata.ProviderIDOf(s)]++
	}
	if seen[metadata.SourceIDAudible] != 1 {
		t.Fatalf("audible appears %d times, want 1", seen[metadata.SourceIDAudible])
	}
}

// The mid-run abort. prepareFetchChain only sees the state at dispatch; the
// quota that motivated this work ran out at book 350 of 22,934.
func TestChainOutcome_AllThrottledIsReportedMidRun(t *testing.T) {
	resetThrottles(t)
	chain := []metadata.MetadataSource{
		&throttleTestSource{id: "google-books"},
		&throttleTestSource{id: "hardcover"},
	}
	// Chain is clean at dispatch — the pre-flight check passes.
	if _, err := prepareFetchChain(context.Background(), chain, false); err != nil {
		t.Fatalf("setup: clean chain refused: %v", err)
	}
	// Now both providers go down mid-run.
	throttleProvider(t, "google-books", 429, quotaBody)
	throttleProvider(t, "hardcover", 401, "bad token")

	err := metafetch.AllThrottledMidRunError(chain)
	for _, want := range []string{"mid-run", "retryable", "google-books", "hardcover", "throttles"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("mid-run error does not mention %q: %v", want, err)
		}
	}
	assertNamesOnlyTheCoreHoldRelease(t, err)
}

// assertNamesOnlyTheCoreHoldRelease: the message points at core's hold release
// (DELETE /api/core/v1/integrations/metadata/instances/{id}/hold) and at no
// retired HEAD reset route (01-P81f: DELETE /api/v1/metadata/providers/...).
func assertNamesOnlyTheCoreHoldRelease(t *testing.T, err error) {
	t.Helper()
	const release = "DELETE /api/core/v1/integrations/metadata/instances/{id}/hold"
	if !strings.Contains(err.Error(), release) {
		t.Errorf("message does not name the hold release %q: %v", release, err)
	}
	if strings.Count(err.Error(), "DELETE") != 1 {
		t.Errorf("message names a DELETE route other than core's hold release: %v", err)
	}
}

// An empty chain and an all-throttled chain must stay distinguishable. Only the
// second stops a run: an empty chain means nothing is configured, which the
// callers have handled their own way since long before throttling existed
// (the all-books op substitutes Audible, the by-ids op records not_found).
// Conflating them turned "no sources configured" into a hard failure and broke
// six tests that pin that behaviour.
func TestPrepareFetchChain_EmptyChainIsNotAThrottle(t *testing.T) {
	resetThrottles(t)
	got, err := prepareFetchChain(context.Background(), nil, false)
	if err != nil {
		t.Fatalf("an empty chain was rejected as if it were throttled: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("chain = %v, want empty", got)
	}
}
