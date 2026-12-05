// file: internal/operations/registry/resume_guard.go
// version: 1.0.0
// guid: 5e17c9b2-84d3-4a06-b7f1-29c0e6d3a851
// last-edited: 2026-12-04

package registry

import (
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/opsmetrics"
)

// ResumeParamsGuard decides whether a stored run may be resumed AUTOMATICALLY:
// the boot sweep, and the scan stand-down's release. It is given the run's
// canonical def id and its stored params, and returns nil to allow the resume
// or an error whose message says why the run is failed instead.
//
// It exists because an automatic resume has no caller whose permission could
// be asked, and it re-serializes the params through a map when it merges the
// checkpoint (mergeJSONParams), which resolves two keys that differ only in
// case the other way from the struct decode the permission check and the run
// itself use. The registry cannot know which defs that matters for (the rule
// lives with the permission model, which imports this package), so the server
// installs the answer (SetResumeParamsGuard).
type ResumeParamsGuard func(canonicalDefID string, params []byte) error

// SetResumeParamsGuard installs the guard every automatic resume asks. Nil
// removes it. Safe to call at any time; a resume reads it when it runs.
func (r *Registry) SetResumeParamsGuard(g ResumeParamsGuard) {
	if g == nil {
		r.resumeParamsGuard.Store(nil)
		return
	}
	r.resumeParamsGuard.Store(&g)
}

// ResumeRefusalForTest asks the installed guard what it would say about a run,
// exactly as an automatic resume does, without touching a store. It lets a test
// outside this package (the server, which installs the production guard) prove
// the guard is wired. Production code must not call it.
func (r *Registry) ResumeRefusalForTest(canonicalDefID string, params []byte) error {
	if g := r.resumeParamsGuard.Load(); g != nil {
		return (*g)(canonicalDefID, params)
	}
	return nil
}

// refuseAutomaticResume asks the guard about row and, when it refuses, marks
// the run failed with the guard's reason and reports true. Nothing is merged,
// counted, retired, inserted or announced for a refused run: the caller returns
// at once. The checkpoint is left where it is, so what the run had done stays
// on record, and a failed run is started again as a new run (which refuses the
// same params at the route, naming the colliding keys).
//
// If the status write fails the run stays in the resumable status it had and is
// still refused, so the next boot asks again; nothing is resumed in between.
func (r *Registry) refuseAutomaticResume(row database.OperationV2Row, def OperationDef) bool {
	g := r.resumeParamsGuard.Load()
	if g == nil {
		return false
	}
	err := (*g)(def.ID, []byte(row.Params))
	if err == nil {
		return false
	}
	reason := "not resumed: " + err.Error()
	r.logger.Warn("registry: resume: refusing to resume a run whose stored params are not safe to replay",
		"op_id", row.ID, "def_id", def.ID, "reason", reason)
	now := time.Now().UTC()
	if uerr := r.store.UpdateOperationV2Status(row.ID, "failed", nil, &now, &reason); uerr != nil {
		r.logger.Warn("registry: resume: could not fail the refused run; the next boot asks again",
			"op_id", row.ID, "error", uerr)
		return true
	}
	r.recordBootRunEnd(row.DefID, opsmetrics.OutcomeFailed)
	return true
}
