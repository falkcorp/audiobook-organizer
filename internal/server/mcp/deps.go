// file: internal/server/mcp/deps.go
// guid: 9a91b412-06b3-49cb-af76-f8831210b7a0

package mcp

import (
	"context"

	"github.com/gin-gonic/gin"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/playlist"
	"github.com/falkcorp/audiobook-organizer/internal/readinghistory"
	"github.com/falkcorp/audiobook-organizer/internal/readstatus"
)

// Library lists books. Its answers follow the filters' audience.
type Library interface {
	GetAudiobooksPage(ctx context.Context, limit, offset int, search string, authorID, seriesID *int, filters ...audiobooks.ListFilters) ([]database.Book, int, audiobooks.SearchMeta, error)
	CountAudiobooksFiltered(ctx context.Context, filters audiobooks.ListFilters) (int, error)
	EnrichAudiobooksWithNames(books []database.Book) []audiobooks.AudiobookDetail
	ListAllUserTags() ([]database.TagWithCount, error)
}

// Store is what the tools read directly. A tool that reads a book here checks
// the caller may see it (Call.book).
type Store interface {
	readinghistory.Store
	readstatus.Store
	AccessStore
	EditStore
	GetBookByID(id string) (*database.Book, error)
}

// Names lists the people and series of the library, without the ones only
// hidden books have. The answers are shared: a tool never changes them.
type Names interface {
	AuthorList(ctx context.Context) (*audiobooks.AuthorWithCountListResponse, error)
	SeriesList(ctx context.Context) (*audiobooks.SeriesWithCountsResponse, error)
	NarratorList(ctx context.Context) ([]database.Narrator, error)
}

// Deps is what the server hands the endpoint.
type Deps struct {
	Version string
	// Enabled reads the setting, per request; nil is off.
	Enabled func() bool
	// Caller says who a request acts as. The result must not hold c: a call can
	// outlive the request that carried it.
	Caller  func(c *gin.Context) Caller
	Library Library
	Store   Store
	Names   Names
	// Elsewhere lists books read outside the library; nil is none.
	Elsewhere readinghistory.ElsewhereStore
	Playlists *playlist.Service
	Editor    Editor
	Importer  Importer
}
