// file: internal/server/mcp/deps.go
// guid: 9a91b412-06b3-49cb-af76-f8831210b7a0

package mcp

import (
	"context"

	"github.com/gin-gonic/gin"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// Library lists books. Its answers follow the filters' audience.
type Library interface {
	GetAudiobooksPage(ctx context.Context, limit, offset int, search string, authorID, seriesID *int, filters ...audiobooks.ListFilters) ([]database.Book, int, audiobooks.SearchMeta, error)
	CountAudiobooksFiltered(ctx context.Context, filters audiobooks.ListFilters) (int, error)
	EnrichAudiobooksWithNames(books []database.Book) []audiobooks.AudiobookDetail
}

// Store is what the tools read directly. A tool that reads a book here checks
// the caller may see it (Call.book).
type Store interface {
	GetBookByID(id string) (*database.Book, error)
	GetAuthorsByBookIDs(ctx context.Context, bookIDs []string) (map[string][]database.Author, error)
	GetNarratorsByBookIDs(ctx context.Context, bookIDs []string) (map[string][]database.Narrator, error)
	GetUserBookState(userID, bookID string) (*database.UserBookState, error)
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
}
