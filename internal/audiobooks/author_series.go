// file: internal/audiobooks/author_series.go
// guid: f6a7b8c9-d0e1-2f3a-4b5c-6d7e8f9a0b1c

package audiobooks

import (
	"slices"

	"github.com/falkcorp/audiobook-organizer/internal/audience"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// authorReadModel is the author half of what AuthorSeriesService reads: the
// authors themselves plus the aggregates the list endpoint enriches them with.
type authorReadModel interface {
	GetAllAuthors() ([]database.Author, error)
	GetAuthorByID(id int) (*database.Author, error)
	GetAllAuthorAliases() ([]database.AuthorAlias, error)
	GetAllAuthorBookCounts() (map[int]int, error)
	GetAllAuthorFileCounts() (map[int]int, error)
}

// seriesReadModel is the series half, in the same shape.
type seriesReadModel interface {
	GetAllSeries() ([]database.Series, error)
	GetSeriesByID(id int) (*database.Series, error)
	GetAllSeriesBookCounts() (map[int]int, error)
	GetAllSeriesFileCounts() (map[int]int, error)
}

// authorSeriesStore is the narrow slice of database.Store this service uses.
//
// Measured with an empty-interface compiler probe: 9 methods. It previously
// embedded database.AuthorReader and database.SeriesReader wholesale. Listing
// the 9 flat would itself trip the width linter, so they are grouped by the two
// entities the service actually reads.
type authorSeriesStore interface {
	authorReadModel
	seriesReadModel
}

// authorDetailReadModel is what one author's row is worked out from: reads that
// cost that author's books, not the library's.
type authorDetailReadModel interface {
	GetBooksByAuthorIDCore(authorID int) ([]database.BookCore, error)
	GetBookAuthors(bookID string) ([]database.BookAuthor, error)
	GetBookFilesForIDsCore(bookIDs []string) (map[string][]database.BookFileCore, error)
	GetAuthorAliases(authorID int) ([]database.AuthorAlias, error)
}

// authorSeriesServiceStore is everything the service reads: the list
// aggregates, and one author's detail.
type authorSeriesServiceStore interface {
	authorSeriesStore
	authorDetailReadModel
}

type AuthorSeriesService struct {
	db authorSeriesServiceStore
}

func NewAuthorSeriesService(db authorSeriesServiceStore) *AuthorSeriesService {
	return &AuthorSeriesService{db: db}
}

// AuthorWithCount enriches an Author with book count, file count, and aliases.
type AuthorWithCount struct {
	ID        int                    `json:"id"`
	Name      string                 `json:"name"`
	BookCount int                    `json:"book_count"`
	FileCount int                    `json:"file_count"`
	Aliases   []database.AuthorAlias `json:"aliases"`
}

type AuthorListResponse struct {
	Items []database.Author `json:"items"`
	Count int               `json:"count"`
}

// AuthorWithCountListResponse is the GET /authors body.
//
// Count is how many authors MATCH the request's filter and search across every
// page (it equals Total when nothing narrows the list). Total is the size of
// the whole authors table, so a paged client can say "12 of 17,477" without a
// second request. Items is only the requested page when limit/offset are sent.
type AuthorWithCountListResponse struct {
	Items []AuthorWithCount `json:"items"`
	Count int               `json:"count"`
	Total int               `json:"total"`
}

// SeriesWithCount extends Series with book count, file count, and author name.
type SeriesWithCount struct {
	database.Series
	BookCount  int    `json:"book_count"`
	FileCount  int    `json:"file_count"`
	AuthorName string `json:"author_name,omitempty"`
}

type SeriesListResponse struct {
	Items []database.Series `json:"items"`
	Count int               `json:"count"`
}

// SeriesWithCountsResponse is the GET /series body. Count and Total mean what
// they mean on AuthorWithCountListResponse: Count matches the request's filter
// and search across every page, Total is the whole table.
type SeriesWithCountsResponse struct {
	Items []SeriesWithCount `json:"items"`
	Count int               `json:"count"`
	Total int               `json:"total"`
}

func (as *AuthorSeriesService) ListAuthors() (*AuthorListResponse, error) {
	authors, err := as.db.GetAllAuthors()
	if err != nil {
		return nil, err
	}
	if authors == nil {
		authors = []database.Author{}
	}
	return &AuthorListResponse{
		Items: authors,
		Count: len(authors),
	}, nil
}

// ListAuthorsWithCounts returns all authors enriched with book counts and aliases.
func (as *AuthorSeriesService) ListAuthorsWithCounts() (*AuthorWithCountListResponse, error) {
	authors, err := as.db.GetAllAuthors()
	if err != nil {
		return nil, err
	}
	if authors == nil {
		authors = []database.Author{}
	}

	bookCounts, err := as.db.GetAllAuthorBookCounts()
	if err != nil {
		return nil, err
	}

	fileCounts, _ := as.db.GetAllAuthorFileCounts()
	if fileCounts == nil {
		fileCounts = map[int]int{}
	}

	allAliases, err := as.db.GetAllAuthorAliases()
	if err != nil {
		return nil, err
	}

	aliasesByAuthor := make(map[int][]database.AuthorAlias)
	for _, alias := range allAliases {
		aliasesByAuthor[alias.AuthorID] = append(aliasesByAuthor[alias.AuthorID], alias)
	}

	items := make([]AuthorWithCount, len(authors))
	for i, a := range authors {
		aliases := aliasesByAuthor[a.ID]
		if aliases == nil {
			aliases = []database.AuthorAlias{}
		}
		items[i] = AuthorWithCount{
			ID:        a.ID,
			Name:      a.Name,
			BookCount: bookCounts[a.ID],
			FileCount: fileCounts[a.ID],
			Aliases:   aliases,
		}
	}

	return &AuthorWithCountListResponse{
		Items: items,
		Count: len(items),
		Total: len(items),
	}, nil
}

// AuthorWithCounts returns the row ListAuthorsWithCounts would hold for one
// author, narrowed to aud as Excluded.NarrowAuthors narrows the list, without
// building the list. nil means the list has no such row: no author has that id
// (a merged-away id included), or aud may see none of the author's books.
//
// The list's aggregates read every book and every file. Before the in-memory
// index is published after a restart that took almost 2 minutes for one author
// (#5877); this reads the author's own books, credits and files.
//
// The counting rules are the aggregates' own. Books: a book counts for the
// authors on its credit rows, and for Book.AuthorID only when it has none.
// Files: a book's files count for Book.AuthorID, missing and retired files do
// not count, and a book left with none counts as one file.
func (as *AuthorSeriesService) AuthorWithCounts(authorID int, aud audience.Audience) (*AuthorWithCount, error) {
	author, err := as.db.GetAuthorByID(authorID)
	if err != nil {
		return nil, err
	}
	// GetAuthorByID follows a merge to the surviving author; the list has no
	// row under the old id.
	if author == nil || author.ID != authorID {
		return nil, nil
	}

	// Every live primary book linked by a credit row OR by Book.AuthorID: a
	// superset of what either count includes.
	books, err := as.db.GetBooksByAuthorIDCore(authorID)
	if err != nil {
		return nil, err
	}
	out := &AuthorWithCount{ID: author.ID, Name: author.Name}
	hidden := 0
	var fileBookIDs []string
	for i := range books {
		b := books[i].ToBook()
		ownsFiles := b.AuthorID != nil && *b.AuthorID == authorID
		if ownsFiles {
			fileBookIDs = append(fileBookIDs, b.ID)
		}
		credits, err := as.db.GetBookAuthors(b.ID)
		if err != nil {
			return nil, err
		}
		credited := slices.ContainsFunc(credits, func(c database.BookAuthor) bool { return c.AuthorID == authorID })
		if !credited && (len(credits) > 0 || !ownsFiles) {
			continue
		}
		if aud.Allows(&b) {
			out.BookCount++
		} else {
			hidden++
		}
	}
	if hidden > 0 && out.BookCount == 0 {
		return nil, nil
	}

	files, err := as.db.GetBookFilesForIDsCore(fileBookIDs)
	if err != nil {
		return nil, err
	}
	for _, id := range fileBookIDs {
		present := 0
		for i := range files[id] {
			if !files[id][i].Missing {
				present++
			}
		}
		out.FileCount += max(present, 1)
	}

	if out.Aliases, err = as.db.GetAuthorAliases(authorID); err != nil {
		return nil, err
	}
	if out.Aliases == nil {
		out.Aliases = []database.AuthorAlias{}
	}
	return out, nil
}

func (as *AuthorSeriesService) ListSeries() (*SeriesListResponse, error) {
	series, err := as.db.GetAllSeries()
	if err != nil {
		return nil, err
	}
	if series == nil {
		series = []database.Series{}
	}
	return &SeriesListResponse{
		Items: series,
		Count: len(series),
	}, nil
}

// ListSeriesWithCounts returns all series enriched with book counts and author names.
func (as *AuthorSeriesService) ListSeriesWithCounts() (*SeriesWithCountsResponse, error) {
	series, err := as.db.GetAllSeries()
	if err != nil {
		return nil, err
	}
	if series == nil {
		series = []database.Series{}
	}

	counts, err := as.db.GetAllSeriesBookCounts()
	if err != nil {
		return nil, err
	}

	fileCounts, _ := as.db.GetAllSeriesFileCounts()
	if fileCounts == nil {
		fileCounts = map[int]int{}
	}

	authors, _ := as.db.GetAllAuthors()
	authorMap := make(map[int]string, len(authors))
	for _, a := range authors {
		authorMap[a.ID] = a.Name
	}

	items := make([]SeriesWithCount, 0, len(series))
	for _, s := range series {
		swc := SeriesWithCount{
			Series:    s,
			BookCount: counts[s.ID],
			FileCount: fileCounts[s.ID],
		}
		if s.AuthorID != nil {
			swc.AuthorName = authorMap[*s.AuthorID]
		}
		items = append(items, swc)
	}

	return &SeriesWithCountsResponse{
		Items: items,
		Count: len(items),
		Total: len(items),
	}, nil
}
