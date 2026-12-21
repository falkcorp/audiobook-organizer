// file: internal/server/ai_author_reassign_test.go
// guid: 8b1d3f27-6c94-4a05-9e21-3d7f0a58c4b6

package server

import (
	"context"
	"errors"
	"strings"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// fakeReassignStore implements the narrow authorReassignStore surface so the
// test can inject read/write failures per book.
type fakeReassignStore struct {
	books          []database.BookCore
	booksErr       error
	authors        map[string][]database.BookAuthor
	authorsErr     map[string]error
	setErr         map[string]error
	setCalls       map[string][]database.BookAuthor
	ledger         []database.OperationChange
	keepGone       bool
	keepRedirected bool
}

func (f *fakeReassignStore) CreateOperationChange(c *database.OperationChange) error {
	f.ledger = append(f.ledger, *c)
	return nil
}

// ModifyBook: the fixture books carry no primary, so no primary is repointed.
func (f *fakeReassignStore) ModifyBook(string, func(*database.Book) error) (*database.Book, error) {
	return nil, nil
}

// GetAuthorByID: the keep author is live unless keepGone; keepRedirected
// answers with a different row than the one asked for, as a store does when the
// id has been merged away and redirects to its survivor.
func (f *fakeReassignStore) GetAuthorByID(id int) (*database.Author, error) {
	if f.keepGone {
		return nil, nil
	}
	if f.keepRedirected {
		return &database.Author{ID: id + 1, Name: "Synthetic Survivor"}, nil
	}
	return &database.Author{ID: id, Name: "Synthetic Keep"}, nil
}

// GetBookByID: the re-read each book gets under its book lock answers with
// the listed row.
func (f *fakeReassignStore) GetBookByID(id string) (*database.Book, error) {
	for _, b := range f.books {
		if b.ID == id {
			return &database.Book{ID: b.ID, Title: b.Title, AuthorID: b.AuthorID}, nil
		}
	}
	return nil, nil
}

func (f *fakeReassignStore) GetBooksByAuthorIDForRelinkCore(int) ([]database.BookCore, error) {
	return f.books, f.booksErr
}

func (f *fakeReassignStore) GetBookAuthors(bookID string) ([]database.BookAuthor, error) {
	if e := f.authorsErr[bookID]; e != nil {
		return nil, e
	}
	return f.authors[bookID], nil
}

func (f *fakeReassignStore) SetBookAuthors(bookID string, a []database.BookAuthor) error {
	if e := f.setErr[bookID]; e != nil {
		return e
	}
	if f.setCalls == nil {
		f.setCalls = map[string][]database.BookAuthor{}
	}
	f.setCalls[bookID] = a
	return nil
}

const mergeID, keepID = 2, 1

// Happy path: every book crediting mergeID is re-pointed to keepID; no errors,
// so the caller may delete mergeID.
func TestReassignBooksFromAuthor_AllSucceed(t *testing.T) {
	f := &fakeReassignStore{
		books: []database.BookCore{{ID: "b1"}, {ID: "b2"}},
		authors: map[string][]database.BookAuthor{
			"b1": {{BookID: "b1", AuthorID: mergeID, Role: "author"}},
			"b2": {{BookID: "b2", AuthorID: mergeID, Role: "author"}},
		},
	}
	errs, _, booksFailed := reassignBooksFromAuthor(context.Background(), f, "op-reassign", mergeID, keepID)
	if booksFailed != 0 {
		t.Fatalf("booksFailed = %d, want 0", booksFailed)
	}
	if len(errs) != 0 {
		t.Fatalf("expected no errors, got %v", errs)
	}
	for _, id := range []string{"b1", "b2"} {
		got := f.setCalls[id]
		if len(got) != 1 || got[0].AuthorID != keepID {
			t.Errorf("book %s: expected single author re-pointed to keepID %d, got %+v", id, keepID, got)
		}
	}
}

// A failed SetBookAuthors must surface as an error so the caller skips the
// author delete (prevents a dangling BookAuthor row).
func TestReassignBooksFromAuthor_SetFailureBlocksDelete(t *testing.T) {
	f := &fakeReassignStore{
		books: []database.BookCore{{ID: "b1"}, {ID: "b2"}},
		authors: map[string][]database.BookAuthor{
			"b1": {{BookID: "b1", AuthorID: mergeID}},
			"b2": {{BookID: "b2", AuthorID: mergeID}},
		},
		setErr: map[string]error{"b2": errors.New("write failed")},
	}
	errs, _, booksFailed := reassignBooksFromAuthor(context.Background(), f, "op-reassign", mergeID, keepID)
	if booksFailed != 1 {
		t.Fatalf("booksFailed = %d, want 1", booksFailed)
	}
	if len(errs) == 0 {
		t.Fatal("expected a non-empty error slice (must block author delete), got none")
	}
}

// A failed GetBookAuthors read must also block the delete — the prior code
// silently `continue`d, leaving the book crediting mergeID while deleting it.
func TestReassignBooksFromAuthor_AuthorsReadFailureBlocksDelete(t *testing.T) {
	f := &fakeReassignStore{
		books:      []database.BookCore{{ID: "b1"}},
		authorsErr: map[string]error{"b1": errors.New("read failed")},
	}
	errs, _, booksFailed := reassignBooksFromAuthor(context.Background(), f, "op-reassign", mergeID, keepID)
	if booksFailed != 1 {
		t.Fatalf("booksFailed = %d, want 1", booksFailed)
	}
	if len(errs) == 0 {
		t.Fatal("expected an error when a book's authors can't be read")
	}
}

// A failed book-list read blocks the delete too.
func TestReassignBooksFromAuthor_BookListFailureBlocksDelete(t *testing.T) {
	f := &fakeReassignStore{booksErr: errors.New("list failed")}
	errs, _, booksFailed := reassignBooksFromAuthor(context.Background(), f, "op-reassign", mergeID, keepID)
	if booksFailed != 0 {
		t.Fatalf("booksFailed = %d, want 0", booksFailed)
	}
	if len(errs) != 1 {
		t.Fatalf("expected exactly one error for a failed book list, got %v", errs)
	}
}

// A book already crediting keepID has the mergeID credit dropped (dedup), not
// duplicated — and this counts as success.
func TestReassignBooksFromAuthor_DedupWhenAlreadyCreditsKeep(t *testing.T) {
	f := &fakeReassignStore{
		books: []database.BookCore{{ID: "b1"}},
		authors: map[string][]database.BookAuthor{
			"b1": {
				{BookID: "b1", AuthorID: keepID, Role: "author"},
				{BookID: "b1", AuthorID: mergeID, Role: "co-author"},
			},
		},
	}
	errs, _, booksFailed := reassignBooksFromAuthor(context.Background(), f, "op-reassign", mergeID, keepID)
	if booksFailed != 0 {
		t.Fatalf("booksFailed = %d, want 0", booksFailed)
	}
	if len(errs) != 0 {
		t.Fatalf("expected no errors, got %v", errs)
	}
	got := f.setCalls["b1"]
	if len(got) != 1 || got[0].AuthorID != keepID {
		t.Errorf("expected the mergeID credit dropped, leaving only keepID, got %+v", got)
	}
}

// A keep author that is gone fails the reassign before any book moves or any
// row is journaled.
func TestReassignBooksFromAuthor_AGoneKeepAuthorMovesNothing(t *testing.T) {
	f := &fakeReassignStore{keepGone: true,
		books:   []database.BookCore{{ID: "b1"}},
		authors: map[string][]database.BookAuthor{"b1": {{BookID: "b1", AuthorID: mergeID, Role: "author"}}}}
	errs, _, booksFailed := reassignBooksFromAuthor(context.Background(), f, "op-reassign", mergeID, keepID)
	if booksFailed != 0 {
		t.Fatalf("booksFailed = %d, want 0", booksFailed)
	}
	if len(errs) != 1 {
		t.Fatalf("want one error, got %v", errs)
	}
	if len(f.setCalls) != 0 || len(f.ledger) != 0 {
		t.Fatalf("nothing may move or be journaled: sets %v ledger %d", f.setCalls, len(f.ledger))
	}
}

// A keep author whose id redirects to a different row fails the reassign before
// any book moves or any row is journaled: writing the survivor's name onto the
// books would credit the wrong author.
func TestReassignBooksFromAuthor_ARedirectedKeepAuthorMovesNothing(t *testing.T) {
	f := &fakeReassignStore{keepRedirected: true,
		books:   []database.BookCore{{ID: "b1"}},
		authors: map[string][]database.BookAuthor{"b1": {{BookID: "b1", AuthorID: mergeID, Role: "author"}}}}
	errs, _, booksFailed := reassignBooksFromAuthor(context.Background(), f, "op-reassign", mergeID, keepID)
	if booksFailed != 0 {
		t.Fatalf("booksFailed = %d, want 0", booksFailed)
	}
	if len(errs) != 1 {
		t.Fatalf("want one error, got %v", errs)
	}
	if len(f.setCalls) != 0 || len(f.ledger) != 0 {
		t.Fatalf("nothing may move or be journaled: sets %v ledger %d", f.setCalls, len(f.ledger))
	}
}

// The not-deleted line tells a reassign that never reached a book (the keep
// author or the book list could not be read) apart from books that failed.
func TestReassignBlockedMessage(t *testing.T) {
	if got := reassignBlockedMessage("author", 7, 0); strings.Contains(got, "book(s)") || !strings.Contains(got, "did not start") {
		t.Errorf("no books tried: got %q", got)
	}
	if got := reassignBlockedMessage("aliased author", 7, 3); !strings.Contains(got, "aliased author 7 NOT deleted: 3 book(s) could not be reassigned") {
		t.Errorf("books failed: got %q", got)
	}
}
