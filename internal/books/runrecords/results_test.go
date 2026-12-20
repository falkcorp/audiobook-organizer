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
	row      tasks.Row
	imported [][]byte
}

func (h history) Rows(context.Context, tasks.RunID) iter.Seq2[tasks.Row, error] {
	return func(yield func(tasks.Row, error) bool) { yield(h.row, nil) }
}
func (h history) Checkpoints(_ context.Context, _ tasks.RunID, prefix string) iter.Seq2[[]byte, error] {
	return func(yield func([]byte, error) bool) {
		if prefix != "head-v1-result:" {
			return
		}
		for _, data := range h.imported {
			if !yield(data, nil) {
				return
			}
		}
	}
}

func TestResultsPrecedence(t *testing.T) {
	store, err := database.NewPebbleStoreInMemory(t.TempDir())
	require.NoError(t, err)
	defer store.Close()
	result := func(id, status string) database.OperationResult {
		return database.OperationResult{OperationID: "run", BookID: id, Status: status}
	}
	encode := func(id, status string) []byte {
		b, err := json.Marshal(result(id, status))
		require.NoError(t, err)
		return b
	}
	for _, id := range []string{"a", "b"} {
		r := result(id, "legacy")
		require.NoError(t, store.CreateOperationResult(&r))
	}
	rows, err := New(nil, store).Results(t.Context(), "run")
	require.NoError(t, err)
	require.Len(t, rows, 2)
	require.Equal(t, "legacy", rows[0].Status)
	h := history{row: tasks.Row{ID: "a", Data: encode("a", "core")}, imported: [][]byte{encode("b", "old"), []byte("not json"), []byte(`{"operation_id":"other","book_id":"c"}`), encode("/folder/book", "old")}}
	rows, err = New(h, store).Results(t.Context(), "run")
	require.NoError(t, err)
	require.Len(t, rows, 3)
	require.Equal(t, "core", rows[0].Status)
	require.Equal(t, "legacy", rows[1].Status)
	require.Equal(t, "/folder/book", rows[2].BookID)
}
