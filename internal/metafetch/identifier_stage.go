// file: internal/metafetch/identifier_stage.go
// guid: 2a7c9e41-6b3d-4f85-9c10-8e4d5b2f7a63

package metafetch

// The search's IDENTIFIER STAGE (metadata PR D, 2026-11-30): before the title
// fan-out of a book's primary search, look the book up directly by an
// identifier it carries -- its own ISBN, or an ASIN/ISBN the scanner read out
// of its file or folder names or a ripper's file tag (Book.NameIdentifiers,
// internal/nameident).
//
// An identifier answer is EVIDENCE, not proof. It joins the pool through the
// same scoring every title answer gets (mergeResults): no "Direct ASIN match"
// floor, no ASIN multiplier, no first-place tier, no strong status. So the
// apply gate judges it exactly as it judges a title answer, and a name's
// identifier that names another book scores like the wrong book it is. The
// book's own canonical ASIN keeps its separate, authoritative lookup after
// the fan-out (searchMetadataForBook); this stage never looks that one up.
//
// Each answer records where its identifier came from on the candidate
// (SearchQuerySource: the SearchQuerySource*ISBN/ASIN* values below,
// SearchQuery: the identifier), which the review row shows as "found via".
//
// Providers: an ASIN goes to Audible, then Audnexus (cachedLookupASIN, the
// fetch cache and the shared limiter); an ISBN goes to the Open Library dump
// (local, no network) and to every ContextualSearch source of the search
// other than Google Books (Hardcover), with an ISBN-only context so no
// source falls back to a title query. Google Books is never asked here: the
// owner's ruling puts it last.

import (
	"strings"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/masterlist"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/nameident"
)

// Sources of an identifier-stage candidate, recorded on
// MetadataCandidate.SearchQuerySource. They never name a CandidateResult's
// search (that is the ladder's stand-in, metabatch.SearchQuerySource*).
const (
	// SearchQuerySourceISBN: the book's own ISBN.
	SearchQuerySourceISBN = "isbn"
	// SearchQuerySourceISBNFileName / FolderName: an ISBN read out of the
	// book's file name / folder name.
	SearchQuerySourceISBNFileName   = "isbn_file_name"
	SearchQuerySourceISBNFolderName = "isbn_folder_name"
	// SearchQuerySourceASINFileName / FolderName: an ASIN read out of the
	// book's file name / folder name.
	SearchQuerySourceASINFileName   = "asin_file_name"
	SearchQuerySourceASINFolderName = "asin_folder_name"
	// SearchQuerySourceASINFileTag: an ASIN a ripper wrote into the file's tags.
	SearchQuerySourceASINFileTag = "asin_file_tag"
)

// IsIdentifierSource reports whether s is an identifier-stage source.
func IsIdentifierSource(s string) bool {
	switch s {
	case SearchQuerySourceISBN, SearchQuerySourceISBNFileName, SearchQuerySourceISBNFolderName,
		SearchQuerySourceASINFileName, SearchQuerySourceASINFolderName, SearchQuerySourceASINFileTag:
		return true
	}
	return false
}

// nameSource maps a nameident source to the candidate source of its kind.
func nameSource(kind, src string) string {
	switch {
	case kind == "asin" && src == nameident.SourceFileName:
		return SearchQuerySourceASINFileName
	case kind == "asin" && src == nameident.SourceFileTag:
		return SearchQuerySourceASINFileTag
	case kind == "asin":
		return SearchQuerySourceASINFolderName
	case src == nameident.SourceFileName:
		return SearchQuerySourceISBNFileName
	default:
		return SearchQuerySourceISBNFolderName
	}
}

// searchIdentifiers are the identifier questions the stage asks for a book.
type searchIdentifiers struct {
	asin, asinSource         string
	isbn13, isbn10, isbnFrom string
}

func (ids searchIdentifiers) empty() bool {
	return ids.asin == "" && ids.isbn13 == "" && ids.isbn10 == ""
}

// fingerprintParts are the questions for the search fingerprint, appended
// only when asked, so a book with no identifier keeps its fingerprint.
func (ids searchIdentifiers) fingerprintParts() []string {
	var parts []string
	if ids.asin != "" {
		parts = append(parts, "id-asin:"+ids.asin)
	}
	if ids.isbn13 != "" || ids.isbn10 != "" {
		parts = append(parts, "isbn:"+ids.isbn13+"/"+ids.isbn10)
	}
	return parts
}

// isbn13To10 is the ISBN-10 of a 978 ISBN-13, or "".
func isbn13To10(isbn13 string) string {
	if len(isbn13) != 13 || !strings.HasPrefix(isbn13, "978") {
		return ""
	}
	body := isbn13[3:12]
	sum := 0
	for i := range 9 {
		sum += (10 - i) * int(body[i]-'0')
	}
	check := (11 - sum%11) % 11
	if check == 10 {
		return body + "X"
	}
	return body + string(rune('0'+check))
}

// identifiersFor names the identifier questions for book, searched by
// searchTitle.
//
//   - ISBN: the book's own (ISBN13, else ISBN10), else the name's. Only a
//     value with a right check digit is asked.
//   - ASIN: the name's, only when the book has no canonical ASIN of its own
//     and the query carries none: either of those is already looked up after
//     the fan-out, and a name never stands in for the book's own ASIN.
func identifiersFor(book *database.Book, searchTitle string) searchIdentifiers {
	var ids searchIdentifiers
	if book == nil {
		return ids
	}
	ni := book.NameIdentifiers
	canonical := ""
	if book.ASIN != nil {
		canonical, _ = metadata.CanonicalASIN(*book.ASIN)
	}
	if ni != nil && ni.ASIN != "" && canonical == "" &&
		metadata.ASINQuery(searchTitle) == "" && extractASIN(searchTitle) == "" {
		if a, ok := metadata.CanonicalASIN(ni.ASIN); ok {
			ids.asin, ids.asinSource = a, nameSource("asin", ni.ASINSource)
		}
	}
	own13, own10 := "", ""
	if book.ISBN13 != nil {
		if c, ok := masterlist.ValidISBN13(*book.ISBN13); ok {
			own13 = c
		}
	}
	if book.ISBN10 != nil {
		if c, ok := masterlist.ValidISBN10(*book.ISBN10); ok {
			own10 = c
		}
	}
	switch {
	case own13 != "" || own10 != "":
		ids.isbn13, ids.isbn10, ids.isbnFrom = own13, own10, SearchQuerySourceISBN
		if ids.isbn13 == "" {
			ids.isbn13, _ = masterlist.ISBN10To13(own10)
		}
		if ids.isbn10 == "" {
			ids.isbn10 = isbn13To10(own13)
		}
	case ni != nil && ni.ISBN13 != "":
		if c, ok := masterlist.ValidISBN13(ni.ISBN13); ok {
			ids.isbn13, ids.isbn10, ids.isbnFrom = c, isbn13To10(c), nameSource("isbn", ni.ISBNSource)
		}
	}
	return ids
}

// identifierHit is one answer of the identifier stage.
type identifierHit struct {
	srcName string // the provider's display name (the candidate's Source)
	result  metadata.BookMetadata
	source  string // a SearchQuerySource* identifier value
	value   string // the identifier asked
}

// sourceNameFor is the name of the source with providerID in sources, else
// fallback.
func sourceNameFor(sources []metadata.MetadataSource, providerID, fallback string) string {
	for _, s := range sources {
		if metadata.ProviderIDOf(s) == providerID {
			return s.Name()
		}
	}
	return fallback
}

// isbnLocalAllowed: the dump lookup is local and free, so it runs for any
// search but one restricted to Google Books alone (the provider fallback's
// Google step), whose answers must be Google's.
func isbnLocalAllowed(opts SearchOptions, sources []metadata.MetadataSource) bool {
	if len(opts.OnlySources) == 0 {
		return true
	}
	for _, src := range sources {
		if metadata.ProviderIDOf(src) != metadata.SourceIDGoogleBooks {
			return true
		}
	}
	return false
}

// runIdentifierStage asks the identifier questions and returns the answers in
// a fixed order (ASIN, then ISBN: dump, then contextual sources in source
// order). A failed or empty lookup is logged and skipped: the title fan-out
// that follows asks every provider anyway and records its own outcome, so
// this stage changes no provider's answered/failed bookkeeping.
//
// askedAudnexus reports an Audnexus ASIN lookup: the search then skips its
// one runtime-enrichment lookup, so a book sends Audnexus at most one ASIN
// lookup (MaxSearchCallsPerBook), as the own-ASIN lookup does.
func (mfs *Service) runIdentifierStage(p fanoutParams, sources []metadata.MetadataSource, ids searchIdentifiers) (hits []identifierHit, askedAudnexus bool) {
	if ids.empty() || p.opts.LadderRung {
		return nil, false
	}
	if ids.asin != "" && asinLookupAllowed(p.opts, sources) {
		for _, provider := range []struct{ id, fallback string }{
			{metadata.SourceIDAudible, "Audible"},
			{metadata.SourceIDAudnexus, "Audnexus"},
		} {
			askedAudnexus = askedAudnexus || provider.id == metadata.SourceIDAudnexus
			res, err := mfs.cachedLookupASIN(p, provider.id, ids.asin)
			if err != nil {
				searchFanoutLog.Debug("identifier stage: ASIN lookup on %s failed: book=%s asin=%s err=%v",
					provider.id, logger.SanitizeLogValue(p.bookID), logger.SanitizeLogValue(ids.asin), err)
				continue
			}
			if res != nil {
				hits = append(hits, identifierHit{srcName: sourceNameFor(sources, provider.id, provider.fallback),
					result: *res, source: ids.asinSource, value: ids.asin})
				break
			}
		}
	}
	if ids.isbn13 == "" && ids.isbn10 == "" {
		return hits, askedAudnexus
	}
	isbnValue := ids.isbn13
	if isbnValue == "" {
		isbnValue = ids.isbn10
	}
	if isbnLocalAllowed(p.opts, sources) {
		lookup := mfs.localISBNLookupOverride
		if lookup == nil {
			lookup = func(isbn string) *metadata.BookMetadata { return metadata.LookupLocalISBN(mfs.liveOLStore(), isbn) }
		}
		for _, isbn := range []string{ids.isbn13, ids.isbn10} {
			if isbn == "" {
				continue
			}
			if res := lookup(isbn); res != nil {
				hits = append(hits, identifierHit{srcName: sourceNameFor(sources, metadata.SourceIDOpenLibrary, "Open Library"),
					result: *res, source: ids.isbnFrom, value: isbnValue})
				break
			}
		}
	}
	sc := &metadata.SearchContext{ISBN13: ids.isbn13, ISBN10: ids.isbn10}
	for _, src := range sources {
		switch metadata.ProviderIDOf(src) {
		case metadata.SourceIDGoogleBooks, metadata.SourceIDAudnexus:
			// Google Books: never asked here. Audnexus: ASIN only, nothing to
			// ask by ISBN.
			continue
		}
		cs, ok := src.(metadata.ContextualSearch)
		if !ok {
			continue
		}
		if err := waitForLimiter(p.ctx, p.limiter); err != nil {
			return hits, askedAudnexus
		}
		rs, err := cs.SearchByContext(p.ctx, sc)
		if err != nil {
			searchFanoutLog.Debug("identifier stage: ISBN lookup on %s failed: book=%s err=%v",
				src.Name(), logger.SanitizeLogValue(p.bookID), err)
			continue
		}
		for _, r := range rs {
			hits = append(hits, identifierHit{srcName: src.Name(), result: r, source: ids.isbnFrom, value: isbnValue})
		}
	}
	return hits, askedAudnexus
}
