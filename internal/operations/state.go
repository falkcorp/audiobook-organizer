// file: internal/operations/state.go
// guid: a1b2c3d4-e5f6-7890-abcd-ef1234567890

package operations

import (
	"context"
	"encoding/json"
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

// The state helpers below take one-method interfaces rather than
// database.OperationStore (30 methods) or database.Store (398). Each function
// uses exactly one method, and the parameter type is what propagates width: a
// caller must hold something satisfying the declared type, so a wide parameter
// forces every caller — and every interface those callers declare — to carry the
// whole surface. organizer.Store embedded database.OperationStore for precisely
// this reason: not because the organizer needs 30 operation methods, but because
// it passed its store to the params writer and ClearState.
//
// Widening any of these back is a decision with a blast radius, not a
// convenience: prefer adding a new narrow interface beside them.

// OperationStateWriter persists the raw checkpoint blob for an operation.
type OperationStateWriter interface {
	SaveOperationState(opID string, state []byte) error
}

// OperationStateReader reads the raw checkpoint blob for an operation.
type OperationStateReader interface {
	GetOperationState(opID string) ([]byte, error)
}

// OperationStateDeleter removes an operation's persisted state.
type OperationStateDeleter interface {
	DeleteOperationState(opID string) error
}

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

// WithCheckpoints binds state writes to this attempt. Never retry a failed
// checkpoint against the unfenced legacy store.
func WithCheckpoints(ctx context.Context, c Checkpointer) context.Context {
	return context.WithValue(ctx, checkpointKey{}, c)
}

// CheckpointerFrom returns nil for callers outside a core run.
func CheckpointerFrom(ctx context.Context) Checkpointer {
	c, _ := ctx.Value(checkpointKey{}).(Checkpointer)
	return c
}

// SaveCheckpoint persists an operation's progress checkpoint.
func SaveCheckpoint(ctx context.Context, store OperationStateWriter, opID, opType, phase string, index, total int) error {
	state := OperationState{
		OperationID: opID,
		Type:        opType,
		Phase:       phase,
		PhaseIndex:  index,
		PhaseTotal:  total,
		Status:      "running",
		UpdatedAt:   time.Now(),
	}
	return save(CheckpointerFrom(ctx), store, opID, stateName, state)
}

func save(c Checkpointer, store OperationStateWriter, opID, name string, state any) error {
	if c != nil {
		return c.CheckpointAs(name, state)
	}
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return store.SaveOperationState(opID, data)
}

// LoadCheckpoint loads an operation's progress checkpoint. Returns nil if none exists.
func LoadCheckpoint(ctx context.Context, store OperationStateReader, opID string) (*OperationState, error) {
	return load[OperationState](CheckpointerFrom(ctx), store, opID, stateName)
}

// A JSON null is a cleared checkpoint. It must hide any older fallback,
// even if a crash interrupted deletion of the legacy rows.
func load[T any](c Checkpointer, store OperationStateReader, id, name string) (*T, error) {
	var state *T
	if c != nil {
		if found, err := c.RestoreAs(name, &state); err != nil || found {
			return state, err
		}
	}
	// GetOperationState checks taskstate: before opstate:.
	data, err := store.GetOperationState(id)
	if err != nil || len(data) == 0 {
		return nil, err
	}
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, err
	}
	return state, nil
}

// SaveJournal commits the journal before the caller performs dependent writes.
func SaveJournal(c Checkpointer, store OperationStateWriter, id string, journal any) error {
	if err := save(c, store, id, paramsName, journal); err != nil {
		return err
	}
	if c != nil {
		return c.FlushCheckpoints()
	}
	return nil
}

// LoadJournal reads the named journal or the pre-upgrade :params row.
func LoadJournal[T any](c Checkpointer, store OperationStateReader, id string) (*T, error) {
	return load[T](c, store, id, paramsName)
}

// ClearJournal retires only the chunk journal, leaving progress intact.
func ClearJournal(c Checkpointer, store OperationStateDeleter, id string) error {
	if c != nil {
		if err := SaveJournal(c, nil, id, nil); err != nil {
			return err
		}
	}
	return store.DeleteOperationState(id)
}

// ClearState clears progress and the journal before deleting both legacy families.
func ClearState(ctx context.Context, store OperationStateDeleter, opID string) error {
	if c := CheckpointerFrom(ctx); c != nil {
		if err := c.CheckpointAs(stateName, nil); err != nil {
			return err
		}
		if err := SaveJournal(c, nil, opID, nil); err != nil {
			return err
		}
	}
	return store.DeleteOperationState(opID)
}
