// file: core/tasks/debounce.go
// version: 0.1.0
// guid: 018cb0b6-d070-4908-ada8-1340d83497f3
// last-edited: 2026-11-28

package tasks

import (
	"context"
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
// also says so through Debounce.ParseSubjects: the executor reads the subjects
// of an arrival, and of an imported run it moves into the hold, through that
// hook when the kind sets it, and through this shape when it does not.
type DebounceParams struct {
	Subjects []entity.Ref `json:"subjects"`
}

// ErrDebounceParams: a start of a Debounce kind names no subject, or a subject
// without a module, kind or ID. Nothing is held (422 tasks.invalid_params).
var ErrDebounceParams = errors.New("tasks: a debounced start must name at least one subject, each with a module, kind and ID")

// ErrDebounceLiveOnly: a start of a Debounce kind that is not Live. A Preview
// plans a run and a held start makes none, so only a Live start can be held. The
// mode an HTTP start omits defaults to Preview for a kind that writes (rule 2),
// so a caller of such a kind states Live (422 tasks.debounce_live_only).
var ErrDebounceLiveOnly = errors.New("tasks: a Debounce kind is started Live only: a held start plans no run")

// ErrAwaitDebounced: rc.Await on the RunRef of a Debounce start. The start was
// held, not made (RunRef.Debounced, no ID), so there is no run to wait for; the
// run the flush starts later belongs to no caller.
var ErrAwaitDebounced = errors.New("tasks: a debounced start made no run to await")

// SubjectState is a SubjectRequirement's verdict on one held subject. The zero
// value is "no verdict" and is never valid: a Check that returns it is a bug
// the flush treats as an error, so a forgotten return can neither drop nor
// dispatch a subject.
type SubjectState uint8

const (
	// SubjectReady: put the subject into the next run.
	SubjectReady SubjectState = iota + 1
	// SubjectWaiting: not yet. The subject stays held and is asked again.
	SubjectWaiting
	// SubjectGone: the subject no longer exists and can never become ready.
	// The flush drops its row (a counted INFO); nothing runs for it.
	SubjectGone
)

func (s SubjectState) String() string {
	switch s {
	case SubjectReady:
		return "ready"
	case SubjectWaiting:
		return "waiting"
	case SubjectGone:
		return "gone"
	}
	return "no verdict"
}

// SubjectRequirement is the readiness of one held subject of a Debounce kind.
// Name labels it in logs; Check answers for one subject and is called from a
// bounded pool of goroutines, so it must be safe to call concurrently. A
// Check error is neither Ready nor Gone: the subject stays held, nothing is
// dispatched or dropped for it, and the flush asks again at the next recheck.
// A Check that panics is such an error.
type SubjectRequirement struct {
	Name  string
	Check func(ctx context.Context, subject entity.Ref) (SubjectState, error)
}

// ErrDebounceChanged is what RunStore.Debounce returns for a flush that names
// FlushIfRev when the stored bucket's revision is no longer that: the subject
// was held again after the flush read it, so what the flush decided about it is
// stale. Nothing is deleted; the caller leaves the subject held and decides
// again.
var ErrDebounceChanged = errors.New("tasks: debounce bucket changed since it was read")
