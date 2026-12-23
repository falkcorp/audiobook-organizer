// file: internal/metadata/wikipedia.go
// guid: c3d4e5f6-a7b8-9c0d-1e2f-3a4b5c6d7e8f

package metadata

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"net/http"
	"net/url"
)

// WikipediaClient fetches metadata from the MediaWiki API and Wikidata.
// It serves as a last-resort metadata source for obscure titles.
type WikipediaClient struct {
	httpClient  *http.Client
	baseURL     string
	wikidataURL string
}

// Name returns the display name for this metadata source.
// ProviderID is the canonical id shared by config, the request-budget
// table and this client. Name() is a display string and must not be used
// as a key.
func (c *WikipediaClient) ProviderID() string { return SourceIDWikipedia }

func (c *WikipediaClient) Name() string {
	return "Wikipedia"
}

// mediawikiSearchResponse represents the MediaWiki API search response.
type mediawikiSearchResponse struct {
	Query struct {
		Search []mediawikiSearchResult `json:"search"`
	} `json:"query"`
}

type mediawikiSearchResult struct {
	Title   string `json:"title"`
	Snippet string `json:"snippet"`
	PageID  int    `json:"pageid"`
}

// wikidataSearchResponse represents the Wikidata entity search response.
type wikidataSearchResponse struct {
	Search []wikidataSearchResult `json:"search"`
}

type wikidataSearchResult struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description"`
}

// wikidataEntityResponse represents a Wikidata entity response.
type wikidataEntityResponse struct {
	Entities map[string]wikidataEntity `json:"entities"`
}

type wikidataEntity struct {
	Claims map[string][]wikidataClaim `json:"claims"`
}

type wikidataClaim struct {
	MainSnak wikidataSnak `json:"mainsnak"`
}

type wikidataSnak struct {
	DataValue *wikidataDataValue `json:"datavalue"`
}

type wikidataDataValue struct {
	Type  string         `json:"type"`
	Value jsontext.Value `json:"value"`
}

type wikidataTimeValue struct {
	Time string `json:"time"`
}

// SearchByTitle searches Wikipedia by title, appending "audiobook OR novel" to improve results.
func (c *WikipediaClient) SearchByTitle(ctx context.Context, title string) ([]BookMetadata, error) {
	query := title + " audiobook OR novel"
	return c.search(ctx, query)
}

// SearchByTitleAndAuthor searches Wikipedia by title and author.
func (c *WikipediaClient) SearchByTitleAndAuthor(ctx context.Context, title, author string) ([]BookMetadata, error) {
	query := title + " " + author
	return c.search(ctx, query)
}

func (c *WikipediaClient) search(ctx context.Context, query string) ([]BookMetadata, error) {
	searchURL := fmt.Sprintf("%s?action=query&list=search&srsearch=%s&format=json&srlimit=5",
		c.baseURL, url.QueryEscape(query))

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, searchURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to search Wikipedia: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, StatusError(SourceIDWikipedia, resp)
	}

	var mwResp mediawikiSearchResponse
	if err := json.UnmarshalRead(resp.Body, &mwResp); err != nil {
		return nil, fmt.Errorf("failed to decode Wikipedia response: %w", err)
	}

	results := make([]BookMetadata, 0, len(mwResp.Query.Search))
	for _, item := range mwResp.Query.Search {
		meta := BookMetadata{
			Title: item.Title,
		}

		// Wikidata enrichment. A failed call fails the whole search: title-only
		// hits returned with a nil error would be cached as complete answers, and
		// a block would read as "Wikipedia knows nothing more".
		if err := c.enrichFromWikidata(ctx, &meta, item.Title); err != nil {
			return nil, fmt.Errorf("enrich Wikipedia result: %w", err)
		}

		results = append(results, meta)
	}
	return results, nil
}

// getWikidata GETs u and decodes the JSON answer into out. found is false, with
// a nil error, only when Wikidata says it has no such item (IsNotFound). Every
// other failure -- a non-200, a transport error or the gate refusing the call,
// an undecodable body -- is an error.
func (c *WikipediaClient) getWikidata(ctx context.Context, u string, out any) (found bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return false, fmt.Errorf("create request: %w", err)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		se := StatusError(SourceIDWikipedia, resp)
		if IsNotFound(se) {
			return false, nil
		}
		return false, se
	}
	if err := json.UnmarshalRead(resp.Body, out); err != nil {
		return false, fmt.Errorf("decode response: %w", err)
	}
	return true, nil
}

// enrichFromWikidata finds a Wikidata entity for the given title and extracts
// author (P50), publication date (P577), and ISBN-13 (P212). No entity, or a
// missing claim, is nothing to add and returns nil; a failed call returns its
// error.
func (c *WikipediaClient) enrichFromWikidata(ctx context.Context, meta *BookMetadata, title string) error {
	// Search for entity
	searchURL := fmt.Sprintf("%s?action=wbsearchentities&search=%s&language=en&format=json&limit=1",
		c.wikidataURL, url.QueryEscape(title))

	var wdSearch wikidataSearchResponse
	found, err := c.getWikidata(ctx, searchURL, &wdSearch)
	if err != nil {
		return fmt.Errorf("wikidata entity search: %w", err)
	}
	if !found || len(wdSearch.Search) == 0 {
		return nil
	}

	entityID := wdSearch.Search[0].ID

	// Fetch entity claims
	entityURL := fmt.Sprintf("%s?action=wbgetentities&ids=%s&props=claims&format=json",
		c.wikidataURL, entityID)

	var entityResp wikidataEntityResponse
	found, err = c.getWikidata(ctx, entityURL, &entityResp)
	if err != nil {
		return fmt.Errorf("wikidata claims for %s: %w", entityID, err)
	}
	if !found {
		return nil
	}

	entity, ok := entityResp.Entities[entityID]
	if !ok {
		return nil
	}

	// P50 = author
	if claims, ok := entity.Claims["P50"]; ok && len(claims) > 0 {
		if claims[0].MainSnak.DataValue != nil && claims[0].MainSnak.DataValue.Type == "wikibase-entityid" {
			var val struct {
				ID string `json:"id"`
			}
			if json.Unmarshal(claims[0].MainSnak.DataValue.Value, &val) == nil && val.ID != "" {
				// Resolve author entity label
				label, err := c.resolveEntityLabel(ctx, val.ID)
				if err != nil {
					return err
				}
				if label != "" {
					meta.Author = label
				}
			}
		}
	}

	// P577 = publication date
	if claims, ok := entity.Claims["P577"]; ok && len(claims) > 0 {
		if claims[0].MainSnak.DataValue != nil && claims[0].MainSnak.DataValue.Type == "time" {
			var tv wikidataTimeValue
			if json.Unmarshal(claims[0].MainSnak.DataValue.Value, &tv) == nil && len(tv.Time) >= 5 {
				// Time format: "+YYYY-MM-DDT00:00:00Z"
				fmt.Sscanf(tv.Time[1:5], "%d", &meta.PublishYear)
			}
		}
	}

	// P212 = ISBN-13
	if claims, ok := entity.Claims["P212"]; ok && len(claims) > 0 {
		if claims[0].MainSnak.DataValue != nil && claims[0].MainSnak.DataValue.Type == "string" {
			var isbn string
			if json.Unmarshal(claims[0].MainSnak.DataValue.Value, &isbn) == nil {
				meta.ISBN = isbn
			}
		}
	}
	return nil
}

// resolveEntityLabel fetches the English label for a Wikidata entity ID. An
// entity with no English label is "" with a nil error.
func (c *WikipediaClient) resolveEntityLabel(ctx context.Context, entityID string) (string, error) {
	labelURL := fmt.Sprintf("%s?action=wbgetentities&ids=%s&props=labels&languages=en&format=json",
		c.wikidataURL, entityID)

	var result struct {
		Entities map[string]struct {
			Labels map[string]struct {
				Value string `json:"value"`
			} `json:"labels"`
		} `json:"entities"`
	}
	found, err := c.getWikidata(ctx, labelURL, &result)
	if err != nil {
		return "", fmt.Errorf("wikidata label for %s: %w", entityID, err)
	}
	if !found {
		return "", nil
	}

	if entity, ok := result.Entities[entityID]; ok {
		if label, ok := entity.Labels["en"]; ok {
			return label.Value, nil
		}
	}
	return "", nil
}
