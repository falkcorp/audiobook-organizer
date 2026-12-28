// file: internal/server/result_run_test.go
// guid: 7da89e86-a118-453c-a62d-37e41ba22a84

package server

import (
	"context"
	"encoding/json"
	"iter"
	"sync"
	"time"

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

// resultLog is an in-memory resultRecorder: one row per run and book, as core
// keeps them.
type resultLog struct {
	mu   sync.Mutex
	rows []database.OperationResult
}

func (l *resultLog) CreateOperationResult(r *database.OperationResult) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	row := *r
	if row.CreatedAt.IsZero() {
		row.CreatedAt = time.Now().UTC()
	}
	for i := range l.rows {
		if l.rows[i].OperationID == row.OperationID && l.rows[i].BookID == row.BookID {
			l.rows[i] = row
			return nil
		}
	}
	l.rows = append(l.rows, row)
	return nil
}

func (l *resultLog) GetOperationResults(id string) ([]database.OperationResult, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []database.OperationResult
	for _, r := range l.rows {
		if r.OperationID == id {
			out = append(out, r)
		}
	}
	return out, nil
}

// ReviewDecisions makes a resultLog the whole of a dry run's result side.
func (*resultLog) ReviewDecisions(string) (map[string]database.ReviewDecision, error) {
	return nil, nil
}

// resultFunc is a resultRecorder that hands each row to a function and holds
// none.
type resultFunc func(*database.OperationResult) error

func (f resultFunc) CreateOperationResult(r *database.OperationResult) error { return f(r) }
func (resultFunc) GetOperationResults(string) ([]database.OperationResult, error) {
	return nil, nil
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

// Get answers ErrRunNotFound on a client with no runs of its own.
func (c resultRunClient) Get(ctx context.Context, id tasks.RunID) (tasks.RunView, error) {
	if c.Client == nil {
		return tasks.RunView{}, tasks.ErrRunNotFound
	}
	return c.Client.Get(ctx, id)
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

// Runs lists no runs on a client with none of its own.
func (c resultRunClient) Runs(ctx context.Context, q tasks.RunQuery) iter.Seq2[tasks.RunView, error] {
	if c.Client == nil {
		return func(func(tasks.RunView, error) bool) {}
	}
	return c.Client.Runs(ctx, q)
}

// withResultRun is ctx inside core run id, its result rows kept by rec: the
// context a native body gives the code that writes and reads results.
func withResultRun(ctx context.Context, id string, rec resultRecorder) context.Context {
	run := resultRun{FakeRun: taskstest.NewFakeRun(ctx, "books.test"), id: tasks.RunID(id), rec: rec}
	return runrecords.WithRun(ctx, tasks.NewRC(run), resultRunClient{rec: rec})
}

// serveResults makes srv read per-book results from rec, as the module
// client's run rows (runRowsClient). The runs of a client srv already has stay.
func serveResults(srv *Server, rec resultRecorder) {
	var base tasks.Client
	if srv.taskClient != nil {
		base = srv.taskClient()
	}
	srv.taskClient = func() tasks.Client { return resultRunClient{Client: base, rec: rec} }
}

// resultsOf is the recorder srv reads per-book results from; a server without
// one gets an empty resultLog. A test calls it before the run it reads back.
func resultsOf(srv *Server) resultRecorder {
	if rec := servedResults(srv); rec != nil {
		return rec
	}
	rec := &resultLog{}
	serveResults(srv, rec)
	return rec
}

// servedResults is resultsOf without the default: nil when srv has none.
func servedResults(srv *Server) resultRecorder {
	if srv.taskClient == nil {
		return nil
	}
	c, ok := srv.taskClient().(resultRunClient)
	if !ok {
		return nil
	}
	return c.rec
}
