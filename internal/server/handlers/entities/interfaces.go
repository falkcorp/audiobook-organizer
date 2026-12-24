// file: internal/server/handlers/entities/interfaces.go
// guid: 43710377-fdb3-490c-872e-fd03309163be

// Narrow dependency interfaces for the entities domain handlers (authors,
// series, narrators, works). Each interface lists only the methods the
// handlers actually call so package entities stays decoupled from the concrete
// service / store / registry implementations and avoids importing package
// server (which would create an import cycle).

package entities

import (
	"context"
	"github.com/falkcorp/audiobook-organizer/internal/audience"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/work"
)

// AuthorEntityStore covers author CRUD.
type AuthorEntityStore interface {
	// Authors
	CountAuthors() (int, error)
	CreateAuthor(name string) (*database.Author, error)
	GetAuthorByID(id int) (*database.Author, error)
	GetAuthorByName(name string) (*database.Author, error)
	UpdateAuthorName(id int, name string) error
	DeleteAuthor(id int) error
	// GetAuthorTombstone resolves a merged-away author id to its canonical id
	// (0 when none). Needed by AuditAuthorRefs to tell a SELF-HEALING reference
	// from a genuinely dangling one -- GetAuthorByID follows the redirect and so
	// cannot distinguish them on its own.
	GetAuthorTombstone(oldID int) (int, error)
}

// AuthorAliasEntityStore covers author aliases.
type AuthorAliasEntityStore interface {
	GetAuthorAliases(authorID int) ([]database.AuthorAlias, error)
	CreateAuthorAlias(authorID int, aliasName string, aliasType string) (*database.AuthorAlias, error)
	DeleteAuthorAlias(id int) error
}

// BookLinkStore reads and writes the links between books and their contributors or series.
type BookLinkStore interface {
	// GetBooksByAuthorIDCore is Core-typed (STOREFID P3-W2) — see
	// docs/specs/2026-07-05-store-getter-fidelity-unification.md.
	GetBooksByAuthorIDCore(authorID int) ([]database.BookCore, error)
	// GetBooksByAuthorIDWithRoleCore is Core-typed (STOREFID P3-W2b) — see
	// docs/specs/2026-07-05-store-getter-fidelity-unification.md.
	GetBooksByAuthorIDWithRoleCore(authorID int) ([]database.BookCore, error)
	// GetBooksByAuthorIDForRelinkCore is the WithRole getter with the trash
	// included: the relink list for split and reclassify, which delete the
	// author afterwards.
	GetBooksByAuthorIDForRelinkCore(authorID int) ([]database.BookCore, error)
	// Book authors / narrators join tables
	GetBookAuthors(bookID string) ([]database.BookAuthor, error)
	SetBookAuthors(bookID string, authors []database.BookAuthor) error
	GetBookNarrators(bookID string) ([]database.BookNarrator, error)
	SetBookNarrators(bookID string, narrators []database.BookNarrator) error
	// GetBooksBySeriesIDCore is Core-typed (STOREFID W4) — see
	// docs/specs/2026-07-05-store-getter-fidelity-unification.md.
	GetBooksBySeriesIDCore(seriesID int) ([]database.BookCore, error)
}

// BookEntityStore reads and updates the book row itself.
type BookEntityStore interface {
	GetBookByID(id string) (*database.Book, error)
	UpdateBook(id string, book *database.Book) (*database.Book, error)
	// ModifyBook is the column-scoped read-modify-write the author repoint
	// and series split use for the book row (database.BookMutator.ModifyBook).
	ModifyBook(id string, fn func(*database.Book) error) (*database.Book, error)
}

// NarratorEntityStore covers narrator CRUD.
type NarratorEntityStore interface {
	// Narrators
	CreateNarrator(name string) (*database.Narrator, error)
	GetNarratorByName(name string) (*database.Narrator, error)
	ListNarrators() ([]database.Narrator, error)
}

// SeriesEntityStore covers series CRUD.
type SeriesEntityStore interface {
	// Series
	CountSeries() (int, error)
	CreateSeries(name string, authorID *int) (*database.Series, error)
	GetSeriesByID(id int) (*database.Series, error)
	UpdateSeriesName(id int, name string) error
	DeleteSeries(id int) error
}

// WorkEntityStore reads works and their book counts.
type WorkEntityStore interface {
	// Works
	GetAllWorks() ([]database.Work, error)
	GetAllWorkBookCounts() (map[string]int, error)
	GetBooksByWorkID(workID string) ([]database.Book, error)
}

// EntitiesStore is the narrow database.Store subset the entities handlers
// require. The concrete database.Store implementations satisfy it.
//
// Split into the 8 interfaces above on 2026-08-18. This name is retained as
// their composition so the method set is byte-identical and no consumer moves; the
// type checker proves it.
type EntitiesStore interface {
	AuthorEntityStore
	AuthorAliasEntityStore
	BookLinkStore
	BookEntityStore
	NarratorEntityStore
	SeriesEntityStore
	WorkEntityStore
}

// WorkService is the narrow audiobook *work.WorkService subset used by the work
// CRUD handlers.
type WorkService interface {
	ListWorks() (*work.WorkListResponse, error)
	CreateWork(w *database.Work) (*database.Work, error)
	GetWork(id string) (*database.Work, error)
	UpdateWork(id string, w *database.Work) (*database.Work, error)
	DeleteWork(id string) error
}

// AuthorSeriesService is the narrow *audiobooks.AuthorSeriesService subset used
// by the cached author/series list handlers.
type AuthorSeriesService interface {
	ListAuthorsWithCounts() (*audiobooks.AuthorWithCountListResponse, error)
	// AuthorWithCounts is one row of that list as aud sees it, nil when it has none.
	AuthorWithCounts(authorID int, aud audience.Audience) (*audiobooks.AuthorWithCount, error)
	ListSeriesWithCounts() (*audiobooks.SeriesWithCountsResponse, error)
}

// OperationsRegistry is the narrow operations-registry subset the entities
// handlers require. Only EnqueueOp is called (author-merge,
// resolve-production-author and series-rename). The variadic opts param is preserved so the
// concrete *opsregistry.Registry satisfies the interface.
type OperationsRegistry interface {
	EnqueueOp(ctx context.Context, defID string, params any, opts ...opsregistry.EnqueueOption) (string, error)
}
