// file: internal/metadata/wikipedia_errors_test.go
// guid: 788a5157-7b92-4994-a875-56344b4eb81b

package metadata

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// wikiAnswer is a Wikipedia client whose search finds one page and whose
// Wikidata call of the named step ("search", "claims", "label") is answered by
// fail; the other calls succeed.
func wikiAnswer(step string, fail func() (int, string, error)) *WikipediaClient {
	reply := func(status int, body string) (*http.Response, error) {
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	}
	return NewWikipediaClientFrom(&http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		q := r.URL.Query()
		var at, ok string
		switch {
		case q.Get("list") == "search":
			return reply(200, `{"query":{"search":[{"title":"Dune","pageid":1}]}}`)
		case q.Get("action") == "wbsearchentities":
			at, ok = "search", `{"search":[{"id":"Q1"}]}`
		case q.Get("props") == "claims":
			at, ok = "claims", `{"entities":{"Q1":{"claims":{"P50":[{"mainsnak":{"datavalue":{"type":"wikibase-entityid","value":{"id":"Q2"}}}}]}}}}`
		default:
			at, ok = "label", `{"entities":{"Q2":{"labels":{"en":{"value":"Frank Herbert"}}}}}`
		}
		if at != step {
			return reply(200, ok)
		}
		status, body, err := fail()
		if err != nil {
			return nil, err
		}
		return reply(status, body)
	})})
}

func TestWikipediaClient_EnrichmentFailuresAreErrors(t *testing.T) {
	for _, step := range []string{"search", "claims", "label"} {
		t.Run(step+" non-200", func(t *testing.T) {
			c := wikiAnswer(step, func() (int, string, error) { return 429, "slow down", nil })
			res, err := c.SearchByTitle(context.Background(), "Dune")
			se, ok := errors.AsType[*ProviderStatusError](err)
			require.True(t, ok, "got %v", err)
			require.Equal(t, 429, se.Status)
			require.Empty(t, res)
		})
		t.Run(step+" transport", func(t *testing.T) {
			boom := errors.New("held")
			c := wikiAnswer(step, func() (int, string, error) { return 0, "", boom })
			_, err := c.SearchByTitle(context.Background(), "Dune")
			require.ErrorIs(t, err, boom)
		})
		t.Run(step+" HTML 404", func(t *testing.T) {
			c := wikiAnswer(step, func() (int, string, error) { return 404, "<html>", nil })
			_, err := c.SearchByTitle(context.Background(), "Dune")
			require.Error(t, err)
		})
		t.Run(step+" not found", func(t *testing.T) {
			c := wikiAnswer(step, func() (int, string, error) { return 404, `{"error":"no"}`, nil })
			res, err := c.SearchByTitle(context.Background(), "Dune")
			require.NoError(t, err)
			require.Len(t, res, 1)
		})
	}
	t.Run("no entity", func(t *testing.T) {
		c := wikiAnswer("search", func() (int, string, error) { return 200, `{"search":[]}`, nil })
		res, err := c.SearchByTitle(context.Background(), "Dune")
		require.NoError(t, err)
		require.Len(t, res, 1)
	})
	t.Run("undecodable", func(t *testing.T) {
		c := wikiAnswer("claims", func() (int, string, error) { return 200, `<html>`, nil })
		_, err := c.SearchByTitle(context.Background(), "Dune")
		require.Error(t, err)
	})
}
