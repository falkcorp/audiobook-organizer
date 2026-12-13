// file: core/integrations/providerhttp/holds.go
// guid: 9458aaad-d25b-4455-b4f8-535c65819b12

package providerhttp

import (
	"time"

	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
)

// ReleaseHoldsKind is the kind's name. It never changes at F5 or F7: the
// kind's stored runs and the kind-rename map target it (05-tasks 5T.8.2).
const ReleaseHoldsKind tasks.Kind = "core.integrations.release-holds"

// ReleaseHoldsTimeout is the kind's per-attempt timeout (HEAD's throttle
// reset).
const ReleaseHoldsTimeout = time.Minute

// ReleaseHoldsParams is the kind's params type, HEAD's maintenance.throttle-reset
// params without the mode (the run's mode carries that). Provider names one hold,
// as the Throttle panel shows it; empty is every active hold. A named provider
// with no active hold is an error.
type ReleaseHoldsParams struct {
	Provider string `json:"provider,omitempty"`
}

// ReleaseHoldsResult is the kind's result type (05-metadata M2.4). Each listed
// hold (scope, class, until, reason) is a line of the run's log, not a field
// here.
type ReleaseHoldsResult struct {
	// Listed counts the active holds the run found.
	Listed int `json:"listed"`
	// Released counts the holds a Live run released; a Preview run lists and
	// releases nothing, so it is zero there.
	Released int `json:"released"`
}

// holdsBody is what ReleaseHoldsTask runs: a method with exactly the kind's
// TaskSpec.Run signature. *Registry is the one production body (its native
// ReleaseHolds, holds_native.go); the app-supplied interim backend of F5 is
// gone with F7-09, and the interface stays unexported so no app can supply one
// again. A test passes its own recorder.
type holdsBody interface {
	ReleaseHolds(rc *tasks.RC, p ReleaseHoldsParams) (ReleaseHoldsResult, error)
}

// ReleaseHoldsTask returns the final definition of core.integrations.release-holds
// over b, the Registry. The kernel registers it at P6 under the integrations
// switch.
// Its fields are 05-tasks 5T.8.2's row: Writes on the owner's own core
// resource, ResumeDrop, one minute, the operator requirement to start (HEAD's
// throttle reset was an operation behind settings.manage), high priority, no
// schedule. A nil b yields a definition whose Run is nil, which
// tasks.Problems reports ("Task has no Run"), so registration fails closed.
func ReleaseHoldsTask(b holdsBody) tasks.Definition {
	var run func(rc *tasks.RC, p ReleaseHoldsParams) (ReleaseHoldsResult, error)
	if b != nil {
		run = b.ReleaseHolds
	}
	return tasks.Task(ReleaseHoldsKind, tasks.TaskSpec[ReleaseHoldsParams, ReleaseHoldsResult]{
		Title:    "Release provider holds",
		Help:     "Lists the active provider holds, or one provider's when params.provider names it, and in a Live run releases them. Quota counters and breaker state are left as they are.",
		Effects:  tasks.Writes(tasks.Res("core", "providerhttp")),
		Perms:    tasks.Permissions{Start: rbac.OperatorRequirement(), Manage: rbac.Need("core:tasks.manage")},
		Resume:   tasks.ResumeDrop,
		Timeout:  ReleaseHoldsTimeout,
		Priority: tasks.PriorityHigh,
		Run:      run,
	})
}
