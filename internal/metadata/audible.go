// file: internal/metadata/audible.go
// guid: a9b8c7d6-e5f4-3a2b-1c0d-9e8f7a6b5c4d

package metadata

import (
	"context"
	json "encoding/json/v2"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/util"
)

// AudibleClient fetches audiobook metadata from Audible's undocumented catalog API.
// No authentication required. Rate limit: ~1 req/sec recommended.
type AudibleClient struct {
	httpClient *http.Client
	baseURL    string
	// otherStores is the catalogs LookupIdentityInOtherStores asks; nil means
	// audibleOtherStores for the public US catalog, and none for a mirror.
	otherStores []string
}

// audibleOtherStores is the national catalogs besides the US one that English
// audiobooks are bought from. Each store numbers the same recording on its own.
var audibleOtherStores = []string{
	"https://api.audible.co.uk/1.0", "https://api.audible.ca/1.0", "https://api.audible.com.au/1.0", "https://api.audible.de/1.0",
}

// Name returns the display name for this metadata source.
// ProviderID is the canonical id shared by config, the request-budget
// table and this client. Name() is a display string and must not be used
// as a key.
func (c *AudibleClient) ProviderID() string { return SourceIDAudible }

func (c *AudibleClient) Name() string {
	return "Audible"
}

// Audible API response types

type audibleCatalogResponse struct {
	Products    []audibleProduct `json:"products"`
	TotalResult int              `json:"total_results"`
}

type audibleProductResponse struct {
	Product audibleProduct `json:"product"`
}

type audibleProduct struct {
	ASIN          string          `json:"asin"`
	Title         string          `json:"title"`
	Subtitle      string          `json:"subtitle"`
	Authors       []audiblePerson `json:"authors"`
	Narrators     []audiblePerson `json:"narrators"`
	PublisherName string          `json:"publisher_name"`
	Language      string          `json:"language"`
	IssueDate     string          `json:"issue_date"`
	ReleaseDate   string          `json:"release_date"`
	FormatType    string          `json:"format_type"`
	// IsAdultProduct is Audible's adult-content flag (product_attrs). A
	// pointer: absent means not reported, which must not read as "not
	// explicit".
	IsAdultProduct *bool `json:"is_adult_product"`
	// PublisherSummary is the full description (HTML). MerchandisingSummary
	// is Audible's one- or two-sentence store teaser, used only as a fallback.
	// Both arrive under the product_desc response group.
	PublisherSummary     string                  `json:"publisher_summary"`
	MerchandisingSummary string                  `json:"merchandising_summary"`
	ProductImages        map[string]string       `json:"product_images"`
	Series               []audibleSeries         `json:"series"`
	ContentDeliveryType  string                  `json:"content_delivery_type"`
	RuntimeLengthMin     *int                    `json:"runtime_length_min"` // nullable in API
	Rating               *audibleRating          `json:"rating"`
	CategoryLadders      []audibleCategoryLadder `json:"category_ladders"`
	// ISBN is the AUDIOBOOK edition's ISBN. Audible returns it only under the
	// product_details response group, which audibleResponseGroups does not
	// request, so it is empty on every path except SearchIdentities.
	ISBN string `json:"isbn"`
}

type audibleRating struct {
	NumReviews              int                       `json:"num_reviews"`
	OverallDistribution     audibleRatingDistribution `json:"overall_distribution"`
	PerformanceDistribution audibleRatingDistribution `json:"performance_distribution"`
	StoryDistribution       audibleRatingDistribution `json:"story_distribution"`
}

// flexFloat64 handles Audible API responses where numeric fields arrive as
// either a JSON number (4.5) or a quoted string ("4.5"). encoding/json/v2
// is strict about type mismatches so we implement the v1-compatible interface
// (UnmarshalJSON([]byte)) which v2 also recognizes.
type flexFloat64 float64

func (f *flexFloat64) UnmarshalJSON(data []byte) error {
	if len(data) == 0 || string(data) == "null" {
		return nil
	}
	if data[0] == '"' {
		// Quoted string — strip quotes and parse the number inside
		s := string(data[1 : len(data)-1])
		if s == "" {
			return nil
		}
		n, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return fmt.Errorf("flexFloat64: cannot parse %q: %w", s, err)
		}
		*f = flexFloat64(n)
		return nil
	}
	n, err := strconv.ParseFloat(string(data), 64)
	if err != nil {
		return fmt.Errorf("flexFloat64: cannot parse number %q: %w", data, err)
	}
	*f = flexFloat64(n)
	return nil
}

type audibleRatingDistribution struct {
	DisplayAverageRating flexFloat64 `json:"display_average_rating"`
	NumRatings           int         `json:"num_ratings"`
}

type audiblePerson struct {
	ASIN string `json:"asin"`
	Name string `json:"name"`
}

type audibleSeries struct {
	ASIN     string `json:"asin"`
	Title    string `json:"title"`
	Sequence string `json:"sequence"`
}

type audibleCategoryNode struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type audibleCategoryLadder struct {
	Ladder []audibleCategoryNode `json:"ladder"`
	Root   string                `json:"root"`
}

// product_extended_attrs is the group that carries publisher_summary, the
// full description. product_desc alone returns only merchandising_summary, the
// short store teaser, so without it every description fell back to the teaser.
const audibleResponseGroups = "product_desc,product_extended_attrs,contributors,media,product_attrs,series,rating,category_ladders"

// SearchByTitle searches Audible's catalog by title.
func (c *AudibleClient) SearchByTitle(ctx context.Context, title string) ([]BookMetadata, error) {
	searchURL := fmt.Sprintf("%s/catalog/products?title=%s&num_results=10&products_sort_by=Relevance&response_groups=%s",
		c.baseURL, url.QueryEscape(title), audibleResponseGroups)
	return c.searchCatalog(ctx, searchURL)
}

// SearchByTitleAndAuthor searches Audible's catalog by title and author.
func (c *AudibleClient) SearchByTitleAndAuthor(ctx context.Context, title, author string) ([]BookMetadata, error) {
	searchURL := fmt.Sprintf("%s/catalog/products?title=%s&author=%s&num_results=10&products_sort_by=Relevance&response_groups=%s",
		c.baseURL, url.QueryEscape(title), url.QueryEscape(author), audibleResponseGroups)
	return c.searchCatalog(ctx, searchURL)
}

// LookupByASIN fetches a product directly by ASIN.
func (c *AudibleClient) LookupByASIN(asin string) (*BookMetadata, error) {
	productURL := fmt.Sprintf("%s/catalog/products/%s?response_groups=%s",
		c.baseURL, url.PathEscape(asin), audibleResponseGroups)

	req, err := http.NewRequest("GET", productURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create Audible request: %w", err)
	}
	req.Header.Set("User-Agent", "Audible/3.0")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to query Audible API: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("ASIN %s: %w", asin, StatusError(SourceIDAudible, resp))
	}

	var result audibleProductResponse
	if err := json.UnmarshalRead(resp.Body, &result); err != nil {
		return nil, fmt.Errorf("failed to decode Audible response: %w", err)
	}

	if result.Product.Title == "" {
		return nil, fmt.Errorf("audible returned empty product for ASIN %s: %w", asin, ErrASINNotFound)
	}

	meta := c.productToMetadata(&result.Product)
	return &meta, nil
}

func (c *AudibleClient) searchCatalog(ctx context.Context, searchURL string) ([]BookMetadata, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, searchURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create Audible request: %w", err)
	}
	req.Header.Set("User-Agent", "Audible/3.0")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to query Audible API: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, StatusError(SourceIDAudible, resp)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read Audible response: %w", err)
	}
	var catalog audibleCatalogResponse
	if err := json.Unmarshal(body, &catalog); err != nil {
		return nil, fmt.Errorf("failed to decode Audible response: %w", err)
	}

	// Demote the per-query result-count line. With background batchers
	// running it floods logs and the count alone is meaningless without
	// the query string the caller used. Callers that care about the
	// count log it themselves with the query context.
	if len(catalog.Products) == 0 {
		slog.Debug("audible searchCatalog returned 0 products for", "searchURL", searchURL)
	} else {
		slog.Debug("audible searchCatalog returned products for", "count", len(catalog.Products), "searchURL", searchURL)
	}

	results := make([]BookMetadata, 0, len(catalog.Products))
	for _, p := range catalog.Products {
		results = append(results, c.productToMetadata(&p))
	}
	return results, nil
}

func (c *AudibleClient) productToMetadata(p *audibleProduct) BookMetadata {
	meta := BookMetadata{
		Title:     p.Title,
		Publisher: p.PublisherName,
		Language:  p.Language,
		ASIN:      p.ASIN,
	}

	meta.Description = audibleDescription(p)

	// Authors: Audible lists each person separately and writes a contributor's
	// role into the name ("Andrew Schmitt - translator"). Keep the list as a
	// list (Authors) so the apply credits each author on their own: joining it
	// into one string left the apply to split it again, and its splitter only
	// splits into authors that already exist, so "J.N. Chaney, Terry Maggert"
	// and "Alexey Osadchuk, Andrew Schmitt - translator" were stored as single
	// combined authors. Translators, editors and the like are not authors
	// (PartitionCredits drops them, as every other provider does).
	authorNames := make([]string, 0, len(p.Authors))
	for _, a := range p.Authors {
		authorNames = append(authorNames, a.Name)
	}
	if authors, _ := PartitionCredits(authorNames); len(authors) > 0 {
		meta.Authors = authors
		meta.Author = strings.Join(authors, ", ")
		credits := make([]Contributor, 0, len(p.Authors))
		for _, a := range p.Authors {
			credits = append(credits, Contributor{Name: a.Name, ASIN: a.ASIN})
		}
		meta.AuthorASINs = AuthorASINsByName(credits)
	}

	// Narrators
	narratorNames := make([]string, 0, len(p.Narrators))
	for _, n := range p.Narrators {
		narratorNames = append(narratorNames, n.Name)
	}
	if len(narratorNames) > 0 {
		meta.Narrator = strings.Join(narratorNames, ", ")
	}

	// Year from issue_date or release_date — this is the AUDIOBOOK release year,
	// not the work's original print year. Flag it so apply routes it to
	// Book.AudiobookReleaseYear (never PrintYear).
	meta.PublishYear = releaseYear(p)
	meta.PublishYearIsAudiobookRelease = true

	// Cover image — prefer largest available
	meta.CoverURL = largestCover(p)

	// Series
	if len(p.Series) > 0 {
		meta.Series = p.Series[0].Title
		meta.SeriesPosition = p.Series[0].Sequence
	}

	// Format: abridged vs unabridged is a strong edition-identity signal (they are
	// different runtimes and chapter sets). Tri-state: only the two known values
	// set Abridged; anything else leaves it nil (unknown).
	switch strings.ToLower(strings.TrimSpace(p.FormatType)) {
	case "abridged":
		abridged := true
		meta.Abridged = &abridged
	case "unabridged":
		unabridged := false
		meta.Abridged = &unabridged
	}
	if p.IsAdultProduct != nil {
		explicit := *p.IsAdultProduct
		meta.Explicit = &explicit
	}
	if p.Subtitle != "" {
		meta.Subtitle = p.Subtitle
	}

	// Runtime: Audible returns minutes; BookMetadata stores seconds.
	if p.RuntimeLengthMin != nil && *p.RuntimeLengthMin > 0 {
		meta.DurationSec = *p.RuntimeLengthMin * 60
	}

	// Ratings: overall, narrator performance, story quality.
	if p.Rating != nil {
		meta.AudibleRatingOverall = float64(p.Rating.OverallDistribution.DisplayAverageRating)
		meta.AudibleRatingPerformance = float64(p.Rating.PerformanceDistribution.DisplayAverageRating)
		meta.AudibleRatingStory = float64(p.Rating.StoryDistribution.DisplayAverageRating)
		meta.AudibleRatingCount = p.Rating.OverallDistribution.NumRatings
		meta.AudibleNumReviews = p.Rating.NumReviews
	}

	// Genre: the top of each category ladder ("Science Fiction & Fantasy"),
	// the level Audiobookshelf's own Audible match reports as genres. Until
	// 2026-12-16 Audible set no genre at all, so Audiobookshelf showed none
	// for 34,152 of 34,166 books.
	meta.Genre = util.JoinGenres(audibleGenres(p))

	// Category ladders: collect all node names from all ladders, deduplicate.
	// Each ladder is a path from broad to specific (e.g. "Science Fiction" →
	// "Space Opera"). The Root field is a navigation bucket, not a genre — skip it.
	if len(p.CategoryLadders) > 0 {
		seen := map[string]struct{}{}
		tags := make([]string, 0)
		for _, ladder := range p.CategoryLadders {
			for _, node := range ladder.Ladder {
				name := strings.TrimSpace(node.Name)
				if name == "" {
					continue
				}
				if _, ok := seen[name]; !ok {
					seen[name] = struct{}{}
					tags = append(tags, name)
				}
			}
		}
		if len(tags) > 0 {
			meta.CategoryTags = tags
		}
	}

	return meta
}

// releaseYear is the audiobook's release year, from issue_date or else
// release_date; 0 when neither carries one.
func releaseYear(p *audibleProduct) int {
	date := p.IssueDate
	if date == "" {
		date = p.ReleaseDate
	}
	if len(date) < 4 {
		return 0
	}
	year, err := strconv.Atoi(date[:4])
	if err != nil {
		return 0
	}
	return year
}

// audibleGenres is the first node of every category ladder, in order and
// without repeats: Audible's top-level genres for the product.
func audibleGenres(p *audibleProduct) []string {
	var out []string
	seen := map[string]bool{}
	for _, ladder := range p.CategoryLadders {
		if len(ladder.Ladder) == 0 {
			continue
		}
		name := strings.TrimSpace(ladder.Ladder[0].Name)
		if name == "" || seen[strings.ToLower(name)] {
			continue
		}
		seen[strings.ToLower(name)] = true
		out = append(out, name)
	}
	return out
}

// audibleIdentityResponseGroups is what SearchIdentities requests: exactly the
// groups that carry identity (title/subtitle, authors, runtime/format, series,
// and product_details for the audiobook ISBN). It is separate from
// audibleResponseGroups on purpose -- adding product_details there would make
// every metadata fetch start carrying an audiobook ISBN into the apply path.
// product_extended_attrs is here for publisher_summary (see audibleResponseGroups),
// category_ladders for the genres the genre backfill writes, media for the
// product images audible-fill takes covers from.
const audibleIdentityResponseGroups = "product_desc,product_extended_attrs,contributors,media,product_attrs,series,product_details,category_ladders"

// AudibleIdentityQuery is one catalog search. Title/Author map to Audible's
// title= and author= filters; Keywords maps to keywords= (an audiobook ISBN
// there returns that product). Empty fields are omitted. NumResults <= 0 means
// 20; Audible caps it at 50.
type AudibleIdentityQuery struct {
	Title      string
	Author     string
	Keywords   string
	NumResults int
}

// AudibleSeriesRef is one series membership of a catalog product.
type AudibleSeriesRef struct {
	Title    string
	Sequence string
}

// AudibleIdentity is the identity-relevant view of one catalog product: every
// author (not a joined string), every series membership, the runtime, the
// format and the audiobook ISBN.
type AudibleIdentity struct {
	ASIN       string
	Title      string
	Subtitle   string
	Authors    []string
	Series     []AudibleSeriesRef
	RuntimeMin int
	FormatType string
	ISBN       string
	// Description is the product's full description (the publisher summary)
	// as plain text, and empty when Audible sends none: it never falls back to
	// the teaser, so the description backfill and the ASIN backfill never
	// write a teaser over stored text. Teaser is the merchandising summary
	// as plain text: the short blurb descriptions were filled from before
	// they used the publisher summary.
	Description string
	Teaser      string
	// Genres is the top of every category ladder ("Science Fiction &
	// Fantasy"), in order and without repeats (audibleGenres).
	Genres []string
	// Explicit is Audible's adult-content flag (is_adult_product, in
	// product_attrs); nil when Audible did not say.
	Explicit *bool
	// CoverURL is the largest product image (media group); empty when Audible
	// lists none.
	CoverURL string
	// The rest of what a fill writes (metafetch.audible-fill), each empty when
	// Audible does not say. ReleaseYear is the audiobook's, not the work's.
	Narrators   []string
	Publisher   string
	Language    string
	ReleaseYear int
}

// SearchIdentities runs one catalog search and returns identity views of the
// products. It goes through the same providerhttp client (and therefore the
// same per-provider token bucket) as every other Audible call.
func (c *AudibleClient) SearchIdentities(ctx context.Context, q AudibleIdentityQuery) ([]AudibleIdentity, error) {
	n := q.NumResults
	if n <= 0 {
		n = 20
	}
	if n > 50 {
		n = 50
	}
	v := url.Values{}
	if q.Title != "" {
		v.Set("title", q.Title)
	}
	if q.Author != "" {
		v.Set("author", q.Author)
	}
	if q.Keywords != "" {
		v.Set("keywords", q.Keywords)
	}
	if len(v) == 0 {
		return nil, fmt.Errorf("audible identity search: empty query")
	}
	v.Set("num_results", strconv.Itoa(n))
	v.Set("products_sort_by", "Relevance")
	v.Set("response_groups", audibleIdentityResponseGroups)
	searchURL := c.baseURL + "/catalog/products?" + v.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, searchURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create Audible request: %w", err)
	}
	req.Header.Set("User-Agent", "Audible/3.0")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to query Audible API: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, StatusError(SourceIDAudible, resp)
	}
	var catalog audibleCatalogResponse
	if err := json.UnmarshalRead(resp.Body, &catalog); err != nil {
		return nil, fmt.Errorf("failed to decode Audible response: %w", err)
	}
	out := make([]AudibleIdentity, 0, len(catalog.Products))
	for i := range catalog.Products {
		out = append(out, productToIdentity(&catalog.Products[i]))
	}
	return out, nil
}

// LookupIdentityByASIN fetches one product by ASIN with the identity response
// groups, so the result carries the audiobook ISBN (product_details), which
// LookupByASIN does not request. It goes through the same providerhttp client
// and token bucket as every other Audible call. A product Audible does not
// carry (404, or a 200 with an empty product) is (nil, nil); any other non-200
// is an error, so a throttle is never mistaken for "no such product".
func (c *AudibleClient) LookupIdentityByASIN(ctx context.Context, asin string) (*AudibleIdentity, error) {
	asin = strings.TrimSpace(asin)
	if asin == "" {
		return nil, fmt.Errorf("audible identity lookup: empty asin")
	}
	productURL := fmt.Sprintf("%s/catalog/products/%s?response_groups=%s",
		c.baseURL, url.PathEscape(asin), url.QueryEscape(audibleIdentityResponseGroups))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, productURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create Audible request: %w", err)
	}
	req.Header.Set("User-Agent", "Audible/3.0")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to query Audible API: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("ASIN %s: %w", asin, StatusError(SourceIDAudible, resp))
	}
	var result audibleProductResponse
	if err := json.UnmarshalRead(resp.Body, &result); err != nil {
		return nil, fmt.Errorf("failed to decode Audible response: %w", err)
	}
	if result.Product.Title == "" {
		return nil, nil
	}
	id := productToIdentity(&result.Product)
	return &id, nil
}

// LookupIdentityInOtherStores is LookupIdentityByASIN over the other national
// stores, in order, until one carries exactly that ASIN; nil when none does.
// Ask it only about an ASIN the US store does not carry.
func (c *AudibleClient) LookupIdentityInOtherStores(ctx context.Context, asin string) (*AudibleIdentity, error) {
	stores := c.otherStores
	if stores == nil && c.baseURL == DefaultAudibleBaseURL {
		stores = audibleOtherStores
	}
	for _, base := range stores {
		store := AudibleClient{httpClient: c.httpClient, baseURL: base}
		id, err := store.LookupIdentityByASIN(ctx, asin)
		if err != nil {
			return nil, err
		}
		if id != nil && strings.EqualFold(id.ASIN, strings.TrimSpace(asin)) {
			return id, nil
		}
	}
	return nil, nil
}

// largestCover is the largest cover image the product lists, or "".
func largestCover(p *audibleProduct) string {
	for _, size := range []string{"500", "252", "128"} {
		if imgURL := p.ProductImages[size]; imgURL != "" {
			return imgURL
		}
	}
	return ""
}

// productToIdentity is the identity view of one catalog product.
func productToIdentity(p *audibleProduct) AudibleIdentity {
	id := AudibleIdentity{
		ASIN:        strings.TrimSpace(p.ASIN),
		Title:       p.Title,
		Subtitle:    p.Subtitle,
		FormatType:  p.FormatType,
		ISBN:        strings.TrimSpace(p.ISBN),
		Description: stripStoreLeftovers(htmlToPlainText(p.PublisherSummary)),
		Teaser:      htmlToPlainText(p.MerchandisingSummary),
	}
	if p.IsAdultProduct != nil {
		v := *p.IsAdultProduct
		id.Explicit = &v
	}
	for _, a := range p.Authors {
		if name := strings.TrimSpace(a.Name); name != "" {
			id.Authors = append(id.Authors, name)
		}
	}
	for _, s := range p.Series {
		id.Series = append(id.Series, AudibleSeriesRef{Title: s.Title, Sequence: s.Sequence})
	}
	if p.RuntimeLengthMin != nil {
		id.RuntimeMin = *p.RuntimeLengthMin
	}
	id.Genres = audibleGenres(p)
	id.CoverURL = largestCover(p)
	for _, n := range p.Narrators {
		if name := strings.TrimSpace(n.Name); name != "" {
			id.Narrators = append(id.Narrators, name)
		}
	}
	id.Publisher = strings.TrimSpace(p.PublisherName)
	id.Language = strings.TrimSpace(p.Language)
	id.ReleaseYear = releaseYear(p)
	return id
}

// audibleDescription is the full publisher summary as plain text, falling back
// to the short merchandising teaser only when the summary is empty. Reading
// the teaser alone is why descriptions looked cut off in Audiobookshelf.
func audibleDescription(p *audibleProduct) string {
	summary := p.PublisherSummary
	if strings.TrimSpace(summary) == "" {
		summary = p.MerchandisingSummary
	}
	return stripStoreLeftovers(htmlToPlainText(summary))
}

var (
	storeLeadIn   = regexp.MustCompile(`^Brought to you by [^.\n]{1,60}\.\s*`)
	storeTrailers = regexp.MustCompile(`(?i)\s*\bWatch (a|the) video\.?\s*$`)
)

// stripStoreLeftovers removes Audible store chrome that some publisher
// summaries carry: a leading "Brought to you by Penguin." credit and a
// trailing "Watch a Video" link label. Neither is part of the book's
// description. Text that is nothing but chrome is left alone.
func stripStoreLeftovers(s string) string {
	out := storeTrailers.ReplaceAllString(storeLeadIn.ReplaceAllString(s, ""), "")
	if strings.TrimSpace(out) == "" {
		return s
	}
	return strings.TrimSpace(out)
}

var (
	htmlParagraphBreak = regexp.MustCompile(`(?i)</p\s*>|<br\s*/?>|</li\s*>|</h[1-6]\s*>|</div\s*>`)
	htmlTag            = regexp.MustCompile(`<[^>]*>`)
	horizontalSpace    = regexp.MustCompile(`[ \t\x{00a0}]+`)
	blankLines         = regexp.MustCompile(`\s*\n\s*`)
)

// htmlToPlainText turns Audible's HTML summary into plain text: block ends
// become paragraph breaks, other tags are dropped, entities are decoded and
// whitespace is collapsed, so paragraphs survive instead of running together.
func htmlToPlainText(s string) string {
	s = htmlParagraphBreak.ReplaceAllString(s, "\n")
	s = htmlTag.ReplaceAllString(s, "")
	s = html.UnescapeString(s)
	s = horizontalSpace.ReplaceAllString(s, " ")
	s = strings.TrimSpace(s)
	return blankLines.ReplaceAllString(s, "\n\n")
}
