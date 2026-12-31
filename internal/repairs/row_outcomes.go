// file: internal/repairs/row_outcomes.go
// guid: 6ff53945-0b1d-4cf2-9523-eaf4a29d2bcc

package repairs

import (
	"encoding/json"
	"errors"
	"fmt"
	"iter"

	"github.com/falkcorp/mediacore/tasks"
)

// The executor marks the rows an apply wrote and only counts the others, so
// each row the kind did not write is recorded here, on the run, with its
// outcome and the reason: NativeApplyResult reports it from there. The mark of
// a row wins over its record, because a resumed run may apply a row an earlier
// attempt failed on.

// RowOutcomePrefix is the checkpoint name prefix of an apply run's row
// outcomes: the outcome of row "r1" is the RowResult saved as "row-outcome/r1".
const RowOutcomePrefix = "row-outcome/"

// RowOutcomes decodes an apply run's saved row outcomes, as
// tasks.CheckpointReader yields them for RowOutcomePrefix.
func RowOutcomes(saved iter.Seq2[[]byte, error]) iter.Seq2[RowResult, error] {
	return func(yield func(RowResult, error) bool) {
		for raw, err := range saved {
			var r RowResult
			if err == nil {
				if err = json.Unmarshal(raw, &r); err != nil {
					err = fmt.Errorf("repairs: a saved row outcome cannot be read: %w", err)
				}
			}
			if !yield(r, err) || err != nil {
				return
			}
		}
	}
}

// saveRowOutcome records r on the run. An outcome that cannot be saved costs
// the row its reason in the result, never the row or the run.
func saveRowOutcome(rc *tasks.RC, r RowResult) {
	if rc.Mode() != tasks.ModeLive || rc.Context().Err() != nil {
		return
	}
	if err := rc.CheckpointAs(RowOutcomePrefix+r.RowID, r); err != nil && !errors.Is(err, tasks.ErrFenced) {
		rc.Log().Warn("repairs: a row's outcome was not recorded", "row", r.RowID, "outcome", r.Outcome, "err", err)
	}
}

// outcomeOfError is the outcome of a row whose apply returned err.
// ErrPartiallyApplied comes first: whatever else went wrong, the row was
// written to. A refused fence is the run being stopped, not the row failing.
func outcomeOfError(err error) string {
	switch {
	case errors.Is(err, ErrPartiallyApplied):
		return OutcomePartial
	case errors.Is(err, ErrRetryLater):
		return OutcomeRetryLater
	case errors.Is(err, ErrChangedSincePlan), errors.Is(err, tasks.ErrChangedSincePlan):
		return OutcomeChangedSincePlan
	case errors.Is(err, tasks.ErrFenced):
		return OutcomeCanceledSkip
	default:
		return OutcomeFailed
	}
}

// settle records why the run did not write a row and logs it.
func (rs *runState) settle(ic *tasks.ItemRC, r RowResult) {
	if r.Outcome == OutcomeFailed && rs.rc.Context().Err() != nil {
		r.Outcome = OutcomeCanceledSkip // the run ended under the row
	}
	args := []any{"fixer", rs.k.f.ID(), "row", r.RowID, "outcome", r.Outcome, "skipped", r.Skipped, "why", r.Error}
	switch r.Outcome {
	case OutcomeFailed, OutcomePartial:
		ic.Log().Error("repairs row not applied", args...)
	default:
		ic.Log().Info("repairs row not applied", args...)
	}
	saveRowOutcome(rs.rc, r)
}

// errPanicked is the outcome text of a row whose fixer panicked. The panic
// itself goes on to the executor, which logs it.
var errPanicked = errors.New("the repair crashed on this row; the server log has the details")

// settleError is deferred around a callback of row id: it records the row when
// the callback answered an error or panicked. returned says the callback got
// to its return.
func (rs *runState) settleError(ic *tasks.ItemRC, id string, returned *bool, err *error) {
	switch {
	case !*returned:
		rs.settle(ic, RowResult{RowID: id, Outcome: OutcomeFailed, Error: errPanicked.Error()})
	case *err != nil && !errors.Is(*err, tasks.ErrPreview):
		rs.settle(ic, RowResult{RowID: id, Outcome: outcomeOfError(*err), Error: (*err).Error()})
	}
}
