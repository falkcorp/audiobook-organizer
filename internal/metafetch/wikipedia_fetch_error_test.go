// file: internal/metafetch/wikipedia_fetch_error_test.go
// guid: bec08daf-dac6-473c-9e1f-c99cac386fe9

package metafetch

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
)

type wikiRoundTrip func(*http.Request) (*http.Response, error)

func (f wikiRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A blocked Wikidata call is a failed fetch in the ledger, with its cause, and
// the title-only hits are not cached as a complete answer.
func TestWalkSourceChain_WikidataBlockIsAFetchError(t *testing.T) {
	src := metadata.NewWikipediaClientFrom(&http.Client{Transport: wikiRoundTrip(func(r *http.Request) (*http.Response, error) {
		status, body := 429, "slow down"
		if r.URL.Query().Get("list") == "search" {
			status, body = 200, `{"query":{"search":[{"title":"Dune","pageid":1}]}}`
		}
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})})
	svc, _ := newPCacheService(t)
	sem := NewProviderSemaphore([]metadata.MetadataSource{src}, 1)

	out, err := WalkSourceChain(context.Background(), svc.db, []metadata.MetadataSource{src}, sem, "b1", "Dune", "Frank Herbert", "v1:b1", 0)
	require.NoError(t, err)
	require.Equal(t, FetchStatusFetchError, out.Status())
	require.Equal(t, metadata.CauseRateLimited, metadata.FailureCause(out.Err))
	require.Equal(t, "Wikipedia", out.ErrSource)
	require.Empty(t, out.Results)
	cached, _, _ := database.CachedMetadataForProvider(svc.db, "b1", metadata.SourceIDWikipedia, "Wikipedia", "v1:b1", 0)
	require.Nil(t, cached)
}
