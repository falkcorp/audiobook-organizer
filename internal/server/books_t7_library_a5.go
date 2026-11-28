// file: internal/server/books_t7_library_a5.go
// version: 1.0.1
// guid: 3b8e6d12-7a49-4f05-9c21-e5d0a4b78f63
// last-edited: 2026-11-28

package server

// Group A's fifth cluster: entities.series-rename. The kind's four writes are
// each one store call (or an in-memory cache drop), so each is gated with the
// row of its own store method, over the server's store as headSeriesRename calls
// it (s.store: ServerOpsStore does not carry the series writers).

import (
	"context"
	"strconv"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/writer"
	"github.com/falkcorp/audiobook-organizer/internal/maintenance/resources"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
)

// booksT7SeriesRenameLocalRows is the row the shared table has no entry for.
// booksT7LibraryRowsA5 takes the other two from it. The rename's store calls write, each with where
// the trace found it (runSeriesRename, series_rename_ops.go):
//   - RenameSeriesIfCurrent, pebble_store_series.go:367: the series row (series:<id>)
//     and its name index (series:name:), the series resource. It writes no book
//     row (the books keep a series id, not the name), so a rename is not a books
//     write;
//   - RecordOperationChange -> CreateOperationChange, change_type_class.go:208
//     (pebble_store_operations.go:550): the undo row (opchange:) and the journal
//     clock (system:journal_clock), the operations resource. The opchange: family
//     is not an M4 source family, so the tasks flip does not retire it;
//   - MarkOperationChangesReverted: the same family (operations), to retire a row
//     whose rename was lost to a concurrent writer.
//
// HEAD declared series alone: operations is the under-declaration, since the
// op's own undo journal is written by the kind.
func booksT7SeriesRenameLocalRows() writer.Rows {
	return writer.Rows{"RenameSeriesIfCurrent": {ops.ResSeries}}
}

// booksT7LibraryRowsA5 are this file's gated methods, by method. The two journal
// methods take the shared table's row of the store method of the same name.
func booksT7LibraryRowsA5() writer.Rows {
	shared := writer.SharedRows()
	rows := booksT7SeriesRenameLocalRows()
	rows["CreateOperationChange"] = shared["CreateOperationChange"]
	rows["MarkOperationChangesReverted"] = shared["MarkOperationChangesReverted"]
	return rows
}

// booksT7SeriesRenameRow is the union of the kind's gated rows: what the kind
// declares. Its cache drop is in memory and adds nothing.
func booksT7SeriesRenameRow() []ops.Resource {
	rows := booksT7LibraryRowsA5()
	return resources.Union(rows["RenameSeriesIfCurrent"], rows["CreateOperationChange"], rows["MarkOperationChangesReverted"])
}

// GetSeriesByID reads the series row from the server's store, as
// headSeriesRename does.
func (a *booksT7Store) GetSeriesByID(id int) (*database.Series, error) {
	if err := a.a.need("GetSeriesByID", "store"); err != nil {
		return nil, err
	}
	return a.a.s.store.GetSeriesByID(id)
}

// RenameSeriesIfCurrent is the compare-and-set rename as one gated write of the
// series row.
func (a *booksT7Writer) RenameSeriesIfCurrent(id int, expectCurrent, newName string) error {
	if err := a.a.need("RenameSeriesIfCurrent", "store"); err != nil {
		return err
	}
	return a.gate.Err(context.Background(), "RenameSeriesIfCurrent", writer.Ref(string(ops.ResSeries), strconv.Itoa(id)), func() error {
		return a.a.s.store.RenameSeriesIfCurrent(id, expectCurrent, newName)
	})
}

// CreateOperationChange writes one undo row as one gated write of the journal,
// through the checked path (database.RecordOperationChange): a row whose change
// type is not classified is refused before it is stored.
func (a *booksT7Writer) CreateOperationChange(change *database.OperationChange) error {
	if err := a.a.need("CreateOperationChange", "store"); err != nil {
		return err
	}
	return a.gate.Err(context.Background(), "CreateOperationChange", writer.Ref(string(ops.ResOperations), change.OperationID), func() error {
		return database.RecordOperationChange(a.a.s.store, change)
	})
}

// MarkOperationChangesReverted retires undo rows as one gated write of the journal.
func (a *booksT7Writer) MarkOperationChangesReverted(operationID string, changeIDs []string) error {
	if err := a.a.need("MarkOperationChangesReverted", "store"); err != nil {
		return err
	}
	return a.gate.Err(context.Background(), "MarkOperationChangesReverted", writer.Ref(string(ops.ResOperations), operationID), func() error {
		return a.a.s.store.MarkOperationChangesReverted(operationID, changeIDs)
	})
}

// InvalidateSeriesCaches drops the series list and series-duplicates caches, as
// HEAD's headSeriesRename does. The drop is in memory and writes no row, so it is
// not gated (a gate with no row would pass it through unfenced anyway).
func (a *booksT7Writer) InvalidateSeriesCaches() {
	a.a.s.invalidateSeriesCaches()
}

func init() {
	booksT7Built["GetSeriesByID"] = true
	booksT7Built["RenameSeriesIfCurrent"] = true
	booksT7Built["CreateOperationChange"] = true
	booksT7Built["MarkOperationChangesReverted"] = true
	booksT7Built["InvalidateSeriesCaches"] = true
}
