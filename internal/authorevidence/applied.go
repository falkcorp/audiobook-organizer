// file: internal/authorevidence/applied.go
// guid: 7ebb2d82-d695-4694-8161-0eadff859a9c

// Package authorevidence reads what a book's own metadata proves about its
// authors. The fixers that must choose between authors (the combined-author
// fixer, author-id-repair, resolve-author-conflicts) share it, so "which author
// wins" has one definition: docs/agent-tasks/author-index/README.md.
package authorevidence

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
)

// Listed is one author of a provider's author list.
type Listed struct {
	Name string
	// ASIN is the Audible author id, upper case; "" when the provider gave none.
	ASIN string
}

// AppliedAuthors is the author list of the metadata applied to a book.
type AppliedAuthors struct {
	Authors []Listed
	// Source says where the list was read, for a row's evidence line.
	Source string
	// Audible: the list is Audible's own. Other providers list narrators and
	// translators as authors (prod 2026-12-22: Open Library, two narrators).
	Audible bool
	// Missing says why there is no list; "" when Authors is not empty.
	Missing string
}

// changeHistoryReader and candidateCacheReader are the optional reads Applied
// makes, resolved through database.AsCapability so a decorated store answers.
type changeHistoryReader interface {
	GetBookChangeHistory(bookID string, limit int) ([]database.MetadataChangeRecord, error)
}

type candidateCacheReader interface {
	GetMetadataCache(bookID string) (*database.MetadataCandidateCache, error)
}

const historyLimit = 1 << 30

// Audible catalog entries are filed under this provider and marketplace.
const (
	catalogProvider    = "audible"
	catalogMarketplace = "us"
)

// Applied returns the author list of the metadata that was applied to book, or
// says in Missing why it is no evidence. A list counts only when all hold:
//
//   - the book carries a metadata source and an ASIN, and nobody marked it
//     "no match";
//   - its change history holds an apply that still stands (not undone).
//
// The list itself is the provider's for that exact ASIN: the local Audible
// catalog entry, else the cached candidate of the same ASIN. A cached
// candidate with any other ASIN was never applied, so it proves nothing.
func Applied(store any, book *database.Book) (AppliedAuthors, error) {
	missing := func(why string) (AppliedAuthors, error) { return AppliedAuthors{Missing: why}, nil }
	if strings.TrimSpace(deref(book.MetadataSource)) == "" {
		return missing("the book has no applied metadata")
	}
	asin := strings.ToUpper(strings.TrimSpace(deref(book.ASIN)))
	if asin == "" {
		return missing("the book's applied metadata has no ASIN")
	}
	if deref(book.MetadataReviewStatus) == "no_match" {
		return missing("the book is marked as having no match")
	}
	why, err := applyStands(store, book.ID)
	if err != nil || why != "" {
		return AppliedAuthors{Missing: why}, err
	}
	credits, source, err := listedCredits(store, book.ID, asin)
	if err != nil {
		return AppliedAuthors{}, err
	}
	names := make([]string, len(credits))
	for i := range credits {
		names[i] = credits[i].Name
	}
	authors, _ := metadata.PartitionCredits(names)
	if len(authors) == 0 {
		return missing(fmt.Sprintf("no author list is stored for the applied ASIN %s", asin))
	}
	asins := metadata.AuthorASINsByName(credits)
	out := AppliedAuthors{Source: source, Audible: strings.Contains(source, "Audible")}
	for _, n := range authors {
		out.Authors = append(out.Authors, Listed{Name: n, ASIN: asins[n]})
	}
	return out, nil
}

// applyStands returns "" when a metadata apply on the book has not been undone,
// else what is wrong. An undo of a whole apply carries its batch id; a
// single-field undo carries none and counts when it took back the author.
func applyStands(store any, bookID string) (string, error) {
	hs, ok := database.AsCapability[changeHistoryReader](store)
	if !ok {
		return "the store keeps no metadata change history", nil
	}
	recs, err := hs.GetBookChangeHistory(bookID, historyLimit)
	if err != nil {
		return "", fmt.Errorf("read change history of %s: %w", bookID, err)
	}
	undone := map[string]bool{}
	var authorUndo time.Time
	for i := range recs {
		if recs[i].ChangeType != "undo" {
			continue
		}
		if recs[i].BatchID != "" {
			undone[recs[i].BatchID] = true
		} else if recs[i].Field == database.HistoryFieldAuthor && recs[i].ChangedAt.After(authorUndo) {
			authorUndo = recs[i].ChangedAt
		}
	}
	applied := false
	for i := range recs {
		r := &recs[i]
		src := strings.ToLower(strings.TrimSpace(r.Source))
		// "fetched" with no source is the field-state service's row, not an apply.
		if r.ChangeType != "fetched" || src == "" || src == "manual" || strings.HasPrefix(src, "ai ") {
			continue
		}
		applied = true
		if !undone[r.BatchID] && r.ChangedAt.After(authorUndo) {
			return "", nil
		}
	}
	if applied {
		return "the applied metadata was undone", nil
	}
	return "the change history holds no metadata apply", nil
}

// listedCredits is the provider's credit list for asin and where it was read.
func listedCredits(store any, bookID, asin string) ([]metadata.Contributor, string, error) {
	if cs := database.NewCatalogStoreFromStore(store); cs != nil {
		e, err := cs.GetEntryByProviderID(catalogProvider, catalogMarketplace, asin)
		if err != nil && !errors.Is(err, database.ErrCatalogEntryNotFound) {
			return nil, "", fmt.Errorf("read catalog entry %s: %w", asin, err)
		}
		if err == nil && e != nil && len(e.Authors) > 0 {
			out := make([]metadata.Contributor, len(e.Authors))
			for i, a := range e.Authors {
				out[i] = metadata.Contributor{Name: a.Name, ASIN: a.ProviderAuthorID}
			}
			return out, "the Audible catalog entry of " + asin, nil
		}
	}
	cr, ok := database.AsCapability[candidateCacheReader](store)
	if !ok {
		return nil, "", nil
	}
	cache, err := cr.GetMetadataCache(bookID)
	if err != nil {
		return nil, "", fmt.Errorf("read metadata candidates of %s: %w", bookID, err)
	}
	if cache == nil {
		return nil, "", nil
	}
	for _, raw := range cache.Candidates {
		// The fields of metafetch.MetadataCandidate this needs; the store keeps
		// the element type opaque.
		var c struct {
			ASIN        string            `json:"asin"`
			Source      string            `json:"source"`
			Authors     []string          `json:"authors"`
			AuthorASINs map[string]string `json:"author_asins"`
		}
		if json.Unmarshal(raw, &c) != nil || !strings.EqualFold(strings.TrimSpace(c.ASIN), asin) || len(c.Authors) == 0 {
			continue
		}
		out := make([]metadata.Contributor, len(c.Authors))
		for i, n := range c.Authors {
			out[i] = metadata.Contributor{Name: n, ASIN: c.AuthorASINs[n]}
		}
		return out, fmt.Sprintf("the applied %s match %s", c.Source, asin), nil
	}
	return nil, "", nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
