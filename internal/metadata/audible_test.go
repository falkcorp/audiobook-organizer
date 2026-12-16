// file: internal/metadata/audible_test.go
// guid: b8c7d6e5-f4a3-2b1c-0d9e-8f7a6b5c4d3e

package metadata

import (
	"context"
	json "encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/config"
)

func TestAudibleClient_Name(t *testing.T) {
	c := NewAudibleClient()
	if c.Name() != "Audible" {
		t.Errorf("expected 'Audible', got %q", c.Name())
	}
}

// TestNewAudibleClientUsesConfiguredBaseURL locks that the Audible metadata
// source's BaseURL in config.AppConfig.MetadataSources reaches the client.
// internal/config no longer reads AUDIBLE_BASE_URL itself (the env layer lands
// in the config through core config at boot), so the test sets the source
// directly. See the identical guard in openlibrary_test.go.
func TestNewAudibleClientUsesConfiguredBaseURL(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	KeepProvidersForTest(t)

	config.Mutate(func(c *config.Config) {
		SetSourcesForTest([]config.MetadataSource{
			{ID: "audible", Name: "Audible", Enabled: true, Priority: 1, BaseURL: server.URL},
		})
	})

	client := NewAudibleClient()
	if client.baseURL != server.URL {
		t.Errorf("Expected baseURL to use configured %s, got %s", server.URL, client.baseURL)
	}
}

func TestAudibleClient_SearchByTitle(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/catalog/products" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		if r.URL.Query().Get("title") == "" {
			t.Error("expected title param")
		}
		resp := audibleCatalogResponse{
			Products: []audibleProduct{
				{
					ASIN:  "B0CPKNRSL5",
					Title: "Rogue Ascension",
					Authors: []audiblePerson{
						{ASIN: "B0BHR8YPLS", Name: "Hunter Mythos"},
					},
					Narrators: []audiblePerson{
						{Name: "André Santana"},
					},
					IssueDate:     "2024-02-13",
					Language:      "english",
					PublisherName: "Podium Audio",
					ProductImages: map[string]string{"500": "https://example.com/cover.jpg"},
					Series: []audibleSeries{
						{ASIN: "B0CPLN9WDR", Title: "Rogue Ascension", Sequence: "1"},
					},
				},
			},
			TotalResult: 1,
		}
		json.MarshalWrite(w, resp)
	}))
	defer server.Close()

	client := NewAudibleClientWithBaseURL(server.URL)
	results, err := client.SearchByTitle(context.Background(), "Rogue Ascension")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("expected 1 result, got %d", len(results))
	}

	r := results[0]
	if r.Title != "Rogue Ascension" {
		t.Errorf("title: got %q", r.Title)
	}
	if r.Author != "Hunter Mythos" {
		t.Errorf("author: got %q", r.Author)
	}
	if r.Narrator != "André Santana" {
		t.Errorf("narrator: got %q", r.Narrator)
	}
	if r.ASIN != "B0CPKNRSL5" {
		t.Errorf("ASIN: got %q", r.ASIN)
	}
	if r.Series != "Rogue Ascension" {
		t.Errorf("series: got %q", r.Series)
	}
	if r.SeriesPosition != "1" {
		t.Errorf("series position: got %q", r.SeriesPosition)
	}
	if r.PublishYear != 2024 {
		t.Errorf("year: got %d", r.PublishYear)
	}
	if !r.PublishYearIsAudiobookRelease {
		t.Error("Audible PublishYear must be flagged as an audiobook release year")
	}
	if r.CoverURL != "https://example.com/cover.jpg" {
		t.Errorf("cover: got %q", r.CoverURL)
	}
}

func TestAudibleClient_LookupByASIN(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/catalog/products/B0CPKNRSL5" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		resp := audibleProductResponse{
			Product: audibleProduct{
				ASIN:  "B0CPKNRSL5",
				Title: "Rogue Ascension",
				Authors: []audiblePerson{
					{Name: "Hunter Mythos"},
				},
			},
		}
		json.MarshalWrite(w, resp)
	}))
	defer server.Close()

	client := NewAudibleClientWithBaseURL(server.URL)
	result, err := client.LookupByASIN("B0CPKNRSL5")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Title != "Rogue Ascension" {
		t.Errorf("title: got %q", result.Title)
	}
}

func TestAudibleClient_APIError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	client := NewAudibleClientWithBaseURL(server.URL)
	_, err := client.SearchByTitle(context.Background(), "test")
	if err == nil {
		t.Error("expected error for 500 response")
	}
}

func TestAudibleClient_HTMLStripping(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := audibleCatalogResponse{
			Products: []audibleProduct{
				{
					ASIN:                 "B123",
					Title:                "Test",
					MerchandisingSummary: "<p>Hello <b>world</b></p>",
				},
			},
		}
		json.MarshalWrite(w, resp)
	}))
	defer server.Close()

	client := NewAudibleClientWithBaseURL(server.URL)
	results, err := client.SearchByTitle(context.Background(), "test")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if results[0].Description != "Hello world" {
		t.Errorf("description: got %q, want 'Hello world'", results[0].Description)
	}
}

// TestAudibleClient_PrefersPublisherSummary pins the truncated-description
// fix: merchandising_summary is Audible's short store teaser, so the full
// publisher_summary must win whenever Audible sends one, with its paragraphs
// and entities intact.
func TestAudibleClient_PrefersPublisherSummary(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := audibleCatalogResponse{
			Products: []audibleProduct{{
				ASIN:                 "B123",
				Title:                "Test",
				MerchandisingSummary: "<p>A short teaser...</p>",
				PublisherSummary:     "<p><b>The full blurb</b> starts here.</p><p>Second paragraph &amp; more.<br/>Last line.</p>",
			}},
		}
		json.MarshalWrite(w, resp)
	}))
	defer server.Close()

	results, err := NewAudibleClientWithBaseURL(server.URL).SearchByTitle(context.Background(), "test")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := "The full blurb starts here.\n\nSecond paragraph & more.\n\nLast line."
	if results[0].Description != want {
		t.Errorf("description:\n got %q\nwant %q", results[0].Description, want)
	}
}

// TestAudibleClient_StringRating covers the Audible API quirk where
// display_average_rating is returned as a JSON string ("4.5") rather than a
// JSON number. encoding/json/v2 is strict about types, so flexFloat64 is needed.
func TestAudibleClient_StringRating(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Simulate real Audible response with string-encoded rating
		fmt.Fprint(w, `{
			"products": [{
				"asin": "B001",
				"title": "Test Book",
				"rating": {
					"num_reviews": 500,
					"overall_distribution": {
						"display_average_rating": "4.5",
						"num_ratings": 1200
					},
					"performance_distribution": {
						"display_average_rating": "4.7",
						"num_ratings": 1100
					},
					"story_distribution": {
						"display_average_rating": "4.3",
						"num_ratings": 1050
					}
				}
			}],
			"total_results": 1
		}`)
	}))
	defer server.Close()

	client := NewAudibleClientWithBaseURL(server.URL)
	results, err := client.SearchByTitle(context.Background(), "test")
	if err != nil {
		t.Fatalf("unexpected error with string-encoded rating: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("expected 1 result, got %d", len(results))
	}
	r := results[0]
	if r.AudibleRatingOverall != 4.5 {
		t.Errorf("overall rating: got %v, want 4.5", r.AudibleRatingOverall)
	}
	if r.AudibleRatingPerformance != 4.7 {
		t.Errorf("performance rating: got %v, want 4.7", r.AudibleRatingPerformance)
	}
	if r.AudibleRatingStory != 4.3 {
		t.Errorf("story rating: got %v, want 4.3", r.AudibleRatingStory)
	}
	if r.AudibleRatingCount != 1200 {
		t.Errorf("rating count: got %d, want 1200", r.AudibleRatingCount)
	}
}

var _ MetadataSource = (*AudibleClient)(nil)

func TestProductToMetadata_CategoryLadders(t *testing.T) {
	client := NewAudibleClientWithBaseURL("http://unused")

	p := &audibleProduct{
		ASIN:  "B08G9PRS1K",
		Title: "Test Book",
		CategoryLadders: []audibleCategoryLadder{
			{
				Root: "Audible Books & Originals",
				Ladder: []audibleCategoryNode{
					{ID: "18685580011", Name: "Science Fiction & Fantasy"},
					{ID: "18685589011", Name: "Science Fiction"},
					{ID: "18685594011", Name: "Space Opera"},
				},
			},
			{
				Root: "Audible Books & Originals",
				Ladder: []audibleCategoryNode{
					{ID: "18685580011", Name: "Science Fiction & Fantasy"},
					{ID: "18685589011", Name: "Science Fiction"},
				},
			},
		},
	}

	meta := client.productToMetadata(p)

	// The genre is the top of each ladder, once.
	if meta.Genre != "Science Fiction & Fantasy" {
		t.Errorf("Genre: got %q, want the ladder top", meta.Genre)
	}

	// Expect 3 unique tags (deduplication across overlapping ladders)
	want := []string{"Science Fiction & Fantasy", "Science Fiction", "Space Opera"}
	if len(meta.CategoryTags) != len(want) {
		t.Fatalf("CategoryTags: got %d tags, want %d: %v", len(meta.CategoryTags), len(want), meta.CategoryTags)
	}
	for i, w := range want {
		if meta.CategoryTags[i] != w {
			t.Errorf("CategoryTags[%d]: got %q, want %q", i, meta.CategoryTags[i], w)
		}
	}
}

func TestProductToMetadata_NoCategoryLadders(t *testing.T) {
	client := NewAudibleClientWithBaseURL("http://unused")

	p := &audibleProduct{
		ASIN:  "B000001",
		Title: "No Genres",
	}

	meta := client.productToMetadata(p)

	if meta.CategoryTags != nil {
		t.Errorf("expected nil CategoryTags when no ladders, got: %v", meta.CategoryTags)
	}
}

// fakeAudibleCatalog answers like the real catalog API: publisher_summary, the
// full description, comes back only when the request asks for the
// product_extended_attrs response group. product_desc alone carries only the
// merchandising teaser. That is what made prod store teasers after #5323.
func fakeAudibleCatalog(t *testing.T, publisher string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := audibleProduct{ASIN: "B123", Title: "Test", MerchandisingSummary: "<p>A short teaser...</p>"}
		for _, g := range strings.Split(r.URL.Query().Get("response_groups"), ",") {
			if g == "product_extended_attrs" {
				p.PublisherSummary = publisher
			}
		}
		if strings.HasPrefix(r.URL.Path, "/catalog/products/") {
			json.MarshalWrite(w, map[string]any{"product": p})
			return
		}
		json.MarshalWrite(w, audibleCatalogResponse{Products: []audibleProduct{p}})
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestAudibleClient_EveryPathGetsFullDescription pins that every Audible
// request path asks for product_extended_attrs, so each one gets the full
// publisher summary rather than the teaser.
func TestAudibleClient_EveryPathGetsFullDescription(t *testing.T) {
	c := NewAudibleClientWithBaseURL(fakeAudibleCatalog(t, "<p>The full blurb.</p>").URL)
	ctx := context.Background()
	const want = "The full blurb."

	byTitle, err := c.SearchByTitle(ctx, "test")
	if err != nil || len(byTitle) == 0 || byTitle[0].Description != want {
		t.Errorf("SearchByTitle: %v %+v", err, byTitle)
	}
	byTA, err := c.SearchByTitleAndAuthor(ctx, "test", "someone")
	if err != nil || len(byTA) == 0 || byTA[0].Description != want {
		t.Errorf("SearchByTitleAndAuthor: %v %+v", err, byTA)
	}
	one, err := c.LookupByASIN("B123")
	if err != nil || one == nil || one.Description != want {
		t.Errorf("LookupByASIN: %v %+v", err, one)
	}
	ids, err := c.SearchIdentities(ctx, AudibleIdentityQuery{Title: "test"})
	if err != nil || len(ids) == 0 || ids[0].Description != want {
		t.Errorf("SearchIdentities: %v %+v", err, ids)
	}
	id, err := c.LookupIdentityByASIN(ctx, "B123")
	if err != nil || id == nil || id.Description != want || id.Teaser != "A short teaser..." {
		t.Errorf("LookupIdentityByASIN: %v %+v", err, id)
	}
}

// TestAudibleIdentity_NoTeaserFallback pins that an identity's Description is
// empty when Audible sends no publisher summary: the backfills write only the
// full text, never the teaser.
func TestAudibleIdentity_NoTeaserFallback(t *testing.T) {
	c := NewAudibleClientWithBaseURL(fakeAudibleCatalog(t, "").URL)
	id, err := c.LookupIdentityByASIN(context.Background(), "B123")
	if err != nil || id == nil {
		t.Fatalf("LookupIdentityByASIN: %v", err)
	}
	if id.Description != "" || id.Teaser != "A short teaser..." {
		t.Errorf("identity = %+v, want empty Description and the teaser in Teaser", id)
	}
}

func TestStripStoreLeftovers(t *testing.T) {
	cases := map[string]string{
		"Brought to you by Penguin.\n\nRincewind was the Disc's worst wizard.": "Rincewind was the Disc's worst wizard.",
		"Brought to you by Penguin. Rincewind ran.":                            "Rincewind ran.",
		"The story ends here.\n\nWatch a Video":                                "The story ends here.",
		"The story ends here. Watch the video.":                                "The story ends here.",
		"A plain description with no chrome.":                                  "A plain description with no chrome.",
		"Watch a Video":                                                        "Watch a Video",
		"He was brought to you by fate. Watch a videotape later.":              "He was brought to you by fate. Watch a videotape later.",
	}
	for in, want := range cases {
		if got := stripStoreLeftovers(in); got != want {
			t.Errorf("stripStoreLeftovers(%q) = %q, want %q", in, got, want)
		}
	}
}

// Audible lists each author separately and writes a contributor's role into
// the name. The list is kept as a list (Authors), so the apply credits each
// person on their own, and the translator is neither in Authors nor in the
// joined Author string.
func TestProductToMetadata_AuthorsListKeepsPeopleAndDropsTranslators(t *testing.T) {
	client := NewAudibleClientWithBaseURL("http://unused")
	p := &audibleProduct{
		ASIN:  "B0TEST0001",
		Title: "Test Book",
		Authors: []audiblePerson{
			{Name: "Alexey Osadchuk"},
			{Name: "Terry Maggert"},
			{Name: "Andrew Schmitt - translator"},
		},
	}
	meta := client.productToMetadata(p)
	want := []string{"Alexey Osadchuk", "Terry Maggert"}
	if len(meta.Authors) != len(want) || meta.Authors[0] != want[0] || meta.Authors[1] != want[1] {
		t.Fatalf("Authors: got %v, want %v", meta.Authors, want)
	}
	if meta.Author != "Alexey Osadchuk, Terry Maggert" {
		t.Fatalf("Author: got %q", meta.Author)
	}
}
