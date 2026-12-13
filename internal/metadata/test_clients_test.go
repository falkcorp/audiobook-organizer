// file: internal/metadata/test_clients_test.go
// guid: 7c1e5b90-3a42-4d6f-9b8e-2f0a6d4c1e73

package metadata

import (
	"net/http"
	"strings"
	"time"
)

// The production clients are built by the books metadata adapters over each
// instance's gated HTTP client (adapter_clients.go). Tests that point a client
// at an httptest server, or need one with HEAD's defaults, build it here over a
// plain client: the gate is core's and is tested there.

func testHTTPClient() *http.Client { return &http.Client{Timeout: 30 * time.Second} }

func NewAudibleClient() *AudibleClient {
	return NewAudibleClientFrom(testHTTPClient(), resolveBaseURL(SourceIDAudible, DefaultAudibleBaseURL))
}

func NewAudibleClientWithBaseURL(baseURL string) *AudibleClient {
	return NewAudibleClientFrom(testHTTPClient(), baseURL)
}

func NewAudnexusClient() *AudnexusClient {
	return NewAudnexusClientFrom(testHTTPClient(), resolveBaseURL(SourceIDAudnexus, DefaultAudnexusBaseURL))
}

func NewGoogleBooksClient(apiKey string) *GoogleBooksClient {
	return NewGoogleBooksClientFrom(testHTTPClient(), resolveBaseURL(SourceIDGoogleBooks, DefaultGoogleBooksBaseURL), apiKey)
}

func NewGoogleBooksClientWithBaseURL(baseURL string) *GoogleBooksClient {
	return NewGoogleBooksClientFrom(testHTTPClient(), baseURL, "")
}

func NewHardcoverClient(apiToken string) *HardcoverClient {
	return NewHardcoverClientFrom(testHTTPClient(), apiToken)
}

func NewOpenLibraryClient() *OpenLibraryClient {
	return NewOpenLibraryClientFrom(testHTTPClient(), resolveBaseURL(SourceIDOpenLibrary, DefaultOpenLibraryBaseURL))
}

func NewOpenLibraryClientWithBaseURL(baseURL string) *OpenLibraryClient {
	return NewOpenLibraryClientFrom(testHTTPClient(), baseURL)
}

func NewWikipediaClient() *WikipediaClient { return NewWikipediaClientFrom(testHTTPClient()) }

func newAudnexusTestClient(baseURL string) *AudnexusClient {
	return &AudnexusClient{httpClient: testHTTPClient(), baseURL: strings.TrimRight(baseURL, "/")}
}

func newHardcoverTestClient(baseURL, apiToken string) *HardcoverClient {
	return &HardcoverClient{httpClient: testHTTPClient(), baseURL: strings.TrimRight(baseURL, "/"), apiToken: apiToken}
}

func newWikipediaTestClient(baseURL, wikidataURL string) *WikipediaClient {
	return &WikipediaClient{
		httpClient:  testHTTPClient(),
		baseURL:     strings.TrimRight(baseURL, "/"),
		wikidataURL: strings.TrimRight(wikidataURL, "/"),
	}
}

// resolveBaseURL (test-only since the F7-09 flip: production clients take
// the instance's base_url from their adapter) returns the configured BaseURL override for the given
// metadata provider ID (the instance's base_url setting), falling back to
// fallback when unset.
func resolveBaseURL(providerID, fallback string) string {
	for _, s := range Sources() {
		if s.ID == providerID && s.BaseURL != "" {
			return s.BaseURL
		}
	}
	return fallback
}
