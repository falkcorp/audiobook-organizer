// file: internal/books/runrecords/results.go
// guid: b7700e92-bc87-4b40-a897-155593512e21

// Package runrecords maps books operation results to core run records.
package runrecords

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/tasks"
)

// Put persists the full wire record, including its original timestamp on replay.
func Put(rc *tasks.RC, r *database.OperationResult) error {
	if r.OperationID != string(rc.RunID()) {
		return fmt.Errorf("cannot write result for %q from run %q", r.OperationID, rc.RunID())
	}
	v := *r
	if v.CreatedAt.IsZero() {
		v.CreatedAt = time.Now()
	}
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return rc.PutRow(tasks.Row{ID: v.BookID, Subjects: []entity.Ref{BookSubject(v.BookID)}, Class: v.Status, Data: data})
}

// BookSubject is the subject a result row is filed under. An empty id is
// every book (tasks.SubjectRowQuery).
func BookSubject(id string) entity.Ref { return entity.Ref{Module: "books", Kind: "books", ID: id} }

type Legacy interface {
	GetOperationResults(string) ([]database.OperationResult, error)
}

type Reader struct {
	Core   tasks.RunRecords
	Legacy Legacy
}

// New accepts the optional RunRecords capability of a tasks client.
func New(client any, legacy Legacy) Reader {
	core, _ := client.(tasks.RunRecords)
	return Reader{core, legacy}
}

// Results keeps the first occurrence of each book. The books store already
// prefers taskresult over op_result. Imported v1 checkpoints come last.
func (r Reader) Results(ctx context.Context, id string) ([]database.OperationResult, error) {
	var out []database.OperationResult
	seen := make(map[string]bool)
	add := func(v database.OperationResult) {
		if !seen[v.BookID] {
			seen[v.BookID] = true
			out = append(out, v)
		}
	}
	decode := func(data []byte) error {
		var v database.OperationResult
		if err := json.Unmarshal(data, &v); err != nil {
			return fmt.Errorf("run %s result: %w", id, err)
		}
		if v.BookID == "" || v.OperationID != id {
			return fmt.Errorf("invalid result identity in run %s", id)
		}
		add(v)
		return nil
	}
	if r.Core != nil {
		for row, err := range r.Core.Rows(ctx, tasks.RunID(id)) {
			if err != nil {
				return nil, err
			}
			if len(row.Data) > 0 {
				if err := decode(row.Data); err != nil {
					return nil, err
				}
			}
		}
	}
	rows, err := r.Legacy.GetOperationResults(id)
	if err != nil {
		return nil, err
	}
	for _, v := range rows {
		add(v)
	}
	if reader, ok := r.Core.(tasks.CheckpointReader); ok {
		for raw, err := range reader.Checkpoints(ctx, tasks.RunID(id), "head-v1-result:") {
			if err != nil {
				return nil, err
			}
			// Imported v1 history is best effort: M4 copied op_result values
			// byte for byte, and some kinds keyed them by file path, not book.
			// A value that is not a result for this run is skipped, never
			// allowed to fail the run's readable results.
			var v database.OperationResult
			if json.Unmarshal(raw, &v) == nil && v.BookID != "" && v.OperationID == id {
				add(v)
			}
		}
	}
	return out, nil
}

type runKey struct{}
type run struct {
	rc     *tasks.RC
	client tasks.Client
}

// WithRun carries the attempt through nested job and bulk-fetch helpers.
func WithRun(ctx context.Context, rc *tasks.RC, client tasks.Client) context.Context {
	return context.WithValue(ctx, runKey{}, run{rc, client})
}

func Client(ctx context.Context) tasks.Client {
	v, _ := ctx.Value(runKey{}).(run)
	return v.client
}

// Save uses the books writer only for pre-core operation shells.
func Save(ctx context.Context, legacy interface {
	CreateOperationResult(*database.OperationResult) error
}, r *database.OperationResult) error {
	if v, ok := ctx.Value(runKey{}).(run); ok {
		return Put(v.rc, r)
	}
	return legacy.CreateOperationResult(r)
}

// Current returns the native attempt, or nil in a legacy operation.
func Current(ctx context.Context) *tasks.RC {
	v, _ := ctx.Value(runKey{}).(run)
	return v.rc
}
