// file: internal/operations/state.go
// guid: a1b2c3d4-e5f6-7890-abcd-ef1234567890

package operations

import (
	"context"
	"time"
)

// OperationState is the resumable checkpoint for any operation.
type OperationState struct {
	OperationID string    `json:"operation_id"`
	Type        string    `json:"type"`        // "scan", "organize", "itunes_import"
	Phase       string    `json:"phase"`       // e.g. "grouping", "importing", "enriching", "organizing"
	PhaseIndex  int       `json:"phase_index"` // current item index within phase
	PhaseTotal  int       `json:"phase_total"` // total items in current phase
	Status      string    `json:"status"`      // "running", "interrupted"
	UpdatedAt   time.Time `json:"updated_at"`
}

// BulkMetadataFetchParams stores the immutable parameters for a bulk metadata fetch operation.
// PreferAudible=true moves Audible to the front of the source chain.
// SkipCached=true skips books that already have a valid (non-expired) cache entry.
type BulkMetadataFetchParams struct {
	PreferAudible bool `json:"prefer_audible"`
	SkipCached    bool `json:"skip_cached"`
}

// Outside a core run there is nothing to resume from (only core's resume
// sweep restarts a job), so a call with no Checkpointer in ctx keeps no state:
// saves and clears do nothing and loads find none.

const (
	stateName  = "books.state"
	paramsName = "books.state.params"
)

// Checkpointer is the running attempt's fenced checkpoint surface.
type Checkpointer interface {
	CheckpointAs(string, any) error
	RestoreAs(string, any) (bool, error)
	FlushCheckpoints() error
}

type checkpointKey struct{}

// WithCheckpoints binds state writes to this attempt. A failed
// checkpoint is returned, never retried another way.
func WithCheckpoints(ctx context.Context, c Checkpointer) context.Context {
	return context.WithValue(ctx, checkpointKey{}, c)
}

// CheckpointerFrom returns nil for callers outside a core run.
func CheckpointerFrom(ctx context.Context) Checkpointer {
	c, _ := ctx.Value(checkpointKey{}).(Checkpointer)
	return c
}

// SaveCheckpoint persists an operation's progress checkpoint.
func SaveCheckpoint(ctx context.Context, opID, opType, phase string, index, total int) error {
	state := OperationState{
		OperationID: opID,
		Type:        opType,
		Phase:       phase,
		PhaseIndex:  index,
		PhaseTotal:  total,
		Status:      "running",
		UpdatedAt:   time.Now(),
	}
	return save(CheckpointerFrom(ctx), stateName, state)
}

func save(c Checkpointer, name string, state any) error {
	if c == nil {
		return nil
	}
	return c.CheckpointAs(name, state)
}

// LoadCheckpoint loads an operation's progress checkpoint. Returns nil if none exists.
func LoadCheckpoint(ctx context.Context) (*OperationState, error) {
	return load[OperationState](CheckpointerFrom(ctx), stateName)
}

// A JSON null is a cleared checkpoint.
func load[T any](c Checkpointer, name string) (*T, error) {
	if c == nil {
		return nil, nil
	}
	var state *T
	if _, err := c.RestoreAs(name, &state); err != nil {
		return nil, err
	}
	return state, nil
}

// SaveJournal commits the journal before the caller performs dependent writes.
func SaveJournal(c Checkpointer, journal any) error {
	if err := save(c, paramsName, journal); err != nil {
		return err
	}
	if c != nil {
		return c.FlushCheckpoints()
	}
	return nil
}

// LoadJournal reads the named journal.
func LoadJournal[T any](c Checkpointer) (*T, error) {
	return load[T](c, paramsName)
}

// ClearJournal retires only the chunk journal, leaving progress intact.
func ClearJournal(c Checkpointer) error {
	if c == nil {
		return nil
	}
	return SaveJournal(c, nil)
}

// ClearState clears progress and the journal.
func ClearState(ctx context.Context) error {
	c := CheckpointerFrom(ctx)
	if c == nil {
		return nil
	}
	if err := c.CheckpointAs(stateName, nil); err != nil {
		return err
	}
	return SaveJournal(c, nil)
}
