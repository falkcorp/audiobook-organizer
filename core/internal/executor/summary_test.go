// file: core/internal/executor/summary_test.go
// guid: 61acf5ef-60a3-4115-b99f-9ed338d3857b

package executor

import (
	"errors"
	"testing"

	"github.com/falkcorp/mediacore/tasks"
)

type caseReport struct {
	Closed int `json:"closed"`
}

func (r caseReport) RunSummary() string {
	if r.Closed == 0 {
		return "no cases closed"
	}
	return "closed cases"
}

// TestExecutor_FinishedTaskLeavesItsResultSummary: a Task whose result says
// what it did ends with that phrase, behind tasks.SummaryPrefix, as its status
// line, so the operations list can show it under the finished run.
func TestExecutor_FinishedTaskLeavesItsResultSummary(t *testing.T) {
	const kind = "gotham.cases"
	h := newHarness(t, []tasks.Definition{
		tasks.Task(tasks.Kind(kind), tasks.TaskSpec[noParams, caseReport]{
			Common: common(kind, readOnly(kind)),
			Run: func(rc *tasks.RC, _ noParams) (caseReport, error) {
				rc.Progress().Note("reading case 7")
				return caseReport{}, nil
			},
		}),
	}, nil)
	id := h.start(kind, tasks.StartRequest{})
	h.waitState(id, tasks.StateSucceeded)
	if got, want := h.viewOf(id).Current, tasks.SummaryPrefix+"no cases closed"; got != want {
		t.Fatalf("finished run's status line = %q, want %q", got, want)
	}
}

// TestExecutor_TaskOwnSummaryIsNotOverwritten: a Task that set its own
// summary (a batch id, "dry run") keeps it; the runner's summary from the
// result is only for a run that said nothing itself.
func TestExecutor_TaskOwnSummaryIsNotOverwritten(t *testing.T) {
	const kind = "gotham.cases"
	h := newHarness(t, []tasks.Definition{
		tasks.Task(tasks.Kind(kind), tasks.TaskSpec[noParams, caseReport]{
			Common: common(kind, readOnly(kind)),
			Run: func(rc *tasks.RC, _ noParams) (caseReport, error) {
				rc.Progress().Summary("dry run: 3 cases would close")
				return caseReport{}, nil
			},
		}),
	}, nil)
	id := h.start(kind, tasks.StartRequest{})
	h.waitState(id, tasks.StateSucceeded)
	if got, want := h.viewOf(id).Current, tasks.SummaryPrefix+"dry run: 3 cases would close"; got != want {
		t.Fatalf("finished run's status line = %q, want %q", got, want)
	}
}

// TestExecutor_FailedTaskLeavesNoSummary: a run that failed keeps its last
// status line; the summary is only for a run that finished its work.
func TestExecutor_FailedTaskLeavesNoSummary(t *testing.T) {
	const kind = "gotham.cases"
	h := newHarness(t, []tasks.Definition{
		tasks.Task(tasks.Kind(kind), tasks.TaskSpec[noParams, caseReport]{
			Common: common(kind, readOnly(kind), withResume(tasks.ResumeDrop)),
			Run: func(rc *tasks.RC, _ noParams) (caseReport, error) {
				rc.Progress().Note("reading case 7")
				return caseReport{Closed: 1}, errors.New("the Joker escaped")
			},
		}),
	}, nil)
	id := h.start(kind, tasks.StartRequest{})
	h.waitState(id, tasks.StateFailed)
	if got := h.viewOf(id).Current; got != "reading case 7" {
		t.Fatalf("failed run's status line = %q, want the last note", got)
	}
}
