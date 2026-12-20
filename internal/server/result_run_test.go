// file: internal/server/result_run_test.go
// guid: 7da89e86-a118-453c-a62d-37e41ba22a84

package server

import (
	"context"
	"encoding/json"
	"iter"

	"github.com/falkcorp/audiobook-organizer/internal/books/runrecords"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/tasks/taskstest"
)

// resultRecorder is a test store's in-memory result capture: what the books
// result family did before level 5 (TASK-08i) moved results into core rows.
type resultRecorder interface {
	CreateOperationResult(*database.OperationResult) error
	GetOperationResults(string) ([]database.OperationResult, error)
}

// resultRun is a fake core run whose result rows go to, and are read back
// from, a test's resultRecorder.
type resultRun struct {
	*taskstest.FakeRun
	id  tasks.RunID
	rec resultRecorder
}

func (r resultRun) RunID() tasks.RunID { return r.id }

func (r resultRun) PutRow(row tasks.Row) error {
	var v database.OperationResult
	if err := json.Unmarshal(row.Data, &v); err != nil {
		return err
	}
	return r.rec.CreateOperationResult(&v)
}

// resultRunClient reads any run's rows from the recorder.
type resultRunClient struct {
	tasks.Client
	tasks.RunRecords
	rec resultRecorder
}

func (c resultRunClient) Rows(_ context.Context, id tasks.RunID) iter.Seq2[tasks.Row, error] {
	return func(yield func(tasks.Row, error) bool) {
		results, err := c.rec.GetOperationResults(string(id))
		if err != nil {
			yield(tasks.Row{}, err)
			return
		}
		for _, v := range results {
			v.OperationID = string(id)
			data, err := json.Marshal(v)
			if err != nil {
				yield(tasks.Row{}, err)
				return
			}
			if !yield(tasks.Row{ID: v.BookID, Subjects: []entity.Ref{runrecords.BookSubject(v.BookID)}, Class: v.Status, Data: data}, nil) {
				return
			}
		}
	}
}

// Runs lists no core runs: the recorder's runs are the books store's.
func (resultRunClient) Runs(context.Context, tasks.RunQuery) iter.Seq2[tasks.RunView, error] {
	return func(func(tasks.RunView, error) bool) {}
}

// withResultRun is ctx inside core run id, its result rows kept by rec: the
// context a native body gives the code that writes and reads results.
func withResultRun(ctx context.Context, id string, rec resultRecorder) context.Context {
	run := resultRun{FakeRun: taskstest.NewFakeRun(ctx, "books.test"), id: tasks.RunID(id), rec: rec}
	return runrecords.WithRun(ctx, tasks.NewRC(run), resultRunClient{rec: rec})
}

// serveResults makes srv read per-book results from rec, as the module
// client's run rows (runRowsClient).
func serveResults(srv *Server, rec resultRecorder) {
	srv.taskClient = func() tasks.Client { return resultRunClient{rec: rec} }
}
