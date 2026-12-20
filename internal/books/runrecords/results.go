// file: internal/books/runrecords/results.go
// guid: b7700e92-bc87-4b40-a897-155593512e21

// Package runrecords maps books operation results to core run records.
package runrecords

import (
	"context"
	"encoding/json"
	"errors"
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

// Reader reads a run's per-book results from core's run rows. Since the
// side-records step (TASK-08i, books.level-5) every result lives there: the
// taskresult: rows and the imported v1 checkpoints were converted, so there is
// no other source to fall back to.
type Reader struct {
	Core tasks.RunRecords
}

// New accepts the optional RunRecords capability of a tasks client. A client
// without it (nil included) reads no rows.
func New(client any) Reader {
	core, _ := client.(tasks.RunRecords)
	return Reader{core}
}

// Results keeps the first occurrence of each book.
func (r Reader) Results(ctx context.Context, id string) ([]database.OperationResult, error) {
	if r.Core == nil {
		return nil, nil
	}
	var out []database.OperationResult
	seen := make(map[string]bool)
	for row, err := range r.Core.Rows(ctx, tasks.RunID(id)) {
		if err != nil {
			return nil, err
		}
		if len(row.Data) == 0 {
			continue
		}
		var v database.OperationResult
		if err := json.Unmarshal(row.Data, &v); err != nil {
			return nil, fmt.Errorf("run %s result: %w", id, err)
		}
		if v.BookID == "" || v.OperationID != id {
			return nil, fmt.Errorf("invalid result identity in run %s", id)
		}
		if !seen[v.BookID] {
			seen[v.BookID] = true
			out = append(out, v)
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

// ErrNoRun refuses a result written outside a core run: the books family that
// once took such writes (taskresult:) is retired.
var ErrNoRun = errors.New("runrecords: a per-book result is written only from inside a core run")

// Save writes r through the run ctx carries (WithRun).
func Save(ctx context.Context, r *database.OperationResult) error {
	if v, ok := ctx.Value(runKey{}).(run); ok {
		return Put(v.rc, r)
	}
	return ErrNoRun
}

// Current returns the native attempt, or nil in a legacy operation.
func Current(ctx context.Context) *tasks.RC {
	v, _ := ctx.Value(runKey{}).(run)
	return v.rc
}
