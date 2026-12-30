// file: internal/repairs/writer_declared.go
// guid: 6c1f4e2a-93b7-4d58-a0e6-2b8d7f15c934

package repairs

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"

	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	"github.com/falkcorp/audiobook-organizer/internal/books/writer"
	"github.com/falkcorp/audiobook-organizer/internal/maintenance/resources"
)

// ErrUndeclaredWrite is returned by a Writer method that writes a resource the
// apply's fixer did not list in Fixer.Writes. The kind declares only what the
// fixer lists, so the write would run without the lock its rows need: it is
// refused before anything is journaled or written.
var ErrUndeclaredWrite = errors.New("repairs: the fixer does not declare what this write writes; the writer refuses it")

// perItemResources are the rows every fixer writes per item: the row's books,
// and the metadata_cache and indexes rows keyed by them (fixerEffects). A
// Writer method's rows among these need no declaration.
var perItemResources = []bookres.Resource{bookres.Books, bookres.MetadataCache, bookres.Indexes}

// writerMethodStores is each write method of the Writer and the store methods
// it calls, by their names in the shared row tables (internal/maintenance/
// resources, internal/books/writer). A method is named here by the name its
// refusal check uses (denyWrite), which is its own name except that
// SetPrimaryAuthorFrom checks as SetPrimaryAuthor and SetUserStateChecked as
// SetUserState.
//
// Every journaled step writes one undo-journal row first
// (CreateOperationChange, writer_files.go JOURNAL FIRST), and a Writer method
// that journals through another (MoveBookFiles through Journal, SetTrackNumber
// through Step) lists the inner method's store methods too, so its rows cover
// the inner method's check.
var writerMethodStores = map[string][]string{
	// The book row and its change history.
	"Modify":    {"ModifyBook", "RecordMetadataChange"},
	"Recompute": {"RecomputeBookAggregates"},
	// SetPrimaryAuthor writes the book's primary-author scalars through
	// ModifyBook, with history; it journals nothing.
	"SetPrimaryAuthor": {"ModifyBook", "RecordMetadataChange"},
	// The undo journal.
	"Journal":          {"CreateOperationChange"},
	"Step":             {"CreateOperationChange"},
	"JournalStep":      {"CreateOperationChange"},
	"JournalSteps":     {"CreateOperationChange"},
	"RecordChange":     {"CreateOperationChange"},
	"SupersedeChanges": {"MarkOperationChangesReverted"},
	// The book_file rows.
	"RepointBookFile":         {"ModifyBookFile", "CreateOperationChange"},
	"SetTrackNumber":          {"ModifyBookFile", "CreateOperationChange"},
	"SetFileTitle":            {"ModifyBookFile", "CreateOperationChange"},
	"SetFileHash":             {"ModifyBookFile", "CreateOperationChange"},
	"ClearBookFileITunesPath": {"ModifyBookFile", "CreateOperationChange"},
	"ClearBookITunesPath":     {"ModifyBook", "RecordMetadataChange", "CreateOperationChange"},
	"MoveBookFiles":           {"MoveBookFilesToBook", "CreateOperationChange"},
	// RetireVersion: the retired version row, the re-keyed book_file rows and
	// the combine-retire link of a combine's journal (SetRaw/merge_journal).
	"RetireVersion":        {"CreateBookVersion", "RetireBookFiles", "SetRaw/merge_journal", "CreateOperationChange"},
	"RehomeRetiredVersion": {"RehomeRetiredVersion", "CreateOperationChange"},
	// The credit junction.
	"ModifyCredits":        {"ModifyBookAuthors", "CreateOperationChange"},
	"ModifyBookAndCredits": {"ModifyBookCredits", "RecordMetadataChange", "CreateOperationChange"},
	// LockFields writes the field-state row and deletes the pre-migration
	// preference blob of the field (DeleteUserPreference).
	"LockFields": {"UpsertMetadataFieldState", "DeleteUserPreference", "CreateOperationChange"},
	// A user's listening state and positions.
	"SetUserState": {"SetUserBookState", "SetUserPositionAt", "CreateOperationChange"},
	// The book's tag rows (book_tag:, books).
	"AddBookTag": {"AddBookTagWithSource", "CreateOperationChange"},
}

// localStoreRows are the rows of store methods the Writer calls that the
// shared tables have no row for, because no converted kind's typed writer
// calls them: the retire surface (internal/books/store/iface_retired.go).
// RetireBookFiles and RehomeRetiredVersion re-key book_file rows from one book
// to another, as MoveBookFilesToBook does; CreateBookVersion writes a version
// row of the holder, which is the book's (books).
var localStoreRows = map[string][]bookres.Resource{
	"RetireBookFiles":      resources.Union([]bookres.Resource{bookres.BookFiles}, perItemResources),
	"RehomeRetiredVersion": resources.Union([]bookres.Resource{bookres.BookFiles}, perItemResources),
	"CreateBookVersion":    {bookres.Books},
}

// writerMethodRows is the resources each Writer write method writes: the
// union of its store methods' rows. A store method with no row in any table
// makes its Writer method write every resource, so no declaration allows it
// (fail closed); TestWriterMethodRows_EveryStoreMethodHasARow keeps that from
// happening.
var writerMethodRows = sync.OnceValue(func() map[string][]bookres.Resource {
	rows := writer.SharedRows()
	maps.Copy(rows, writer.MetafetchApplyRows())
	maps.Copy(rows, localStoreRows)
	out := make(map[string][]bookres.Resource, len(writerMethodStores))
	for m, stores := range writerMethodStores {
		var res []bookres.Resource
		for _, s := range stores {
			row, ok := rows[s]
			if !ok {
				row = bookres.All()
			}
			res = resources.Union(res, row)
		}
		out[m] = res
	}
	return out
})

// declaredWrites is a fixer's Writes as a set.
type declaredWrites map[bookres.Resource]bool

// missing is what method writes that d does not declare, per-item rows
// aside. A method with no row misses everything.
func (d declaredWrites) missing(method string) []bookres.Resource {
	rows, ok := writerMethodRows()[method]
	if !ok {
		rows = bookres.All()
	}
	var out []bookres.Resource
	for _, r := range rows {
		if !slices.Contains(perItemResources, r) && !d[r] {
			out = append(out, r)
		}
	}
	return out
}

// allows reports whether d covers every row of method.
func (d declaredWrites) allows(method string) bool { return len(d.missing(method)) == 0 }

func declaredOf(res []bookres.Resource) declaredWrites {
	d := declaredWrites{}
	for _, r := range res {
		d[r] = true
	}
	return d
}

// declare limits w to the write methods whose rows res declares (the apply's
// fixer's Writes). The run sets it for every fixer before
// the first Apply; a Writer never declared (the metafetch backfills', the
// version-group repair's) is not limited.
func (w *Writer) declare(res []bookres.Resource) {
	d := declaredOf(res)
	w.declared.Store(&d)
}

// undeclared refuses method when w was declared and the declaration misses one
// of the method's rows.
func (w *Writer) undeclared(method string) error {
	d := w.declared.Load()
	if d == nil {
		return nil
	}
	if miss := d.missing(method); len(miss) > 0 {
		return fmt.Errorf("%w: %s writes %v, which the fixer's Writes does not list", ErrUndeclaredWrite, method, miss)
	}
	return nil
}
