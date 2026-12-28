// file: internal/books/runrecords/runrecordstest/run.go
// guid: eac68d21-3582-465b-9c74-7dada79ef258

// Package runrecordstest is an in-memory core run for tests of code that
// writes and reads per-book results through runrecords: since level 5
// (TASK-08i) results live only in core's run rows, so a test that exercises a
// result writer or reader needs a run.
package runrecordstest

import (
	"context"
	"encoding/json"
	"iter"
	"slices"
	"sync"

	"github.com/falkcorp/audiobook-organizer/internal/books/runrecords"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/tasks/taskstest"
)

// Run is one fake core run (its RunID is the id New was given) plus the row
// ledger of every run the test seeds, read back through the tasks client
// runrecords.Client returns.
type Run struct {
	*taskstest.FakeRun
	id tasks.RunID

	mu   sync.Mutex
	rows map[tasks.RunID][]tasks.Row
	runs map[tasks.RunID]tasks.RunView
}

// New is a run with id over ctx.
func New(ctx context.Context, id string) *Run {
	return &Run{FakeRun: taskstest.NewFakeRun(ctx, "books.test"), id: tasks.RunID(id), rows: map[tasks.RunID][]tasks.Row{}}
}

// RunID is the run's id.
func (r *Run) RunID() tasks.RunID { return r.id }

// PutRow inserts or replaces one row of this run by ID.
func (r *Run) PutRow(row tasks.Row) error {
	r.put(r.id, row)
	return nil
}

func (r *Run) put(id tasks.RunID, row tasks.Row) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rows := r.rows[id]
	if i := slices.IndexFunc(rows, func(x tasks.Row) bool { return x.ID == row.ID }); i >= 0 {
		rows[i] = row
		return
	}
	r.rows[id] = append(rows, row)
}

// SeedRun files v as a run the client answers Get for.
func (r *Run) SeedRun(v tasks.RunView) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.runs == nil {
		r.runs = map[tasks.RunID]tasks.RunView{}
	}
	r.runs[v.ID] = v
}

// RC is the run's context handle.
func (r *Run) RC() *tasks.RC { return tasks.NewRC(r) }

// Ctx is ctx carrying the run (runrecords.WithRun), as a native job's body
// has it.
func (r *Run) Ctx(ctx context.Context) context.Context {
	return runrecords.WithRun(ctx, r.RC(), Client{r: r})
}

// Seed files results as rows of another run (or this one), as the
// side-records step or an earlier run left them.
func (r *Run) Seed(id string, results ...database.OperationResult) {
	for _, v := range results {
		v.OperationID = id
		data, err := json.Marshal(v)
		if err != nil {
			panic(err)
		}
		r.put(tasks.RunID(id), tasks.Row{ID: v.BookID, Subjects: []entity.Ref{runrecords.BookSubject(v.BookID)}, Class: v.Status, Data: data})
	}
}

// Results is the decoded rows of run id, in write order.
func (r *Run) Results(id string) []database.OperationResult {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []database.OperationResult
	for _, row := range r.rows[tasks.RunID(id)] {
		var v database.OperationResult
		if err := json.Unmarshal(row.Data, &v); err != nil {
			panic(err)
		}
		out = append(out, v)
	}
	return out
}

// Client is the tasks client a run's body reads through: only Get (of the runs
// SeedRun filed) and RunRecords' Rows and Row answer.
type Client struct {
	tasks.Client
	r *Run
}

// Get is the view SeedRun filed for id.
func (c Client) Get(_ context.Context, id tasks.RunID) (tasks.RunView, error) {
	c.r.mu.Lock()
	defer c.r.mu.Unlock()
	if v, ok := c.r.runs[id]; ok {
		return v, nil
	}
	return tasks.RunView{}, tasks.ErrRunNotFound
}

// Rows streams run id's rows.
func (c Client) Rows(_ context.Context, id tasks.RunID) iter.Seq2[tasks.Row, error] {
	c.r.mu.Lock()
	rows := slices.Clone(c.r.rows[id])
	c.r.mu.Unlock()
	return func(yield func(tasks.Row, error) bool) {
		for _, row := range rows {
			if !yield(row, nil) {
				return
			}
		}
	}
}

// Row reads one row of run id.
func (c Client) Row(_ context.Context, id tasks.RunID, rowID string) (tasks.Row, bool, error) {
	c.r.mu.Lock()
	defer c.r.mu.Unlock()
	for _, row := range c.r.rows[id] {
		if row.ID == rowID {
			return row, true, nil
		}
	}
	return tasks.Row{}, false, nil
}

// Checkpoint reads nothing: the fake keeps no other run's checkpoints.
func (Client) Checkpoint(context.Context, tasks.RunID, string) ([]byte, bool, error) {
	return nil, false, nil
}

var _ tasks.RunRecords = Client{}
