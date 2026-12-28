// file: internal/server/core_run_rows_read_test.go
// guid: af63a695-1e7a-41f4-be29-94ae8eb2ace8

package server

import (
	"context"
	"testing"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/stretchr/testify/require"
)

// rowRunClient is one run and its rows, for a caller who may view it.
type rowRunClient struct {
	tasks.Client
	tasks.RunRecords
	rows map[string]tasks.Row
}

func (c rowRunClient) Get(_ context.Context, id tasks.RunID) (tasks.RunView, error) {
	if id != "run-joker" {
		return tasks.RunView{}, tasks.ErrRunNotFound
	}
	return tasks.RunView{ID: id}, nil
}

func (c rowRunClient) Row(_ context.Context, _ tasks.RunID, rowID string) (tasks.Row, bool, error) {
	r, ok := c.rows[rowID]
	return r, ok, nil
}

// TestCoreOpRuns_RowsAnswersInTheAskedOrder: a run's rows come back aligned
// with the ids, nil for one the run does not have.
func TestCoreOpRuns_RowsAnswersInTheAskedOrder(t *testing.T) {
	c := rowRunClient{rows: map[string]tasks.Row{
		"a": {ID: "a", State: []byte(`1`)}, "b": {ID: "b", State: []byte(`2`)},
	}}
	r := coreOpRuns{lane: coreRepairsLane{client: func() tasks.Client { return c }}}

	got, err := r.Rows(t.Context(), "run-joker", []string{"b", "gone", "a"})
	require.NoError(t, err)
	require.Equal(t, [][]byte{[]byte(`2`), nil, []byte(`1`)}, got)

	_, err = r.Rows(t.Context(), "run-riddler", []string{"a"})
	require.ErrorIs(t, err, tasks.ErrRunNotFound)
}
