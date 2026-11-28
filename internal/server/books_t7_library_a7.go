// file: internal/server/books_t7_library_a7.go
// version: 1.0.1
// guid: 6c2f8a14-3d97-4e50-b1a8-9f4e7d02c563
// last-edited: 2026-11-28

package server

// Group A's seventh cluster: entities.author-reclassify. The core
// (entities.ReclassifyAuthorAsNarrator) makes every write through the writer
// the kind hands it, one store call each, so each is gated with the row of its
// own store method over the server's store, as headAuthorReclassifyWriter and
// authorReclassifyPair call them. The four reads are the store's own.

import (
	"context"
	"strconv"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/writer"
	"github.com/falkcorp/audiobook-organizer/internal/maintenance/resources"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
)

// booksT7AuthorReclassifyRows are the rows of the reclassify's gated methods,
// each the shared table's row of the store method of the same name. The core's
// writes, with where the trace found each (ReclassifyAuthorAsNarrator,
// handlers/entities/reclassify.go):
//   - CreateNarrator (:157): the narrator row: books;
//   - SetBookNarrators (:289) and SetBookAuthors (:260): the credit lists of a
//     book: books and authors;
//   - ModifyBook, through repointPrimaryAuthor (:432): the book's primary author
//     column: books, metadata_cache, indexes (it changes the search identity);
//   - CreateAuthor, through unknownAuthor (:375): the Unknown Author placeholder a
//     book falls back on when the reclassified author was its only one: authors;
//   - CreateOperationChange, through the journal (ReclassifyJournal.step, :88): the
//     undo row, operations. It is built with the series rename's cluster;
//   - DeleteAuthor (:352): the author row, its aliases and the junction sweep:
//     authors, books, metadata_cache, indexes.
//
// HEAD declared books, authors and operations: indexes and metadata_cache are
// the under-declarations (the primary repoint and the author delete both
// recompute the books' derived rows).
func booksT7AuthorReclassifyRows() writer.Rows {
	shared := writer.SharedRows()
	rows := writer.Rows{}
	for _, m := range []string{"CreateNarrator", "DeleteAuthor", "ModifyBook", "SetBookAuthors", "SetBookNarrators"} {
		rows[m] = shared[m]
	}
	return rows
}

// booksT7AuthorReclassifyRow is the union of the rows of every write the core can
// make (the five above, CreateAuthor and CreateOperationChange): what the kind
// declares.
func booksT7AuthorReclassifyRow() []ops.Resource {
	shared := writer.SharedRows()
	rows := booksT7AuthorReclassifyRows()
	return resources.Union(rows["CreateNarrator"], rows["DeleteAuthor"], rows["ModifyBook"], rows["SetBookAuthors"],
		rows["SetBookNarrators"], shared["CreateAuthor"], shared["CreateOperationChange"])
}

// booksT7LibraryRowsA7 are this file's gated methods, by method.
func booksT7LibraryRowsA7() writer.Rows { return booksT7AuthorReclassifyRows() }

// GetAuthorAliases, GetBookNarrators, GetBooksByAuthorIDForRelinkCore and
// GetNarratorByName read the server's store as authorReclassifyPair does.
func (a *booksT7Store) GetAuthorAliases(authorID int) ([]database.AuthorAlias, error) {
	if err := a.a.need("GetAuthorAliases", "store"); err != nil {
		return nil, err
	}
	return a.a.s.store.GetAuthorAliases(authorID)
}

func (a *booksT7Store) GetBookNarrators(bookID string) ([]database.BookNarrator, error) {
	if err := a.a.need("GetBookNarrators", "store"); err != nil {
		return nil, err
	}
	return a.a.s.store.GetBookNarrators(bookID)
}

func (a *booksT7Store) GetBooksByAuthorIDForRelinkCore(authorID int) ([]database.BookCore, error) {
	if err := a.a.need("GetBooksByAuthorIDForRelinkCore", "store"); err != nil {
		return nil, err
	}
	return a.a.s.store.GetBooksByAuthorIDForRelinkCore(authorID)
}

func (a *booksT7Store) GetNarratorByName(name string) (*database.Narrator, error) {
	if err := a.a.need("GetNarratorByName", "store"); err != nil {
		return nil, err
	}
	return a.a.s.store.GetNarratorByName(name)
}

// CreateNarrator adds one narrator row as one gated write.
func (a *booksT7Writer) CreateNarrator(name string) (*database.Narrator, error) {
	if err := a.a.need("CreateNarrator", "store"); err != nil {
		return nil, err
	}
	return writer.Value(context.Background(), a.gate, "CreateNarrator", writer.Ref(string(ops.ResBooks), ""), func() (*database.Narrator, error) {
		return a.a.s.store.CreateNarrator(name)
	})
}

// DeleteAuthor removes one author row as one gated write.
func (a *booksT7Writer) DeleteAuthor(id int) error {
	if err := a.a.need("DeleteAuthor", "store"); err != nil {
		return err
	}
	return a.gate.Err(context.Background(), "DeleteAuthor", writer.Ref(string(ops.ResAuthors), strconv.Itoa(id)), func() error {
		return a.a.s.store.DeleteAuthor(id)
	})
}

// ModifyBook runs a column-scoped book write as one gated write.
func (a *booksT7Writer) ModifyBook(id string, fn func(*database.Book) error) (*database.Book, error) {
	if err := a.a.need("ModifyBook", "store"); err != nil {
		return nil, err
	}
	return writer.Value(context.Background(), a.gate, "ModifyBook", writer.Ref(string(ops.ResBooks), id), func() (*database.Book, error) {
		return a.a.s.store.ModifyBook(id, fn)
	})
}

// SetBookAuthors replaces a book's ordered author credits as one gated write.
func (a *booksT7Writer) SetBookAuthors(bookID string, authors []database.BookAuthor) error {
	if err := a.a.need("SetBookAuthors", "store"); err != nil {
		return err
	}
	return a.gate.Err(context.Background(), "SetBookAuthors", writer.Ref(string(ops.ResBooks), bookID), func() error {
		return a.a.s.store.SetBookAuthors(bookID, authors)
	})
}

// SetBookNarrators replaces a book's ordered narrator credits as one gated write.
func (a *booksT7Writer) SetBookNarrators(bookID string, narrators []database.BookNarrator) error {
	if err := a.a.need("SetBookNarrators", "store"); err != nil {
		return err
	}
	return a.gate.Err(context.Background(), "SetBookNarrators", writer.Ref(string(ops.ResBooks), bookID), func() error {
		return a.a.s.store.SetBookNarrators(bookID, narrators)
	})
}

// InvalidateAuthorCaches drops every cached duplicate list and the authors list
// cache, as headAIScanApply does. headAuthorReclassifyWriter dropped only the
// author-duplicates entry of the dedup cache; one adapter method serves both kinds,
// so it drops the wider set: an over-dropped cache entry is recomputed on its next
// read and is never wrong. The drop is in memory and writes no row, so it is not
// gated.
func (a *booksT7Writer) InvalidateAuthorCaches() {
	headAIScanApply{s: a.a.s}.InvalidateAuthorCaches()
}

func init() {
	for _, m := range []string{
		"GetAuthorAliases", "GetBookNarrators", "GetBooksByAuthorIDForRelinkCore", "GetNarratorByName",
		"CreateNarrator", "DeleteAuthor", "ModifyBook", "SetBookAuthors", "SetBookNarrators", "InvalidateAuthorCaches",
	} {
		booksT7Built[m] = true
	}
}
