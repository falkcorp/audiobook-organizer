// file: internal/books/runrecords/results_test.go
// guid: bc61709f-fdbd-41a6-915a-1d787cc2002f

package runrecords

import (
	"context"
	"encoding/json"
	"iter"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/stretchr/testify/require"
)

type history struct {
	tasks.RunRecords
	rows []tasks.Row
}

func (h history) Rows(context.Context, tasks.RunID) iter.Seq2[tasks.Row, error] {
	return func(yield func(tasks.Row, error) bool) {
		for _, r := range h.rows {
			if !yield(r, nil) {
				return
			}
		}
	}
}

// TestResultsReadCoreRowsOnly: after the side-records step every result is a
// core row; the first row of a book wins, rows without data are skipped, and
// a client without run records reads nothing.
func TestResultsReadCoreRowsOnly(t *testing.T) {
	encode := func(id, status string) []byte {
		b, err := json.Marshal(database.OperationResult{OperationID: "run", BookID: id, Status: status})
		require.NoError(t, err)
		return b
	}
	rows, err := New(nil).Results(t.Context(), "run")
	require.NoError(t, err)
	require.Empty(t, rows)
	h := history{rows: []tasks.Row{
		{ID: "a", Data: encode("a", "core")},
		{ID: "_index"},
		{ID: "b", Data: encode("b", "matched")},
	}}
	rows, err = New(h).Results(t.Context(), "run")
	require.NoError(t, err)
	require.Len(t, rows, 2)
	require.Equal(t, "core", rows[0].Status)
	require.Equal(t, "b", rows[1].BookID)

	bad := history{rows: []tasks.Row{{ID: "x", Data: []byte(`{"operation_id":"other","book_id":"x"}`)}}}
	_, err = New(bad).Results(t.Context(), "run")
	require.Error(t, err)
}

// TestSaveOutsideRunRefused: the retired family takes no write, so a result
// written with no run in ctx is refused, not sent anywhere else.
func TestSaveOutsideRunRefused(t *testing.T) {
	err := Save(t.Context(), &database.OperationResult{OperationID: "run", BookID: "a"})
	require.ErrorIs(t, err, ErrNoRun)
}
