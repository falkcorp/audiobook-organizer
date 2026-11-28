// file: internal/server/books_t7_library_a6.go
// version: 1.0.0
// guid: 8a4d1c63-5e27-4b90-a3f6-d2c9e07b1a85
// last-edited: 2026-11-28

package server

// Group A's sixth cluster: ai.author-merge-apply. The apply renames authors, adds
// aliases, moves books off a variant author and merge-deletes the variant. The
// two coarse helpers (reassignBooksFromAuthor, aiMergeDelete) run on the server's
// own store as HEAD's headAIMergeApply runs them, each as one gated write of the
// union of what it can write; the rename and the alias are one store call each.

import (
	"context"
	"fmt"
	"strconv"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/writer"
	"github.com/falkcorp/audiobook-organizer/internal/maintenance/resources"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
)

// booksT7AIMergeApplyRows are the rows of the apply's gated methods, each traced
// to the code it runs:
//   - UpdateAuthorName, pebble_store_authors.go:519 renameAuthorLocked: the author
//     row (author:<id>) and its name index, in one batch (:600, :605): authors;
//   - CreateAuthorAlias, pebble_store_authors.go:715: the alias row and its
//     name-index entry: authors;
//   - ReassignBooksFromAuthor (reassignBooksFromAuthor, ai_author_reassign.go:103):
//     authormerge.MoveCredits per book. It journals the move (Step ->
//     RecordOperationChange, authormerge.go:49, :58, :204: operations), writes the
//     credits and the primary (ModifyBookCredits :261: books, authors,
//     metadata_cache, indexes; or SetBookAuthors :290 and ModifyBook :308 on a
//     store without it). The shared table's MoveCredits row is that union;
//   - MergeDeleteAuthor (aiMergeDelete, ai_ops.go): authormerge.MergeDelete journals
//     the delete and rewrites its row (RecordOperationChange authormerge.go:408:
//     operations), then database.MergeDeleteAuthorOf runs the store's deleteAuthor
//     (pebble_store_author_merge_delete.go:64: the author row, its aliases moved
//     onto the survivor, the tombstone) and repoints the primary of every book that
//     named the author through ModifyBook (books, metadata_cache, indexes). The
//     shared table's MergeDeleteAuthor row is that union.
//
// HEAD declared books, authors and operations: indexes and metadata_cache are the
// under-declarations (every book write, the primary repoint included, stages the
// ident: rows and stamps the metadata cache row).
func booksT7AIMergeApplyRows() writer.Rows {
	shared := writer.SharedRows()
	return writer.Rows{
		"UpdateAuthorName":        {ops.ResAuthors},
		"CreateAuthorAlias":       {ops.ResAuthors},
		"ReassignBooksFromAuthor": shared["MoveCredits"],
		"MergeDeleteAuthor":       shared["MergeDeleteAuthor"],
	}
}

// booksT7AIMergeApplyRow is the union of the apply's gated rows: what the kind
// declares.
func booksT7AIMergeApplyRow() []ops.Resource {
	rows := booksT7AIMergeApplyRows()
	return resources.Union(rows["UpdateAuthorName"], rows["CreateAuthorAlias"], rows["ReassignBooksFromAuthor"], rows["MergeDeleteAuthor"])
}

// booksT7LibraryRowsA6 are this file's gated methods, by method.
func booksT7LibraryRowsA6() writer.Rows { return booksT7AIMergeApplyRows() }

// CanMergeDeleteAuthors reports whether the server's store has the merge-delete
// capability, as headAIMergeApply does. A server with no store has none.
func (a *booksT7Store) CanMergeDeleteAuthors() bool {
	if a.a.s.store == nil {
		return false
	}
	return headAIMergeApply{ServerOpsStore: a.a.s.Ops(), s: a.a.s}.CanMergeDeleteAuthors()
}

// UpdateAuthorName renames one author as one gated write of the author row.
func (a *booksT7Writer) UpdateAuthorName(id int, name string) error {
	if err := a.a.need("UpdateAuthorName", "store"); err != nil {
		return err
	}
	return a.gate.Err(context.Background(), "UpdateAuthorName", writer.Ref(string(ops.ResAuthors), strconv.Itoa(id)), func() error {
		return a.a.s.store.UpdateAuthorName(id, name)
	})
}

// CreateAuthorAlias adds one alias as one gated write of the author rows.
func (a *booksT7Writer) CreateAuthorAlias(authorID int, alias, aliasType string) (*database.AuthorAlias, error) {
	if err := a.a.need("CreateAuthorAlias", "store"); err != nil {
		return nil, err
	}
	return writer.Value(context.Background(), a.gate, "CreateAuthorAlias", writer.Ref(string(ops.ResAuthors), strconv.Itoa(authorID)), func() (*database.AuthorAlias, error) {
		return a.a.s.store.CreateAuthorAlias(authorID, alias, aliasType)
	})
}

// ReassignBooksFromAuthor moves every book off mergeID onto keepID as
// headAIMergeApply does, as one gated write of the move's row. The result has no
// error slot, so a refusal (the gate's, or a server without its store) comes back
// as the one entry of errs with no book failed: the caller then skips the delete
// ("the reassign did not start"), the same way it does for HEAD's own early
// failures.
func (a *booksT7Writer) ReassignBooksFromAuthor(opID string, mergeID, keepID int) (errs, problems []string, booksFailed int) {
	if err := a.a.need("ReassignBooksFromAuthor", "store"); err != nil {
		return []string{err.Error()}, nil, 0
	}
	gerr := a.gate.Err(context.Background(), "ReassignBooksFromAuthor", writer.Ref(string(ops.ResAuthors), strconv.Itoa(mergeID)), func() error {
		errs, problems, booksFailed = headAIMergeApply{ServerOpsStore: a.a.s.Ops(), s: a.a.s}.ReassignBooksFromAuthor(opID, mergeID, keepID)
		return nil
	})
	if gerr != nil {
		return []string{fmt.Sprintf("reassign books off author %d: %v", mergeID, gerr)}, nil, 0
	}
	return errs, problems, booksFailed
}

// MergeDeleteAuthor journals and merge-deletes mergeID into keepID as
// headAIMergeApply does (aiMergeDelete), as one gated write of the delete's row. A
// refusal is reported as HEAD reports a delete it did not make.
func (a *booksT7Writer) MergeDeleteAuthor(opID string, mergeID, keepID int, suffix string) []string {
	if err := a.a.need("MergeDeleteAuthor", "store"); err != nil {
		return []string{fmt.Sprintf("author %d NOT deleted: %v%s", mergeID, err, suffix)}
	}
	var out []string
	gerr := a.gate.Err(context.Background(), "MergeDeleteAuthor", writer.Ref(string(ops.ResAuthors), strconv.Itoa(mergeID)), func() error {
		out = headAIMergeApply{ServerOpsStore: a.a.s.Ops(), s: a.a.s}.MergeDeleteAuthor(opID, mergeID, keepID, suffix)
		return nil
	})
	if gerr != nil {
		return []string{fmt.Sprintf("author %d NOT deleted: %v%s", mergeID, gerr, suffix)}
	}
	return out
}

func init() {
	booksT7Built["CanMergeDeleteAuthors"] = true
	booksT7Built["UpdateAuthorName"] = true
	booksT7Built["CreateAuthorAlias"] = true
	booksT7Built["ReassignBooksFromAuthor"] = true
	booksT7Built["MergeDeleteAuthor"] = true
}
