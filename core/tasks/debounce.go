// file: core/tasks/debounce.go
// version: 0.1.0
// guid: 018cb0b6-d070-4908-ada8-1340d83497f3
// last-edited: 2026-11-28

package tasks

import (
	"errors"

	"github.com/falkcorp/mediacore/entity"
)

// DebounceParams is the params shape of a kind that declares Debounce: the
// subjects the start adds to the kind's hold. A start of such a kind makes no
// run; it holds each subject for the window, and the flush enqueues one run
// whose params are this shape again, carrying every subject that was ready
// (in the order they first arrived, then by reference).
//
// A kind may decode a wider shape of its own (for example HEAD's
// {"type","id"} subject form, which an imported run still carries) provided it
// also says so through Common.Subjects: the executor reads the subjects of an
// arrival, and of an imported run it moves into the hold, through that hook
// when the kind sets it, and through this shape when it does not.
type DebounceParams struct {
	Subjects []entity.Ref `json:"subjects"`
}

// ErrDebounceParams: a start of a Debounce kind names no subject, or a subject
// without a module, kind or ID. Nothing is held (422 tasks.invalid_params).
var ErrDebounceParams = errors.New("tasks: a debounced start must name at least one subject, each with a module, kind and ID")
