// file: internal/metafetch/reliability_test.go
// guid: 4b8c1d2e-3f5a-4c6b-8d7e-9a0b1c2d3e4f
//
// Regression tests for the metadata-reliability fixes:
//   - Bug 3: BuildSourceChain memoizes the chain so the per-source circuit
//     breaker (and Hardcover's rate limiter) persist ACROSS per-book fetches
//     instead of being recreated fresh each book.
//   - Bug 4: the candidate-op search path throttles ACTUAL outbound requests
//     (one limiter token per live source call), not once per book.

package metafetch

import (
	"context"
	"math"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/time/rate"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
)

// withMetadataSourceConfig temporarily swaps the global metadata-source config
// and restores it on cleanup. Not parallel-safe (mutates a process global), so
// callers must NOT t.Parallel().
func withMetadataSourceConfig(t *testing.T, sources []config.MetadataSource) {
	t.Helper()
	savedSources := metadata.Sources()
	savedHC := config.Get().HardcoverAPIToken
	savedG := config.Get().GoogleBooksAPIKey
	t.Cleanup(func() {
		config.SetForTest(func(c *config.Config) {
			metadata.SetSourcesForTest(savedSources)
			c.HardcoverAPIToken = savedHC
			c.GoogleBooksAPIKey = savedG
		})
	})
	config.SetForTest(func(c *config.Config) { metadata.SetSourcesForTest(sources) })
}

// countingSource records how many live source calls it received. Every method
// returns empty results so the search short-circuits into "no candidates".
type countingSource struct {
	name  string
	calls *int64
}

func (c *countingSource) Name() string { return c.name }
func (c *countingSource) SearchByTitle(_ context.Context, _ string) ([]metadata.BookMetadata, error) {
	atomic.AddInt64(c.calls, 1)
	return nil, nil
}
func (c *countingSource) SearchByTitleAndAuthor(_ context.Context, _, _ string) ([]metadata.BookMetadata, error) {
	atomic.AddInt64(c.calls, 1)
	return nil, nil
}

// TestSearchMetadataForBook_LimiterGatesPerRequest proves Bug 4's fix: the
// limiter is consumed per LIVE source call, not once per book. With N sources
// each issuing one SearchByTitle, the search must draw N tokens, and a limiter
// holding only N-1 must stop the Nth outbound call. Under the old per-book
// behavior the whole search consumed a single token.
//
// The test counts tokens instead of timing the search. It used to assert that
// the unlimited run finished within one 40ms interval, and a loaded CI runner
// took 88ms for work that involves no waiting at all. Here the limiter refills
// once per hour, so its token count moves only when a call draws a token, and
// a Wait that would need a refill fails at once against the context deadline
// instead of sleeping. Nothing below depends on how fast the machine is.
func TestSearchMetadataForBook_LimiterGatesPerRequest(t *testing.T) {
	const nSources = 4
	// Refill slowly enough that no token can come back during the test.
	const refill = time.Hour

	var calls int64
	sources := make([]metadata.MetadataSource, 0, nSources)
	for range nSources {
		sources = append(sources, &countingSource{name: "src", calls: &calls})
	}

	// book.Title has no chapter markers and no author/narrator, so each source
	// issues exactly ONE SearchByTitle call (searchTitle == book.Title).
	book := &database.Book{ID: "b1", Title: "A Plain Title"}
	mock := &database.MockStore{
		GetBookByIDFunc: func(string) (*database.Book, error) { return book, nil },
	}
	svc := NewService(mock)
	svc.SetOverrideSources(sources)

	// A deadline far below the refill interval: limiter.Wait returns an error
	// at once when the next token would arrive after it, instead of blocking.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	// Baseline: nil limiter, no throttling, and N live calls.
	atomic.StoreInt64(&calls, 0)
	if _, err := svc.searchMetadataForBook(ctx, nil, "b1", "", "", "", "", SearchOptions{}); err != nil {
		t.Fatalf("unlimited search error: %v", err)
	}
	if got := atomic.LoadInt64(&calls); got != nSources {
		t.Fatalf("expected %d live source calls, got %d", nSources, got)
	}

	// Enough tokens for every call: the search draws exactly one per live call.
	const burst = 10 * nSources
	atomic.StoreInt64(&calls, 0)
	plenty := rate.NewLimiter(rate.Every(refill), burst)
	if _, err := svc.searchMetadataForBook(ctx, plenty, "b1", "", "", "", "", SearchOptions{}); err != nil {
		t.Fatalf("limited search error: %v", err)
	}
	if got := atomic.LoadInt64(&calls); got != nSources {
		t.Fatalf("expected %d live source calls under limiter, got %d", nSources, got)
	}
	// Tokens() includes the refill since creation, millionths of a token at one
	// per hour; rounding drops that without being able to hide a whole token.
	if drawn := int(math.Round(burst - plenty.Tokens())); drawn != nSources {
		t.Fatalf("limiter did not gate per request: %d live calls drew %d token(s), want %d",
			nSources, drawn, nSources)
	}

	// One token short: the limiter must refuse exactly one live call, so it
	// stands in front of each request rather than being charged once per book.
	atomic.StoreInt64(&calls, 0)
	short := rate.NewLimiter(rate.Every(refill), nSources-1)
	// The refused source is recorded as a failed source; whether the search as
	// a whole reports an error is not what this test is about.
	_, _ = svc.searchMetadataForBook(ctx, short, "b1", "", "", "", "", SearchOptions{})
	if got := atomic.LoadInt64(&calls); got != nSources-1 {
		t.Fatalf("with %d tokens the limiter let %d live calls through, want %d",
			nSources-1, got, nSources-1)
	}
}
