// file: internal/metadata/audnexus_test.go
// guid: e5f6a7b8-c9d0-1e2f-3a4b-c5d6e7f8a9b0

package metadata

import (
	"context"
	"errors"
	"fmt"
	"github.com/falkcorp/mediacore/integrations"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestAudnexusClient_Name(t *testing.T) {
	c := NewAudnexusClient()
	if c.Name() != "Audnexus (Audible)" {
		t.Errorf("expected 'Audnexus (Audible)', got %q", c.Name())
	}
}

func TestAudnexusClient_SearchByTitle_ReturnsEmpty(t *testing.T) {
	// SearchByTitle should return nil (no endpoint exists)
	client := NewAudnexusClient()
	results, err := client.SearchByTitle(context.Background(), "The Hobbit")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(results) != 0 {
		t.Errorf("expected 0 results (no title search endpoint), got %d", len(results))
	}
}

func TestAudnexusClient_LookupByASIN(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/books/B003JVHRU0" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{
			"asin": "B003JVHRU0",
			"title": "The Hobbit",
			"authors": [{"asin": "B000AP6TLO", "name": "J.R.R. Tolkien"}],
			"narrators": [{"name": "Martin Freeman"}],
			"publisherName": "HarperAudio",
			"releaseDate": "2012-09-18T00:00:00.000Z",
			"language": "English",
			"image": "http://example.com/hobbit.jpg",
			"summary": "A hobbit goes on an adventure",
			"isbn": "9780007489943",
			"seriesPrimary": {"asin": "B00SVDQ2DO", "name": "The Lord of the Rings", "position": "0.5"}
		}`))
	}))
	defer server.Close()

	client := newAudnexusTestClient(server.URL)
	meta, err := client.LookupByASIN(context.Background(), "B003JVHRU0")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if meta.Title != "The Hobbit" {
		t.Errorf("expected title 'The Hobbit', got %q", meta.Title)
	}
	if meta.Author != "J.R.R. Tolkien" {
		t.Errorf("expected author, got %q", meta.Author)
	}
	if meta.Narrator != "Martin Freeman" {
		t.Errorf("expected narrator 'Martin Freeman', got %q", meta.Narrator)
	}
	if meta.Publisher != "HarperAudio" {
		t.Errorf("expected publisher 'HarperAudio', got %q", meta.Publisher)
	}
	if meta.PublishYear != 2012 {
		t.Errorf("expected year 2012, got %d", meta.PublishYear)
	}
	if !meta.PublishYearIsAudiobookRelease {
		t.Error("Audnexus PublishYear must be flagged as an audiobook release year")
	}
	if meta.ISBN != "9780007489943" {
		t.Errorf("expected ISBN, got %q", meta.ISBN)
	}
	if meta.Series != "The Lord of the Rings" {
		t.Errorf("expected series, got %q", meta.Series)
	}
	if meta.SeriesPosition != "0.5" {
		t.Errorf("expected series position '0.5', got %q", meta.SeriesPosition)
	}
}

func TestAudnexusClient_SearchByTitleAndAuthor(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/authors" && r.URL.Query().Get("name") != "" {
			_, _ = w.Write([]byte(`[{
				"asin": "B000AP6TLO",
				"name": "J.R.R. Tolkien",
				"description": "English author"
			}]`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	client := newAudnexusTestClient(server.URL)
	// Returns nil because we can't enumerate an author's books
	results, err := client.SearchByTitleAndAuthor(context.Background(), "The Hobbit", "Tolkien")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(results) != 0 {
		t.Errorf("expected 0 results (can't enumerate books), got %d", len(results))
	}
}

func TestAudnexusClient_LookupByASIN_NotFound(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"statusCode":404,"error":"Not Found","message":"Item not available"}`))
	}))
	defer server.Close()

	client := newAudnexusTestClient(server.URL)
	_, err := client.LookupByASIN(context.Background(), "B0BADASIN9")
	if err == nil {
		t.Error("expected error on 404 response")
	}
	if !IsNotFound(err) {
		t.Errorf("every region 404: IsNotFound(%v) = false, want true", err)
	}
}

// A region that FAILED outranks the regions that said "not here": the ASIN
// may live in the failed one, so the lookup failed rather than found nothing.
func TestAudnexusClient_LookupByASINInRegions_FailureOutranksNotFound(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("region") == "uk" {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"statusCode":404}`))
	}))
	defer server.Close()

	client := newAudnexusTestClient(server.URL)
	_, err := client.LookupByASINInRegions(context.Background(), "B000000000", []string{"", "uk", "au"})
	if err == nil || IsNotFound(err) {
		t.Fatalf("err = %v, want the uk 502, not a not-found", err)
	}
}

func TestIsNotFound(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{&ProviderStatusError{Provider: "x", Status: 404, Body: `{"statusCode":404}`}, true},
		{&ProviderStatusError{Provider: "x", Status: 410, Body: `[]`}, true},
		{fmt.Errorf("ASIN B1: %w", &ProviderStatusError{Provider: "x", Status: 404, Body: `{"error":"x"}`}), true},
		// A proxy's or an edge's 404 is not the provider's answer.
		{&ProviderStatusError{Provider: "x", Status: 404, Body: "<html><body>404 Not Found</body></html>"}, false},
		{&ProviderStatusError{Provider: "x", Status: 404}, false},
		{&ProviderStatusError{Provider: "x", Status: 404, Body: "<body unreadable: EOF>", BodyUnreadable: true}, false},
		{fmt.Errorf("empty product: %w", ErrASINNotFound), true},
		{&ProviderStatusError{Provider: "x", Status: 500}, false},
		{&ProviderStatusError{Provider: "x", Status: 429}, false},
		{context.DeadlineExceeded, false},
		{nil, false},
	} {
		if got := IsNotFound(tc.err); got != tc.want {
			t.Errorf("IsNotFound(%v) = %v, want %v", tc.err, got, tc.want)
		}
		// A not-found never sets a throttle hold (the breaker stays shut).
		if tc.want {
			if se, ok := errors.AsType[*ProviderStatusError](tc.err); ok && StatusClass(se) != integrations.ClassNotFound {
				t.Errorf("StatusClass(%v) = %v, want not-found (no hold)", tc.err, StatusClass(se))
			}
		}
	}
}

// TestAudnexusClient_LookupByASIN_CancelledContext verifies that a cancelled
// context aborts the multi-region ASIN loop PROMPTLY rather than grinding
// through all 9 regions (which previously burned up to 9×30s = 270s and could
// not be cancelled by a batch cancel). The server hangs on every request, so
// without context honoring, this test would time out.
func TestAudnexusClient_LookupByASIN_CancelledContext(t *testing.T) {
	blocked := make(chan struct{})
	defer close(blocked)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Hang until the request's context is cancelled (or the test ends).
		select {
		case <-r.Context().Done():
		case <-blocked:
		}
	}))
	defer server.Close()

	client := newAudnexusTestClient(server.URL)

	// Cancel shortly after starting so the FIRST region request is in-flight.
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	_, err := client.LookupByASIN(ctx, "B0HANGHANG")
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected an error from a cancelled lookup")
	}
	// Must return in well under the 270s (or even the 9×10s bounded) worst case.
	if elapsed > 5*time.Second {
		t.Fatalf("cancelled lookup took %v; expected prompt abort (< 5s)", elapsed)
	}
}

// TestAudnexusClient_LookupByASIN_AlreadyCancelled verifies the loop bails on
// the very first iteration when handed an already-cancelled context, without
// issuing any HTTP request.
func TestAudnexusClient_LookupByASIN_AlreadyCancelled(t *testing.T) {
	var hits int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel before the call

	client := newAudnexusTestClient(server.URL)
	start := time.Now()
	_, err := client.LookupByASIN(ctx, "B0CANCELED")
	if err == nil {
		t.Fatal("expected an error from an already-cancelled lookup")
	}
	if time.Since(start) > time.Second {
		t.Fatalf("already-cancelled lookup was not prompt: %v", time.Since(start))
	}
	if hits != 0 {
		t.Fatalf("expected 0 HTTP requests for an already-cancelled ctx, got %d", hits)
	}
}

// TestAudnexusClient_SearchByContext_UsesASIN verifies the new
// ContextualSearch path: when the context has an ASIN, we call
// LookupByASIN and return its result. Without an ASIN, we return
// nil so the fetch chain falls through to the next source.
func TestAudnexusClient_SearchByContext_UsesASIN(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/books/B003JVHRU0" {
			_, _ = w.Write([]byte(`{
				"asin": "B003JVHRU0",
				"title": "The Hobbit",
				"authors": [{"name": "J.R.R. Tolkien"}]
			}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	client := newAudnexusTestClient(server.URL)

	// With ASIN: should hit LookupByASIN and return one result.
	results, err := client.SearchByContext(context.Background(), &SearchContext{
		Title:  "The Hobbit",
		Author: "Tolkien",
		ASIN:   "B003JVHRU0",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("expected 1 result from ASIN lookup, got %d", len(results))
	}
	if results[0].Title != "The Hobbit" {
		t.Errorf("expected title 'The Hobbit', got %q", results[0].Title)
	}

	// Without ASIN: should return (nil, nil) so the chain falls through.
	results, err = client.SearchByContext(context.Background(), &SearchContext{
		Title:  "The Hobbit",
		Author: "Tolkien",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(results) != 0 {
		t.Errorf("expected 0 results without ASIN, got %d", len(results))
	}

	// Nil context: same — return (nil, nil) cleanly, not a panic.
	results, err = client.SearchByContext(context.Background(), nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(results) != 0 {
		t.Errorf("expected 0 results from nil context, got %d", len(results))
	}
}

// Verify interface compliance
var _ MetadataSource = (*AudnexusClient)(nil)
var _ ContextualSearch = (*AudnexusClient)(nil)
