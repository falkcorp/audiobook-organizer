// file: core/health/diagnostics/prune.go
// guid: 1f600abf-08d1-4d69-8985-8243ecfd9ef1

package diagnostics

import (
	"errors"
	"fmt"
	"io/fs"
	"time"

	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
)

// PruneKind is the bundle retention kind (05-health 5H.3.5): it deletes the
// bundles in core.diagnostics.dir once they are past core.diagnostics.retention.
const PruneKind tasks.Kind = "core.diagnostics.prune"

// PruneScheduleKey is core.diagnostics.schedules.prune (05-health 5H.3.5,
// R2-7): the kernel's core.diagnostics section declares it, default every 1 h.
// This file only passes it to tasks.ScheduleFromConfig.
const PruneScheduleKey = "core.diagnostics.schedules.prune"

// PruneTimeout bounds one pass. A pass lists one directory and removes at
// most a few hundred files, so ten minutes is far past any real pass.
const PruneTimeout = 10 * time.Minute

// PruneParams is empty: each pass reads the retention afresh.
type PruneParams struct{}

// PruneResult is what a pass did.
type PruneResult struct {
	// Removed counts the bundles and abandoned partials deleted. A partial is
	// abandoned once it is older than max(Retention, ExportTimeout).
	Removed int `json:"removed"`
	// Retention is the retention the pass applied, after the default rule
	// (a zero or negative setting is DefaultRetention), in Go duration text.
	Retention string `json:"retention"`
}

// RunSummary is the prune run's line under itself.
func (r PruneResult) RunSummary() string {
	if r.Removed == 1 {
		return "removed 1 old diagnostics bundle"
	}
	return fmt.Sprintf("removed %d old diagnostics bundles", r.Removed)
}

// PruneTask returns the definition of core.diagnostics.prune over dir,
// core.diagnostics.dir as the exporter and the download route use it. A
// directory no export has created yet holds nothing to prune: the pass
// removes nothing and creates nothing. retention reads core.diagnostics.retention at the start of each run,
// so a changed value applies to the next pass; a value of zero or less is
// DefaultRetention (Prune's rule, the same as OpenBundle's, so the prune
// never deletes a bundle the download route would still serve; a partial is
// kept at least ExportTimeout, so a short retention never deletes a running
// export's file). now is the clock (nil = time.Now). A nil dir or retention yields a definition whose
// Run is nil, which tasks.Problems reports, so registration fails closed.
//
// Perms.Start is core:tasks.manage for the reason core.tasks.prune's is: the
// scheduler starts the kind as core's system actor, which holds no
// AuthRequired scope (SEC2-15), and core:system.manage is AuthRequired.
//
//tasklint:constructor the kernel passes the result to Registrar.Tasks at P6 when it wires core.diagnostics (F8-04); this package registers nothing
func PruneTask(dir *Dir, retention func() time.Duration, now func() time.Time) tasks.Definition {
	var run func(rc *tasks.RC, _ PruneParams) (PruneResult, error)
	if dir != nil && retention != nil {
		if now == nil {
			now = time.Now
		}
		run = func(rc *tasks.RC, _ PruneParams) (PruneResult, error) {
			return prunePass(rc, dir, retention(), now())
		}
	}
	return tasks.Task(PruneKind, tasks.TaskSpec[PruneParams, PruneResult]{
		Title:    "Prune diagnostics bundles",
		Help:     "Deletes diagnostics bundles, and partial bundles a stopped export left behind, once they are older than the diagnostics retention (a partial is kept at least as long as an export may run).",
		Effects:  tasks.Writes(tasks.Res("core", "diagnostics")),
		Perms:    tasks.Permissions{Start: rbac.Need("core:tasks.manage"), Manage: rbac.Need("core:tasks.manage")},
		Resume:   tasks.ResumeFromZero,
		Priority: tasks.PriorityLow,
		Timeout:  PruneTimeout,
		Schedule: tasks.ScheduleFromConfig(PruneScheduleKey).Live(),
		Run:      run,
	})
}

// prunePass is one run: the retention after the default rule, then Prune.
func prunePass(rc *tasks.RC, dir *Dir, keep time.Duration, now time.Time) (PruneResult, error) {
	if keep <= 0 {
		keep = DefaultRetention
	}
	root, err := dir.Open()
	if errors.Is(err, fs.ErrNotExist) {
		rc.Progress().Note("no diagnostics bundles: the directory has not been created")
		return PruneResult{Retention: keep.String()}, nil
	}
	if err != nil {
		return PruneResult{Retention: keep.String()}, fmt.Errorf("diagnostics: prune: %w", err)
	}
	n, err := Prune(root, keep, now)
	out := PruneResult{Removed: n, Retention: keep.String()}
	// The executor stores a result only for a run that succeeded, so the
	// status line is where a failed pass's count survives.
	rc.Progress().Note(fmt.Sprintf("removed %d diagnostics bundles older than %s", n, keep))
	if err != nil {
		return out, fmt.Errorf("diagnostics: prune: %w", err)
	}
	return out, nil
}
