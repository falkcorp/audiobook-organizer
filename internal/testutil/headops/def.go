// file: internal/testutil/headops/def.go
// guid: 584d0b58-5817-403a-b02f-5e5065afd0e2

package headops

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/previewtest"
	"github.com/falkcorp/mediacore/tasks"
)

// OperationDef is a run shell: a job's shared body behind the signature the
// behavior tests call it through. What a job declares about itself (locks,
// permissions, resume, timeouts) is its native kind's tasks.Common and is
// pinned there, not here.
type OperationDef struct {
	ID  string
	Run func(ctx context.Context, params json.RawMessage, reporter taskkit.Reporter) error
	// Timeout is the run budget a body plans its yield against; 0 when the
	// body has none.
	Timeout time.Duration
	// Preview says how the shell's params state preview or live.
	Preview previewtest.PreviewSpec
}

// ErrContinueInPlace is what a body returns to yield before its deadline.
var ErrContinueInPlace = tasks.ErrContinueInPlace

// ResultSetter is implemented by a reporter that keeps a run's result.
type ResultSetter interface {
	SetResult(v any) error
}

// EnqueueOption is accepted, and ignored, by a recorded start.
type EnqueueOption func(*EnqueueOptions)

// EnqueueOptions is what the options of one start set.
type EnqueueOptions struct {
	ParentID string
}

// WithParent names the run a start is a child of.
func WithParent(id string) EnqueueOption {
	return func(o *EnqueueOptions) { o.ParentID = id }
}

// Registry is a set of run shells by ID. It runs nothing by itself: a test
// looks a shell up and calls its Run.
type Registry struct {
	mu   sync.Mutex
	defs map[string]OperationDef
}

// New returns an empty Registry.
func New() *Registry { return &Registry{defs: map[string]OperationDef{}} }

// RegisterOp adds def, refusing one with no ID or no Run and a second def of
// the same ID.
func (r *Registry) RegisterOp(def OperationDef) error {
	if def.ID == "" || def.Run == nil {
		return fmt.Errorf("headops: def %q needs an ID and a Run", def.ID)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.defs[def.ID]; ok {
		return fmt.Errorf("headops: def %q is already registered", def.ID)
	}
	r.defs[def.ID] = def
	return nil
}

// Def is the shell registered as id.
func (r *Registry) Def(id string) (OperationDef, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	d, ok := r.defs[id]
	return d, ok
}

// ActiveDefs is every registered shell, by ID.
func (r *Registry) ActiveDefs() []OperationDef {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.SortedFunc(maps.Values(r.defs), func(a, b OperationDef) int {
		if a.ID < b.ID {
			return -1
		}
		return 1
	})
}
