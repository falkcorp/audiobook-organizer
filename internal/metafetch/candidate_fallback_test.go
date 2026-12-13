// file: internal/metafetch/candidate_fallback_test.go
// guid: ea9f0acf-53b5-4342-885a-5843289a5fa7

package metafetch

import (
	"context"
	"sync/atomic"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
)

// The DailyBudget tests moved with the type to internal/metadata/dailyquota.

// S5: a search restricted to the fallback provider (OnlySources: Open
// Library) never looks the book's ASIN up on Audible/Audnexus -- those
// requests are not the fallback's to spend, and an Audnexus answer must
// never be reported as the fallback provider's. An unrestricted search still
// looks it up.
func TestSearch_OnlySourcesFallbackSkipsASINLookup(t *testing.T) {
	asin := "B0OWNBOOK1"
	book := &database.Book{ID: "b1", Title: "Some Obscure Book", ASIN: &asin}
	ol := &fakeProvider{id: metadata.SourceIDOpenLibrary, name: "Open Library",
		answer: func(string, string) []metadata.BookMetadata { return nil }}
	aud := &fakeProvider{id: metadata.SourceIDAudible, name: "Audible",
		answer: func(string, string) []metadata.BookMetadata { return nil }}
	var lookups atomic.Int64
	run := func(opts SearchOptions) *SearchMetadataResponse {
		t.Helper()
		svc := fanoutHarness(t, book, aud, ol)
		svc.asinLookupOverride = func(_ context.Context, _, a string) (*metadata.BookMetadata, error) {
			lookups.Add(1)
			return &metadata.BookMetadata{Title: "Some Obscure Book", ASIN: a}, nil
		}
		resp, err := svc.SearchMetadataForBookWithOptions("b1", "", "", "", "", opts)
		if err != nil {
			t.Fatalf("search: %v", err)
		}
		return resp
	}
	resp := run(SearchOptions{OnlySources: []string{"Open Library"}})
	if got := lookups.Load(); got != 0 {
		t.Fatalf("fallback-only search made %d ASIN lookups, want 0", got)
	}
	for _, c := range resp.Results {
		if c.Source != "Open Library" {
			t.Fatalf("fallback-only search returned a %q candidate", c.Source)
		}
	}
	run(SearchOptions{})
	if got := lookups.Load(); got == 0 {
		t.Fatal("unrestricted search made no ASIN lookup; the gate must only apply to restricted searches")
	}
}
