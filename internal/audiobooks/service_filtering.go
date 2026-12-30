// file: internal/audiobooks/service_filtering.go
// guid: b4e8c3d2-e5f6-7a80-9b0c-1d2e3f4a5b6c

package audiobooks

import (
	"context"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/util"
	"log/slog"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/querygrammar"
	"math"
)

// applySorting sorts a slice of books in-place based on the filter's SortBy
// and SortOrder.
//
// The ordering rule itself lives in database.SortBooks, which is also what the
// memdb sorted indexes are built from. It used to live here as a private
// sortFieldMap kept in step with the indexes by a comment; it was not in step
// (unknown values sorted first here and last there). Delegating means the
// pushdown and materialise paths cannot disagree, because there is only one
// rule to disagree with.
func applySorting(books []database.Book, f ListFilters) {
	if f.SortBy == "" {
		return
	}
	if f.SortBy == SortBySeriesPosition {
		sortBooksBySeriesPosition(books, f.SortOrder != "desc")
		return
	}
	database.SortBooks(books, f.SortBy, f.SortOrder != "desc")
}

// SortBySeriesPosition is the sort_by key for a book's position within its
// series. The `series` key orders by series NAME, which ties for every book in
// one series, so a /library?series_id=N listing had no reading order at all.
//
// It is sorted here in the service, not by database.SortBooks or a memdb
// index: the order needs the raw decimal position, which BookSummary does not
// carry. So it is served only where the service already holds the whole scoped
// set and sorts it before paging: an author_id or series_id listing. Everywhere
// else it is dropped; see ScopedSort.
const SortBySeriesPosition = "series_position"

// ScopedSort returns the sort_by and sort_order a listing actually runs with.
// GetAudiobooksWithTotal applies it and the list handler reports its result in
// applied_filters, so what is run and what is reported cannot disagree.
//
// SortBySeriesPosition is dropped (both values come back "") unless an
// author_id or series_id narrows the listing. Without that scope the only way
// to honour it is to fetch every match unpaged, rebuild each as a Book and sort
// them on every page request, about 61 MB for a 68K-row library. The result is
// not worth that cost: whole-library BookSummary rows carry only the integer
// sequence, so the order mostly means "every book 1 first". The listing falls
// back to the store's paged default order instead. sort_order is dropped with
// it, because on the default order it would reverse the library.
func ScopedSort(sortBy, sortOrder string, authorID, seriesID *int) (string, string) {
	if sortBy == SortBySeriesPosition && authorID == nil && seriesID == nil {
		return "", ""
	}
	return sortBy, sortOrder
}

// CanSortBy reports whether applySorting understands field: every key
// database.SortBooks knows, plus the service-side SortBySeriesPosition.
func CanSortBy(field string) bool {
	return field == SortBySeriesPosition || database.CanSortBooksBy(field)
}

// seriesPositionKey is a book's numeric series position. has is false for a
// book with no usable position.
type seriesPositionKey struct {
	pos   float64
	has   bool
	title string
}

// bookSeriesPosition reads a book's position numerically. SeriesPositionRaw
// wins when it parses, because it keeps the decimal ("1.5") the served *int
// SeriesSequence truncates; an unparseable raw value ("Book 3") falls back to
// SeriesSequence. Books built from BookSummary rows (the whole-library path)
// have no raw value, so there the order is by the integer sequence only.
func bookSeriesPosition(b *database.Book) (float64, bool) {
	if b.SeriesPositionRaw != nil {
		v, err := strconv.ParseFloat(strings.TrimSpace(*b.SeriesPositionRaw), 64)
		if err == nil && !math.IsNaN(v) && !math.IsInf(v, 0) {
			return v, true
		}
	}
	if b.SeriesSequence != nil {
		return float64(*b.SeriesSequence), true
	}
	return 0, false
}

// seriesPositionSorter sorts books and their precomputed keys together. The
// keys are swapped alongside the books on purpose: a key slice indexed from
// inside a sort.Slice comparator goes stale after the first swap, which is the
// bug database/series_ordering.go documents in its own history.
type seriesPositionSorter struct {
	books     []database.Book
	keys      []seriesPositionKey
	ascending bool
}

func (s *seriesPositionSorter) Len() int { return len(s.books) }

func (s *seriesPositionSorter) Swap(i, j int) {
	s.books[i], s.books[j] = s.books[j], s.books[i]
	s.keys[i], s.keys[j] = s.keys[j], s.keys[i]
}

// Less orders by position (numerically, so 2 sorts before 10), puts books
// without a position last in BOTH directions, and breaks ties by title
// (case-insensitive) and then book ID, both ascending in both directions.
//
// Only the position reverses for descending. That is a deliberate difference
// from database.SortBooks, which negates the whole comparison to match an
// index read in reverse; there is no index behind this key, and a descending
// series view that opened with its unnumbered books would be worse. The ID
// tie-break makes the order total, so every page of a listing is stable.
func (s *seriesPositionSorter) Less(i, j int) bool {
	a, b := s.keys[i], s.keys[j]
	if a.has != b.has {
		return a.has
	}
	if a.has && a.pos != b.pos {
		if s.ascending {
			return a.pos < b.pos
		}
		return a.pos > b.pos
	}
	if a.title != b.title {
		return a.title < b.title
	}
	return s.books[i].ID < s.books[j].ID
}

// sortBooksBySeriesPosition orders books in place by SortBySeriesPosition.
func sortBooksBySeriesPosition(books []database.Book, ascending bool) {
	if len(books) < 2 {
		return
	}
	keys := make([]seriesPositionKey, len(books))
	for i := range books {
		pos, has := bookSeriesPosition(&books[i])
		keys[i] = seriesPositionKey{pos: pos, has: has, title: strings.ToLower(books[i].Title)}
	}
	sort.Sort(&seriesPositionSorter{books: books, keys: keys, ascending: ascending})
}

// paginateFilteredBooks slices books to the given offset/limit window.
// offset<=0 is treated as "from the start"; offset>=len(books) returns nil
// (page past the end); limit<=0 means "no limit". Shared by the post-filter
// pagination pass and the didPushdown+heavySorting pushdown path in
// GetAudiobooks so both paginate identically.
func paginateFilteredBooks(books []database.Book, limit, offset int) []database.Book {
	if offset > 0 && offset < len(books) {
		books = books[offset:]
	} else if offset >= len(books) {
		return nil
	}
	if limit > 0 && limit < len(books) {
		books = books[:limit]
	}
	return books
}

// FirstEmptyFilterValue returns the field name of the first filter carrying an
// empty value, and whether one was found.
//
// WHY this exists: a text filter is matched by querygrammar's TextMatcher,
// whose substring form is
//
//	strings.Contains(strings.ToLower(bookValue), strings.ToLower(value))
//
// and strings.Contains(anything, "") is ALWAYS TRUE in Go. querygrammar's
// CompileText rejects an empty value up front, but a compiledFilter that
// reached the matcher without going through it would match every book. So a filter with an
// empty value does not narrow anything — it silently matches every book.
//
// Measured on production 2026-08-13, and the filter is otherwise working:
//
//	title=""       -> 63,870 books (the entire library)
//	title="zzqqxx" ->      0 books
//	title="Skills" ->     25 books
//
// That is not merely a confusing read. FieldFilters also reach
// Server.resolveFilterToBookIDs, which resolves a FilterSpec into concrete book
// IDs for BACKGROUND OPERATIONS at a limit of 100,000 — so an empty value there
// silently targets the whole library. That is the same failure shape as the
// base64 op-params defect (#2309), where organize defaulted to every book.
//
// Callers use this to reject the input loudly. matchesCompiledFilters also
// fails closed as a last line of defence, so a filter that somehow evades
// validation matches nothing rather than everything.
func FirstEmptyFilterValue(filters []FieldFilter) (string, bool) {
	for _, f := range filters {
		if f.Value == "" {
			return f.Field, true
		}
	}
	return "", false
}

// matchesFieldFiltersWithStrippedFallback evaluates field filters against a
// memdb-resident *Book, fetching the full Book from Pebble (via fetchFull)
// only when filters reference stripped fields AND all cheap filters have
// already passed. This keeps the common path (no stripped filters, or row
// already filtered out by a cheap predicate) at memdb cost.
//
// If fetchFull returns nil/err the row is dropped regardless of negation:
// we can't verify either way, and silently flipping a Negated filter to
// "matches" would be the wrong default. This is consistent with the
// pre-fix behavior where memdb books silently failed all
// stripped-field filters.
//
// authorNames/seriesNames are optional authorID→name / seriesID→name maps
// (see buildAuthorSeriesNameMaps). memBook.Author / memBook.Series are
// "Related objects (populated via joins, not stored in DB)" — see
// database.Book's doc comment — so neither the memdb-resident copy NOR the
// raw-JSON Pebble fetchFull result ever carries them; only AuthorID/SeriesID
// survive. Without these maps, an "author"/"series" FieldFilter always
// compared against "" and rejected every row (TODO 16b). Both maps are nil
// when the filter set doesn't reference author/series, so callers pay
// nothing extra for the common case.
//
// credits (nil = none) gives a book's ordered author-role credit names, so an
// "author" filter matches any credited author and not only the primary; see
// buildAuthorSeriesNameMaps and creditLookup.
//
// pebbleLookups is incremented once per actual GetBookByID call so the
// caller can log a per-query count at DEBUG.
func matchesFieldFiltersWithStrippedFallback(
	memBook *database.Book,
	cheap, stripped []compiledFilter,
	fetchFull func(id string) (*database.Book, error),
	pebbleLookups *int64,
	warnOnce func(id string, err error),
	authorNames, seriesNames map[int]string,
	credits *creditLookup,
	rt runtimeFunc,
	scratch *database.Book,
) bool {
	if len(cheap) > 0 {
		cheapBook := memBook
		if authorNames != nil || seriesNames != nil {
			cheapBook = hydrateAuthorSeriesNames(scratch, memBook, authorNames, seriesNames)
		}
		if !matchesCompiledFilters(cheapBook, cheap, rt, credits) {
			return false
		}
	}
	if len(stripped) == 0 {
		return true
	}
	full, err := fetchFull(memBook.ID)
	if pebbleLookups != nil {
		*pebbleLookups++
	}
	if err != nil || full == nil {
		if warnOnce != nil {
			warnOnce(memBook.ID, err)
		}
		return false
	}
	return matchesCompiledFilters(full, stripped, rt, credits)
}

// hydrateAuthorSeriesNames copies *src into *dst and returns dst, with Author/Series
// populated from the given id→name maps when the book carries an
// AuthorID/SeriesID but no already-resolved Author/Series struct. Safe to
// call with nil maps (no-op) or when the book's Author/Series is already
// set (left untouched). It NEVER writes through src, which can point into the
// memdb-resident row; dst is a caller-owned scratch Book (one per goroutine).
func hydrateAuthorSeriesNames(dst, src *database.Book, authorNames, seriesNames map[int]string) *database.Book {
	*dst = *src
	book := dst
	if book.Author == nil && book.AuthorID != nil && authorNames != nil {
		if name, ok := authorNames[*book.AuthorID]; ok {
			book.Author = &database.Author{ID: *book.AuthorID, Name: name}
		}
	}
	if book.Series == nil && book.SeriesID != nil && seriesNames != nil {
		if name, ok := seriesNames[*book.SeriesID]; ok {
			book.Series = &database.Series{ID: *book.SeriesID, Name: name}
		}
	}
	return dst
}

// buildAuthorSeriesNameMaps returns authorID→name / seriesID→name maps when
// filters contains an "author" / "series" FieldFilter, or nil maps
// otherwise. Authors/Series are small, fully in-memory collections (unlike
// Books), so fetching all of them once per query — the same GetAllAuthors /
// GetAllSeries accessor author_series.go's ListSeriesWithCounts already uses
// for its author-name join — is cheap and avoids a per-book store call
// inside the filter loop (see CLAUDE.md's concurrency/per-item-DB-call
// guidance).
//
// When an "author" filter is present it also returns credits, the lookup of a
// book's author-role credit names (resolved through authorNames). The whole
// credit table is loaded ONCE here, through the database.BookCreditIndexStore
// capability (loadCreditLookup), never per book. credits is nil when the store
// cannot supply the index or the load failed; the matcher then falls back to
// the primary author alone (the pre-credit behaviour) and the failure is
// logged once per process.
func (svc *AudiobookService) buildAuthorSeriesNameMaps(filters []FieldFilter) (authorNames, seriesNames map[int]string, credits *creditLookup) {
	needAuthor, needSeries := false, false
	for _, f := range filters {
		switch f.Field {
		case "author":
			needAuthor = true
		case "series":
			needSeries = true
		}
	}
	if needAuthor {
		if authors, err := svc.store.GetAllAuthors(); err == nil {
			authorNames = make(map[int]string, len(authors))
			for _, a := range authors {
				authorNames[a.ID] = a.Name
			}
			credits = svc.loadCreditLookup(authorNames)
		}
	}
	if needSeries {
		if series, err := svc.store.GetAllSeries(); err == nil {
			seriesNames = make(map[int]string, len(series))
			for _, s := range series {
				seriesNames[s.ID] = s.Name
			}
		}
	}
	return authorNames, seriesNames, credits
}

// creditLookupUnavailableOnce and creditLoadFailedOnce keep the two "author:
// is matching the primary author only" warnings to one line per process: the
// condition holds for every author: query until it is fixed, and a line per
// query would bury the rest of the log.
var (
	creditLookupUnavailableOnce sync.Once
	creditLoadFailedOnce        sync.Once
)

// loadCreditLookup loads every book's author-role credits once for a query.
// It returns nil when the store has no credit index or the load fails; the
// author field then matches the primary author alone, and that is logged.
func (svc *AudiobookService) loadCreditLookup(authorNames map[int]string) *creditLookup {
	idx, ok := database.AsCapability[database.BookCreditIndexStore](svc.store)
	if !ok {
		creditLookupUnavailableOnce.Do(func() {
			filterCompiledLog.Warn("author filter: store %T has no book credit index; author: matches the primary author only (logged once per process)", svc.store)
		})
		return nil
	}
	rows, err := idx.GetAllBookAuthorRoleCredits()
	if err != nil {
		creditLoadFailedOnce.Do(func() {
			filterCompiledLog.Warn("author filter: loading book credits failed; author: matches the primary author only until it loads (logged once per process): err=%v", err)
		})
		return nil
	}
	return &creditLookup{rows: rows, authorNames: authorNames}
}

// creditLookup gives a book's author-role credit names for one query. It holds
// the raw rows and resolves a book's names only when the matcher asks, so a
// query pays for name resolution only on the books whose credits add someone
// beyond the primary author.
type creditLookup struct {
	rows        map[string][]database.BookAuthor
	authorNames map[int]string
}

// names returns book's credited author names in credit order: the rows ordered
// by database.NormalizeBookAuthors with book.AuthorID as the tie-breaker (the
// order a credit write stores), each name once. It returns nil, without
// allocating, when the credits name no one but the primary author, whose
// name the matcher already has. Credits naming an author absent from
// authorNames are skipped. Nil-safe.
func (c *creditLookup) names(book *database.Book) []string {
	if c == nil {
		return nil
	}
	rows := c.rows[book.ID]
	if len(rows) == 0 {
		return nil
	}
	if book.AuthorID != nil {
		onlyPrimary := true
		for _, r := range rows {
			if r.AuthorID != *book.AuthorID {
				onlyPrimary = false
				break
			}
		}
		if onlyPrimary {
			return nil
		}
	}
	ordered := database.NormalizeBookAuthors(rows, book.AuthorID)
	names := make([]string, 0, len(ordered))
	for _, r := range ordered {
		if name := c.authorNames[r.AuthorID]; name != "" && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}

// authorFieldMatches reports whether match accepts any value of book's
// "author" field: the primary author's name, then each credited name. The
// names are tried one at a time and NEVER joined, so a regex cannot match
// across two authors. A book with no author at all is tried as "", so an
// empty-matching pattern behaves as it did before credits counted; a book
// with credits but no primary is tried on its credits alone.
func authorFieldMatches(book *database.Book, credits *creditLookup, f *compiledFilter, ref querygrammar.RowRef) bool {
	primary, _ := bookFieldValue(*book, "author")
	names := credits.names(book)
	if primary != "" || len(names) == 0 {
		if f.budget.MatchRow(f.text, primary, ref) {
			return true
		}
	}
	for _, name := range names {
		if name != primary && f.budget.MatchRow(f.text, name, ref) {
			return true
		}
	}
	return false
}

// bookFieldValue renders a book field as the string the substring matcher
// compares against, and reports whether the field name is known at all.
//
// Split out of fieldMatchesCompiled so that "which fields exist" has exactly ONE
// definition. FieldIsKnown answers that question by asking this function, which
// is the only way a validator and a matcher can be guaranteed to agree — a
// second hand-maintained list of valid names would drift from this switch the
// moment either changed, and drift between two copies of one rule is the defect
// this whole area keeps producing.
//
// An unset numeric renders as "0" rather than "", which is how the pre-existing
// duration_seconds / bitrate_kbps / file_size_bytes / sample_rate_hz cases have
// always behaved; the consequence is that e.g. channels:0 matches every book
// with no channel count recorded. Kept uniform across old and new numeric fields
// deliberately — an alias that behaved differently from the name it aliases
// would be worse than the footgun.
func bookFieldValue(book database.Book, field string) (string, bool) {
	var bookValue string
	switch field {
	case "title":
		bookValue = book.Title
	case "author":
		if book.Author != nil {
			bookValue = book.Author.Name
		}
	case "narrator":
		bookValue = derefStr(book.Narrator)
	case "series":
		if book.Series != nil {
			bookValue = book.Series.Name
		}
	case "genre":
		bookValue = derefStr(book.Genre)
	case "language":
		bookValue = derefStr(book.Language)
	case "publisher":
		bookValue = derefStr(book.Publisher)
	case "edition":
		bookValue = derefStr(book.Edition)
	case "format":
		bookValue = book.Format
	case "codec":
		bookValue = derefStr(book.Codec)
	case "quality":
		bookValue = derefStr(book.Quality)
	case "library_state":
		bookValue = derefStr(book.LibraryState)
	case "description":
		bookValue = derefStr(book.Description)
	case "metadata_review_status", "review":
		bookValue = derefStr(book.MetadataReviewStatus)
	case "has_cover":
		if book.CoverURL != nil && *book.CoverURL != "" {
			bookValue = "yes"
		} else {
			bookValue = "no"
		}
	case "has_written":
		if book.LastWrittenAt != nil {
			bookValue = "yes"
		} else {
			bookValue = "no"
		}
	case "needs_writeback":
		// True when metadata was updated after the last file write (or never written).
		needsWrite := book.MetadataUpdatedAt != nil &&
			(book.LastWrittenAt == nil || book.LastWrittenAt.Before(*book.MetadataUpdatedAt))
		if needsWrite {
			bookValue = "yes"
		} else {
			bookValue = "no"
		}
	case "has_organized":
		if book.LastOrganizedAt != nil {
			bookValue = "yes"
		} else {
			bookValue = "no"
		}
	case "itunes_sync_status":
		bookValue = derefStr(book.ITunesSyncStatus)

	// Media technicals. Each accepts BOTH spellings: the unit-suffixed name
	// this switch has always used, and the bare name the search bar sends.
	//
	// The four suffixed cases were added under a comment reading "Aliases for
	// frontend field names", which had it exactly backwards — those are the
	// backend spellings, and web/src/utils/searchParser.ts offers the user
	// `duration:`, `bitrate:`, `file_size:` and `sample_rate:`. Nothing checked
	// the two lists against each other, so all four typed queries fell through
	// to the unknown-field default and answered "no books found". Measured on
	// production 2026-08-14: duration:1 returned 0 while duration_seconds:1
	// returned 25,090 — the same rows, under a name the UI never sends.
	// Rendered for FieldIsKnown only: fieldMatchesCompiled evaluates duration
	// as a numeric runtime comparison (filter_duration.go), never as the
	// substring match that made duration:>1200 return 0 books.
	case "duration", "duration_seconds":
		bookValue = fmt.Sprintf("%d", derefInt(book.Duration))
	case "has_duration":
		if book.Duration != nil && *book.Duration > 0 {
			bookValue = "yes"
		} else {
			bookValue = "no"
		}
	// metadata:applied — exact match in fieldMatchesCompiled, see
	// BookMetadataApplied for the definition.
	case "metadata":
		if BookMetadataApplied(&book) {
			bookValue = "applied"
		} else {
			bookValue = "none"
		}
	case "bitrate", "bitrate_kbps":
		bookValue = fmt.Sprintf("%d", derefInt(book.Bitrate))
	case "file_size", "file_size_bytes":
		bookValue = fmt.Sprintf("%d", derefInt64(book.FileSize))
	case "sample_rate", "sample_rate_hz":
		bookValue = fmt.Sprintf("%d", derefInt(book.SampleRate))
	case "channels":
		bookValue = fmt.Sprintf("%d", derefInt(book.Channels))
	case "bit_depth":
		bookValue = fmt.Sprintf("%d", derefInt(book.BitDepth))

	// Identity and bibliographic fields the search bar has always offered and
	// this switch never implemented.
	case "series_number":
		bookValue = fmt.Sprintf("%d", derefInt(book.SeriesSequence))
	case "isbn10":
		bookValue = derefStr(book.ISBN10)
	case "isbn13":
		bookValue = derefStr(book.ISBN13)
	// ASIN is on the memdb-resident row (stripBookForMemdb does not strip
	// it), so asin: is a cheap in-loop match like isbn10.
	case "asin":
		bookValue = derefStr(book.ASIN)
	case "version_group_id":
		bookValue = derefStr(book.VersionGroupID)
	case "work_id":
		bookValue = derefStr(book.WorkID)

	// "year" is deliberately not one column. A book carries a print year and an
	// audiobook release year, they routinely differ, and someone typing
	// year:2019 means "released in 2019" by either reckoning rather than
	// nominating one of the two. Both are rendered and substring-matched; the
	// space keeps 1997 and 2007 from matching a typed "9720".
	case "year":
		bookValue = strings.TrimSpace(
			fmt.Sprintf("%s %s", intPtrToSearchString(book.PrintYear), intPtrToSearchString(book.AudiobookReleaseYear)))

	// Timestamps render RFC3339 so a date prefix works as a substring:
	// created_at:2026-08 matches everything created that month. Unset renders
	// empty rather than the zero time, so a filter on an unset timestamp
	// matches nothing instead of matching "0001-01-01".
	case "created_at":
		bookValue = timePtrToSearchString(book.CreatedAt)
	case "updated_at":
		bookValue = timePtrToSearchString(book.UpdatedAt)

	// date_added / date_modified (and the aliases added / modified) are DATE
	// filters, compiled to a date term and matched in fieldMatchesCompiled
	// (filter_date.go), not by this substring path. They are listed here so
	// FieldIsKnown, which asks this switch, knows them; the value is the
	// same RFC3339 text created_at / updated_at render. date_added is when
	// the user added the book (EffectiveAddedAt), which differs from
	// created_at on an organize copy.
	case "date_added", "added":
		bookValue = timePtrToSearchString(book.EffectiveAddedAt())
	case "date_modified", "modified":
		bookValue = timePtrToSearchString(book.UpdatedAt)

	// The trash bit, as "true"/"false". Note this predicate alone is not enough
	// to make marked_for_deletion:true return anything — the rows have to reach
	// this filter first, which is what the pushdown in
	// buildBookSummaryFilterWithLookupCount arranges. See that function.
	case "marked_for_deletion":
		bookValue = strconv.FormatBool(book.IsSoftDeleted())

	default:
		return "", false // unknown field
	}
	return bookValue, true
}

// intPtrToSearchString renders an optional int for substring matching, empty
// when unset so an absent value matches nothing rather than matching "0".
func intPtrToSearchString(v *int) string {
	if v == nil {
		return ""
	}
	return strconv.Itoa(*v)
}

// timePtrToSearchString renders an optional timestamp as RFC3339, empty when
// unset. See the created_at case for why empty rather than the zero time.
func timePtrToSearchString(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.Format(time.RFC3339)
}

// FieldIsKnown reports whether field names something the library list can
// actually filter on: a book column, a per-user state field, or a rating.
//
// It answers by consulting bookFieldValue rather than by carrying its own list
// of names, so the validator and the matcher cannot disagree. The zero Book is
// safe to probe because bookFieldValue's "known" result depends only on the
// field name, never on the row's contents.
func FieldIsKnown(field string) bool {
	switch field {
	case "user_rating_overall", "user_rating_story", "user_rating_performance":
		return true
	}
	if IsPerUserField(field) {
		return true
	}
	// ident: is not a book column: it resolves through the identification
	// index to an id set before the walk (filter_ident.go).
	if field == IdentFilterField {
		return true
	}
	_, known := bookFieldValue(database.Book{}, field)
	return known
}

// FirstUnknownFilterField returns the first filter naming a field the list
// cannot filter on.
//
// Callers reject the request rather than running it. An unknown field is not
// ignored by the matcher — it falls to bookFieldValue's default and matches
// NOTHING, so the endpoint answers count:0. That is the most misleading answer
// available: "0" is indistinguishable from a truthful "no books match", so a
// typo, a renamed field, or a UI sending a name the backend never implemented
// all read as a fact about the library. Measured on production 2026-08-14:
// filtering on the nonsense field zzz_not_a_real_field returned exactly the
// same count:0 as filtering on marked_for_deletion, for which 3,953 books
// qualified.
//
// Sorted for determinism, on the same reasoning as firstBareFilterFieldParam:
// an error that names a different field on each retry is its own small cruelty.
func FirstUnknownFilterField(filters []FieldFilter) (string, bool) {
	unknown := make([]string, 0, 2)
	for _, f := range filters {
		if !FieldIsKnown(f.Field) {
			unknown = append(unknown, f.Field)
		}
	}
	if len(unknown) == 0 {
		return "", false
	}
	sort.Strings(unknown)
	return unknown[0], true
}

// KnownFilterFields returns every field name the list accepts, sorted. Used to
// name the alternatives in the rejection message, and by the conformance test
// that holds this set against the search bar's own list.
func KnownFilterFields() []string {
	out := make([]string, 0, len(allFilterFieldNames))
	out = append(out, allFilterFieldNames...)
	sort.Strings(out)
	return out
}

// allFilterFieldNames is the enumeration behind KnownFilterFields. It cannot be
// derived from bookFieldValue's switch — Go offers no way to enumerate case
// labels — so it is the one place a second list is unavoidable. That is exactly
// why TestFilterFieldNames_MatchTheMatcher exists: it asserts every name here is
// accepted by FieldIsKnown, so a name that is listed but not implemented fails
// the build rather than reaching a user as an empty result set.
var allFilterFieldNames = []string{
	"title", "author", "narrator", "series", "series_number", "genre",
	"language", "publisher", "edition", "description", "format", "codec",
	"quality", "library_state", "metadata_review_status", "review",
	"has_cover", "has_written", "needs_writeback", "has_organized",
	"itunes_sync_status", "duration", "duration_seconds", "has_duration",
	"metadata", "bitrate",
	"bitrate_kbps", "file_size", "file_size_bytes", "sample_rate",
	"sample_rate_hz", "channels", "bit_depth", "isbn10", "isbn13", "asin", "work_id",
	"version_group_id", "ident",
	"year", "created_at", "updated_at", "marked_for_deletion",
	"date_added", "added", "date_modified", "modified",
	"read_status", "progress_pct", "last_played",
	"user_rating_overall", "user_rating_story", "user_rating_performance",
}

// bookSummaryToBook converts a BookSummary to a Book struct for compatibility.
// Only the fields present in BookSummary are populated; other fields remain zero-valued.
func bookSummaryToBook(summary database.BookSummary) database.Book {
	return database.Book{
		ID:                   summary.ID,
		Title:                summary.Title,
		AuthorID:             summary.AuthorID,
		SeriesID:             summary.SeriesID,
		SeriesSequence:       summary.SeriesSequence,
		FilePath:             summary.FilePath,
		Format:               summary.Format,
		Duration:             summary.Duration,
		Narrator:             summary.Narrator,
		TranscribedTitle:     summary.TranscribedTitle,
		OriginalFilename:     summary.OriginalFilename,
		FileHash:             summary.FileHash,
		FileSize:             summary.FileSize,
		OriginalFileHash:     summary.OriginalFileHash,
		OrganizedFileHash:    summary.OrganizedFileHash,
		LibraryState:         summary.LibraryState,
		QuarantinedAt:        summary.QuarantinedAt,
		QuarantineReason:     summary.QuarantineReason,
		CoverURL:             summary.CoverURL,
		CreatedAt:            summary.CreatedAt,
		AddedAt:              summary.AddedAt,
		UpdatedAt:            summary.UpdatedAt,
		MetadataUpdatedAt:    summary.MetadataUpdatedAt,
		IsPrimaryVersion:     summary.IsPrimaryVersion,
		VersionGroupID:       summary.VersionGroupID,
		MetadataReviewStatus: summary.MetadataReviewStatus,
		Explicit:             summary.Explicit,
		ExplicitSetBy:        summary.ExplicitSetBy,
		HiddenFromOthers:     summary.HiddenFromOthers,
		SharedWith:           summary.SharedWith,
	}
}

// normalizeEffectivePrimaryVersion rewrites every book's nullable
// IsPrimaryVersion to the concrete boolean that this request's filters just
// used, so the value a client reads out of the JSON body agrees with the value
// the server filtered on.
//
// Without it the listing response is self-contradicting. database.Book tags the
// field `json:"is_primary_version,omitempty"`, so a nil *bool omits the key
// ENTIRELY — not `null`. A client sees no field (`undefined`, falsy in the
// web UI) on a row that ?is_primary_version=true had just selected, because
// every filter in the pipeline resolves nil to primary while the serializer
// passed the raw pointer straight through. Measured on a three-row Pebble
// fixture before this change: the nil-flagged book came back from
// is_primary_version=true with no is_primary_version key at all, alongside an
// explicit-true row that carried `"is_primary_version":true`. In production
// that is 5,731 ungrouped books whose serialized field disagrees with the
// filter that returned them.
//
// Scope is deliberately the listing response only. The store still returns the
// raw tri-state, and GET /audiobooks/:id is untouched: normalizing at the
// storage layer would light BookDetailHeader's "Primary Version" chip on those
// same 5,731 ungrouped books, a UI change nothing asked for. Making the flag
// explicit ON DISK is a separate, deliberate operation — the
// maintenance.normalize-primary-flags job from PR #2449.
//
// Mutates in place. It assigns a fresh *bool per element rather than writing
// through the existing pointer, which may be shared with a store-internal
// object.
func normalizeEffectivePrimaryVersion(books []database.Book) {
	for i := range books {
		eff := database.EffectiveIsPrimaryVersion(books[i].IsPrimaryVersion)
		books[i].IsPrimaryVersion = &eff
	}
}

// bookSummariesToBooks converts a slice of BookSummary to Book structs.
func bookSummariesToBooks(summaries []database.BookSummary) []database.Book {
	books := make([]database.Book, len(summaries))
	for i, s := range summaries {
		books[i] = bookSummaryToBook(s)
	}
	return books
}

// summariesPushdown — light-filter path (IsPrimary + title sort).
// Calls the store with the real (limit, offset) so the page is paginated
// by the store. Mock-friendly: when the store lacks
// GetAllBookSummariesFiltered, falls back to GetAllBookSummaries(limit,
// offset) — preserves the pre-pushdown test contract. When the caller will
// post-filter (postFiltered), the fallback returns every row instead: the
// post-filter pass paginates, and cutting an already-cut page by the same
// offset again returns nothing past page 1.
//
// Returns didPushdown=true when the store applied the IsPrimary/title filter
// itself and already paginated the result (production memdb path). false means
// the store fell back to the unfiltered GetAllBookSummaries path — the caller
// must keep the in-memory post-filter pass so IsPrimary is still applied. This
// boolean is what lets the caller safely SKIP the post-filter re-pagination:
// re-slicing an already-paginated page by the original offset is what made
// "page 2" (any offset>0) return zero rows.
func (svc *AudiobookService) summariesPushdown(limit, offset int, isPrimary *bool, sortBy string, sortAscending, excludeQuarantined, postFiltered bool) (summaries []database.BookSummary, didPushdown bool, err error) {
	filter := database.BookSummaryFilter{
		IsPrimaryVersion:   isPrimary,
		SortBy:             sortBy,
		SortAscending:      sortAscending,
		ExcludeQuarantined: excludeQuarantined,
	}
	if fs, ok := database.AsCapability[filteredSummaryStore](svc.store); ok {
		s, e := fs.GetAllBookSummariesFiltered(limit, offset, filter)
		return s, true, e
	}
	if postFiltered {
		limit, offset = 0, 0
	}
	s, e := svc.store.GetAllBookSummaries(limit, offset)
	return s, false, e
}

// filteredSummaryStore is the fast-path contract for pushing a
// BookSummaryFilter down into the store.
//
// The marker method is the point. This interface used to be declared inline
// as GetAllBookSummariesFiltered alone, and the callers below read a
// successful type assertion as proof the filter had been applied — then
// skipped their own post-filter pass on the strength of it. But a type
// assertion answers "does this type have the method?", never "did the method
// honor the filter?". PebbleStore satisfied it while its memdb-unavailable
// fallback applied only 2 of 8 predicates, so a filtered library query issued
// during the ~2 minute startup warmup returned very nearly the whole library
// and the post-filter pass that would have caught it was skipped by design.
//
// Requiring a second, purpose-built method makes the default fail-safe: a
// store that has not deliberately declared full conformance simply does not
// satisfy this interface, so didPushdown is false and the caller post-filters
// in memory — slower, but correct. Partial conformance now requires an
// explicit false claim rather than arriving by omission.
//
// See PebbleStore.HonorsEveryBookSummaryFilter for what implementing it
// commits to.
type filteredSummaryStore interface {
	GetAllBookSummariesFiltered(limit, offset int, f database.BookSummaryFilter) ([]database.BookSummary, error)
	HonorsEveryBookSummaryFilter()
}

// countingFilteredStore is the count-side half of filteredSummaryStore, and
// carries the same conformance requirement for the same reason.
//
// The count path is the less forgiving of the two: countSummariesPushdownFiltered
// returns this store's number directly with no post-filter correction
// available, so a partial implementer here produces a wrong pagination total
// with nothing downstream to catch it. That is how a filtered query came back
// reporting a total of 63,870.
type countingFilteredStore interface {
	CountBookSummariesFiltered(f database.BookSummaryFilter) (int, error)
	HonorsEveryBookSummaryFilter()
}

// summariesPushdownFiltered runs the full pushdown — every filter the
// memdb walker can apply in-loop is on the BookSummaryFilter. Returns at
// most `limit` summaries (after `offset` matches are skipped). Walker
// stops on its own; no full-corpus materialization.
//
// Returns didPushdown=true when the store actually applied the filter
// (production path). false means the store fell back to fetching all
// summaries unfiltered — caller must re-apply filters in-memory (mock /
// non-memdb test path). This boolean is the contract that lets the
// caller skip the post-filter pass safely in production.
func (svc *AudiobookService) summariesPushdownFiltered(limit, offset int, filter database.BookSummaryFilter) (summaries []database.BookSummary, didPushdown bool, err error) {
	if fs, ok := database.AsCapability[filteredSummaryStore](svc.store); ok {
		s, e := fs.GetAllBookSummariesFiltered(limit, offset, filter)
		return s, true, e
	}
	// Fallback: no filtered store. Fetch everything; caller post-filters
	// in-memory. Pass (0, 0) so the caller sees the full set and applies
	// pagination after filtering.
	s, e := svc.store.GetAllBookSummaries(0, 0)
	return s, false, e
}

// countSummariesPushdownFiltered counts matches without allocating
// BookSummary projections. Used by CountAudiobooksFiltered for the
// pagination "total" field. Falls back to materialize-and-count when the
// store lacks the count fast path — and when summariesPushdownFiltered
// itself fell back to unfiltered summaries (mock/non-memdb path), we
// re-apply the filter here so the count is still correct.
func (svc *AudiobookService) countSummariesPushdownFiltered(filter database.BookSummaryFilter) (int, error) {
	if cs, ok := database.AsCapability[countingFilteredStore](svc.store); ok {
		return cs.CountBookSummariesFiltered(filter)
	}
	summaries, didPushdown, err := svc.summariesPushdownFiltered(0, 0, filter)
	if err != nil {
		return 0, err
	}
	if didPushdown {
		return len(summaries), nil
	}
	// Store fell back to unfiltered set; apply the filter manually so
	// the count is still correct. Only the fields the BookSummary
	// projects from Book are inspectable here.
	n := 0
	for _, s := range summaries {
		if filter.ExcludeQuarantined && s.QuarantinedAt != nil {
			continue
		}
		if filter.IsPrimaryVersion != nil {
			eff := database.EffectiveIsPrimaryVersion(s.IsPrimaryVersion)
			if eff != *filter.IsPrimaryVersion {
				continue
			}
		}
		if filter.LibraryState != "" {
			ls := ""
			if s.LibraryState != nil {
				ls = *s.LibraryState
			}
			if ls != filter.LibraryState {
				continue
			}
		}
		if filter.ReviewStatus != "" {
			rs := ""
			if s.MetadataReviewStatus != nil {
				rs = *s.MetadataReviewStatus
			}
			if !strings.EqualFold(rs, filter.ReviewStatus) {
				continue
			}
		}
		if filter.RestrictToIDs != nil {
			if _, ok := filter.RestrictToIDs[s.ID]; !ok {
				continue
			}
		}
		// Predicate inspects *Book, but the fallback only has summaries.
		// In the rare fallback case with a complex predicate, accept that
		// the count may be approximate — production path uses memdb and
		// doesn't hit this branch.
		n++
	}
	return n, nil
}

// buildBookSummaryFilter translates service-level ListFilters into a
// database.BookSummaryFilter the memdb walker can apply in-loop.
// Returns ok=false when any component CAN'T be pushed down (non-title
// sort, fingerprint filters), and the caller falls back to the old
// fetch-all-then-filter path.
//
// pebbleLookups is non-nil when the predicate may invoke a Pebble
// fallback for memdb-stripped fields (description / version_notes /
// book_sig_v1). The caller can DEBUG-log *pebbleLookups after the
// walker returns to surface the cost of D3 fallback queries.
func (svc *AudiobookService) buildBookSummaryFilter(f ListFilters, sortAsc bool, budget *querygrammar.Budget) (database.BookSummaryFilter, bool) {
	bsf, ok, _ := svc.buildBookSummaryFilterWithLookupCount(f, sortAsc, budget)
	return bsf, ok
}

func (svc *AudiobookService) buildBookSummaryFilterWithLookupCount(f ListFilters, sortAsc bool, budget *querygrammar.Budget) (database.BookSummaryFilter, bool, *int64) {
	// Non-title sorts: the memdb walker still applies all other filter predicates
	// (IsPrimary, LibraryState, RestrictToIDs, Predicate) and returns the
	// filtered subset; the caller applySorting sorts that smaller slice in
	// memory. Previously this fell back to an unfiltered full-corpus fetch.
	// Fingerprint/coverage: FingerprintStatus and CoveragePercent are
	// denormalized on the Book record, so they can be pushed as in-loop
	// predicates without extra I/O.

	// Tag intersection → ID set. Empty set ⇒ no matches (walker short-circuits).
	//
	// Seeded from f.RestrictToIDs so a caller-supplied ID set (the
	// has_file_errors / quick-query fast paths) is ANDed with the tags rather
	// than replacing them or being replaced by them. The loop below mutates
	// this map with delete(), so copy rather than aliasing the caller's set.
	// A non-nil empty seed stays non-nil empty, which is the "no book is
	// eligible" signal the walkers short-circuit on.
	var restrictIDs map[string]struct{}
	if f.RestrictToIDs != nil {
		restrictIDs = make(map[string]struct{}, len(f.RestrictToIDs))
		for id := range f.RestrictToIDs {
			restrictIDs[id] = struct{}{}
		}
	}
	tagsToMatch := f.Tags
	if len(tagsToMatch) == 0 && f.Tag != "" {
		tagsToMatch = []string{f.Tag}
	}
	for _, tag := range tagsToMatch {
		if tag == "" {
			continue
		}
		ids, err := svc.store.GetBooksByTag(tag)
		if err != nil {
			return database.BookSummaryFilter{}, false, nil
		}
		cur := make(map[string]struct{}, len(ids))
		for _, id := range ids {
			cur[id] = struct{}{}
		}
		if restrictIDs == nil {
			restrictIDs = cur
		} else {
			for id := range restrictIDs {
				if _, ok := cur[id]; !ok {
					delete(restrictIDs, id)
				}
			}
		}
		if len(restrictIDs) == 0 {
			break
		}
	}

	// Pluck exact-match positive FieldFilters for indexed columns; the
	// rest run via the predicate closure on surviving rows only.
	libraryState := f.LibraryState
	reviewStatus := ""
	var markedForDeletion *bool
	remainingFF := make([]FieldFilter, 0, len(f.FieldFilters))
	for _, ff := range f.FieldFilters {
		// Only a plain literal may be plucked: the store compares these
		// exact-match (strings.EqualFold), so review:/^no/ or
		// library_state:org* pushed down would be compared as literal text
		// and return 0 books — the same silent-zero this grammar exists to
		// end. Regex/glob/quoted values stay on the predicate.
		plain := !ff.Quoted && querygrammar.IsPlainLiteral(ff.Value, false)
		if plain && !ff.Negated && (ff.Field == "review" || ff.Field == "metadata_review_status") && reviewStatus == "" {
			reviewStatus = ff.Value
			continue
		}
		if plain && !ff.Negated && ff.Field == "library_state" && libraryState == "" {
			libraryState = ff.Value
			continue
		}
		// marked_for_deletion MUST be plucked rather than left to the
		// predicate. The store excludes soft-deleted rows before any predicate
		// runs, so a post-filter asking for them is asking an already-live-only
		// set and can only ever answer zero — which is how the endpoint came to
		// report count:0 for a library holding 3,953 trashed books. Setting the
		// store filter's tri-state is what puts those rows in front of the
		// filter in the first place.
		if !ff.Negated && ff.Field == "marked_for_deletion" && markedForDeletion == nil {
			if want, err := strconv.ParseBool(ff.Value); err == nil {
				markedForDeletion = &want
				continue
			}
			// Unparseable value: leave it in remainingFF so the ordinary
			// matcher rejects the row, rather than silently widening the scan
			// to include the trash on the strength of a malformed filter.
		}
		remainingFF = append(remainingFF, ff)
	}

	var predicate func(*database.Book) bool
	var pebbleLookupsPtr *int64
	hasPerUser := len(f.PerUserFilters) > 0 && f.UserID != ""
	hasFPFilters := f.FingerprintStatus != "" || f.CoveragePercentMin != nil || f.CoveragePercentMax != nil
	if len(remainingFF) > 0 || hasPerUser || hasFPFilters {
		store := svc.store
		stateOf := svc.viewerStateReader(context.Background(), f.UserID)
		// Per-user filters are built ONCE for the walk, with one "now" for every
		// row. A parse failure (a bypassed boundary: the entry points validate)
		// fails closed below, like a field filter that did not compile.
		perUserM, perUserErr := newPerUserMatcher(f.PerUserFilters)
		if perUserErr != nil && hasPerUser {
			filterCompiledLog.Error("per-user filter reached the matcher without validation; matching nothing: err=%v", perUserErr)
		}
		fpStatus := f.FingerprintStatus
		fpCovMin := f.CoveragePercentMin
		fpCovMax := f.CoveragePercentMax
		// Compile every value ONCE for the whole walk, not per row.
		compiledFF, compiledOK := mustCompileForPredicate(remainingFF)
		// The predicate cannot return an error, so a spent budget makes it
		// match nothing; the caller checks budget.Err() after the walk and
		// discards the result (queryAudiobooks, CountAudiobooksFiltered).
		withBudget(compiledFF, budget)
		cheapFF, strippedFF := splitCompiledFilters(compiledFF)
		if len(strippedFF) > 0 {
			slog.Debug("predicate uses stripped-field Pebble fallback",
				"stripped_fields", strippedCompiledFieldNames(strippedFF),
				"cheap_filter_count", len(cheapFF))
		}
		authorNames, seriesNames, credits := svc.buildAuthorSeriesNameMaps(remainingFF)
		rtFn := svc.runtimeFuncFor(remainingFF)
		// Per-query Pebble-lookup counter + once-per-query warn for
		// nil/err. The walker invokes the predicate row-by-row on the
		// caller's goroutine, so a plain int64 + sync.Once captured in the
		// closure is safe. Pointer is returned so the caller can DEBUG-log
		// the total after the walker returns.
		pebbleLookups := new(int64)
		// One scratch Book per predicate (the walker calls it on one goroutine).
		var scratch database.Book
		var warnOnce sync.Once
		warnFn := func(id string, err error) {
			warnOnce.Do(func() {
				slog.Warn("predicate stripped-field Pebble fallback: GetBookByID failed; dropping row",
					"book_id", id, "err", err)
			})
		}
		fetchFull := func(id string) (*database.Book, error) {
			return store.GetBookByID(id)
		}
		predicate = func(b *database.Book) bool {
			if !compiledOK {
				return false // fail closed; see mustCompileForPredicate
			}
			if len(remainingFF) > 0 {
				if !matchesFieldFiltersWithStrippedFallback(b, cheapFF, strippedFF, fetchFull, pebbleLookups, warnFn, authorNames, seriesNames, credits, rtFn, &scratch) {
					return false
				}
			}
			if hasPerUser {
				if perUserErr != nil {
					return false // fail closed; see above
				}
				if !perUserM.matches(stateOf(b.ID)) {
					return false
				}
			}
			// FingerprintStatus and CoveragePercent are denormalized on the
			// Book record so they're available without a BookFile lookup.
			if fpStatus != "" && b.FingerprintStatus != fpStatus {
				return false
			}
			if fpCovMin != nil && b.CoveragePercent < *fpCovMin {
				return false
			}
			if fpCovMax != nil && b.CoveragePercent > *fpCovMax {
				return false
			}
			return true
		}
		pebbleLookupsPtr = pebbleLookups
	}

	bsf := database.BookSummaryFilter{
		IsPrimaryVersion:   f.IsPrimaryVersion,
		ExcludeQuarantined: f.ExcludeQuarantined,
		LibraryState:       libraryState,
		ReviewStatus:       reviewStatus,
		RestrictToIDs:      restrictIDs,
		MarkedForDeletion:  markedForDeletion,
		Predicate:          predicate,

		ExcludeHiddenFromOthers: f.ExcludeHiddenFromOthers,
		ExcludeExplicit:         f.ExcludeExplicit,
		SharedWithViewer:        f.SharedWithViewer,
	}
	// Hand the store the sort whenever it can honor it, not just for title.
	// The store chooses the page from the ORDERED match set; we cannot, because
	// what comes back is []BookSummary and BookSummary drops most sortable
	// fields (author, series, year, genre, language, publisher, codec, quality,
	// edition, bitrate, sample_rate). Sorting those here compares "" to "" on
	// every row and silently returns the input order — measured at 13 of the 23
	// keys in bookSortComparators before this changed. See
	// docs/audits/2026-08-25-author-series-sort-degenerate.md.
	//
	// Gating on "title" alone meant the store was never even told which sort
	// was requested, so its own ordered path could not run.
	if database.CanSortBooksBy(f.SortBy) {
		bsf.SortBy = f.SortBy
		bsf.SortAscending = sortAsc
	}
	return bsf, true, pebbleLookupsPtr
}

// splitMultipleNames delegates to util.SplitCreditNames, the single source of
// truth for author/narrator credit splitting. This used to be a local
// strings.Split(name, " & "), duplicated verbatim in
// internal/server/handlers/operations/handler.go; both copies are gone.
func splitMultipleNames(name string) []string {
	return util.SplitCreditNames(name)
}

// FetchBookFilesForBooks performs the targeted batch fetch via memdb's
// book_id index, with the same unwrap + fallback semantics as the original
// aggregateFileMetadata. Returns a non-nil map (possibly empty) so callers
// can safely range over it without nil checks.
//
// Core-typed (STOREFID): returns BookFileCore, not BookFile. Every current
// consumer of this map (duration/file-size aggregation, fingerprint_status
// badge via fingerprint.FileWithFingerprint) only reads light/retained
// fields, so this is not a behavior change — see
// docs/specs/2026-07-05-store-getter-fidelity-unification.md. A future
// caller that needs a heavy fingerprint-diagnostic field must fetch it via
// svc.store.GetBookFiles(bookID) instead of adding it here.
func (svc *AudiobookService) FetchBookFilesForBooks(books []database.Book) map[string][]database.BookFileCore {
	if svc.store == nil || len(books) == 0 {
		return map[string][]database.BookFileCore{}
	}
	bookIDs := make([]string, 0, len(books))
	for _, b := range books {
		bookIDs = append(bookIDs, b.ID)
	}

	type batchFilesStore interface {
		GetBookFilesForIDsCore(ids []string) (map[string][]database.BookFileCore, error)
	}
	var filesByBookID map[string][]database.BookFileCore
	if fs, ok := database.AsCapability[batchFilesStore](svc.store); ok {
		if m, err := fs.GetBookFilesForIDsCore(bookIDs); err == nil {
			filesByBookID = m
		}
	}
	if filesByBookID == nil {
		// Store doesn't expose the batched method — fall back to per-book
		// fetch. Slow (N+1) but bounded by len(books) (typically 20).
		filesByBookID = make(map[string][]database.BookFileCore, len(books))
		for _, id := range bookIDs {
			files, err := svc.store.GetBookFiles(id)
			if err != nil {
				slog.Warn("FetchBookFilesForBooks: GetBookFiles failed", "book_id", id, "err", err)
				continue
			}
			cores := make([]database.BookFileCore, len(files))
			for i, f := range files {
				cores[i] = f.Core()
			}
			filesByBookID[id] = cores
		}
	}
	return filesByBookID
}

// aggregateFileMetadataWithFiles applies duration/file-size aggregation
// using a pre-fetched files map. Skips the GetBookFilesForIDsCore call,
// allowing callers that already have the map to reuse it.
//
// Only the rows database.OwnFolderFiles counts are summed, as in the stored
// Book.Duration and the Audiobookshelf track list. Summing every present row
// listed a book kept twice at double its length. Missing rows take part in
// choosing the copy to count but are not summed: the list shows what is on disk.
func (svc *AudiobookService) aggregateFileMetadataWithFiles(books []database.Book, filesByBookID map[string][]database.BookFileCore) {
	if len(books) == 0 {
		return
	}
	if filesByBookID == nil {
		filesByBookID = map[string][]database.BookFileCore{}
	}

	bookIDMap := make(map[string]int, len(books))
	for i, b := range books {
		bookIDMap[b.ID] = i
	}

	aggregates := make(map[string]*struct {
		totalDuration int
		totalSize     int64
	}, len(books))
	for _, b := range books {
		aggregates[b.ID] = &struct {
			totalDuration int
			totalSize     int64
		}{}
	}

	for bookID, files := range filesByBookID {
		agg, ok := aggregates[bookID]
		if !ok {
			continue
		}
		idx, ok := bookIDMap[bookID]
		if !ok {
			continue
		}
		rows := make([]database.BookFile, len(files))
		for i := range files {
			rows[i] = files[i].AsBookFile()
		}
		for _, f := range database.OwnFolderFiles(&books[idx], rows) {
			if f.Missing {
				continue
			}
			// 🔴 NEVER DIVIDE UNCONDITIONALLY. This was `f.Duration / 1000` on the
			// assumption that BookFile.Duration is milliseconds. It is SECONDS by
			// convention (see database/duration_sanity.go) — only ~2% of rows are
			// milliseconds, from the iTunes importer.
			//
			// So this divided correct values by 1000, and because it truncated per
			// row BEFORE summing, every file shorter than 1000 s contributed
			// exactly 0. Hyperion listed 20 s against a stored 174,658 s, and
			// 25,938 of 44,886 books showed an implausibly small duration — every
			// one of them a book that HAS files, while the "plausible" ones were
			// books with none, which skip this loop entirely.
			//
			// NormalizeDurationSec divides only when the file's implied bitrate
			// proves the value is milliseconds, so a correct row passes through
			// untouched and a genuine ms row is still repaired.
			if sec, ok := f.DurationSec(); ok {
				agg.totalDuration += database.NormalizeDurationSec(f.FileSize, sec)
			}
			agg.totalSize += f.FileSize
		}
		books[idx].Duration = &agg.totalDuration
		books[idx].FileSize = &agg.totalSize
	}
}
