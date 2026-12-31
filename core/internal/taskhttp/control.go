// file: core/internal/taskhttp/control.go
// guid: 13b7c60a-c524-4e3b-bb06-f9180a83fc7e

package taskhttp

import (
	"errors"
	"net/http"
	"strings"

	"github.com/falkcorp/mediacore/audit"
	"github.com/falkcorp/mediacore/auth"
	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/internal/executor"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
)

// The audit actions (05-rbac 7.1; audit.CoreActions names them). Approve and
// decide record core.task.approve or core.task.reject, cancel by another
// actor records core.task.cancel. A schedule edit is a config write recorded
// as core.settings.update by config.Apply itself.
const (
	actionApprove = "core.task.approve"
	actionStart   = "core.task.start"
	actionReject  = "core.task.reject"
	actionCancel  = "core.task.cancel"
)

// maxReason bounds the free text of an approval or rejection.
const maxReason = 1024

// target is the audit target of a run.
func target(id tasks.RunID) entity.Ref {
	return entity.Ref{Module: "core", Kind: "task_run", ID: string(id)}
}

// definitionTarget is the audit target of a refusal that has no run: a start
// of kind refused before anything was made.
func definitionTarget(kind tasks.Kind) entity.Ref {
	return entity.Ref{Module: "core", Kind: "task_definition", ID: string(kind)}
}

// reasonCoRequirement is the Denied reason of a start or approve refused for
// the app's start floor.
const reasonCoRequirement = "co_requirement_not_held"

// missingScope is the first scope of floor, in declared order, that p does not
// satisfy on its own (the floor's first scope when each passes alone).
func missingScope(p *auth.Principal, floor rbac.Requirement) rbac.Permission {
	ps := floor.Permissions()
	for _, x := range ps {
		if !p.Perms.Satisfies(rbac.Need(x)) {
			return x
		}
	}
	if len(ps) > 0 {
		return ps[0]
	}
	return ""
}

// denyStart queues a Denied record for a start refused before the executor was
// called: Start's own requirement (ruling Q6) or the app's floor.
func (s *Server) denyStart(r *http.Request, p *auth.Principal, kind tasks.Kind, need rbac.Requirement, reason string) {
	e := audit.Event{
		Action: actionStart, Outcome: audit.Denied, Actor: auditActor(p, r), Target: definitionTarget(kind), Reason: reason,
		Route: routePattern(r),
	}
	if !need.IsZero() {
		e.Permission = need.String()
	}
	s.d.Audit.Emit(r.Context(), e)
}

// auditActor is the caller as the audit record names it.
func auditActor(p *auth.Principal, r *http.Request) audit.Actor {
	a := audit.Actor{Method: string(p.Method), CredentialID: p.CredentialID}
	if p.User != nil {
		a.UserID, a.Username = string(p.User.ID), p.User.Username
	}
	if p.ClientAddr.IsValid() {
		a.ClientAddr = p.ClientAddr.String()
	}
	if ua := r.UserAgent(); len(ua) > 256 {
		a.UserAgent = ua[:256]
	} else {
		a.UserAgent = ua
	}
	return a
}

// record writes a state change's audit record (synchronous, 05-rbac 7.1:
// the audit sink is the record of who decided). The action has already been
// taken when it runs, so a failure cannot undo it: the route answers 500
// tasks.audit_failed, which says so, and logs the failure.
func (s *Server) record(w http.ResponseWriter, r *http.Request, p *auth.Principal, action string, id tasks.RunID, details map[string]any) bool {
	e := audit.Event{
		Action: action, Outcome: audit.Success, Actor: auditActor(p, r), Target: target(id),
		Route: routePattern(r), Details: details,
	}
	if err := s.d.Audit.Record(r.Context(), e); err != nil {
		s.log.Error("taskhttp: audit record failed after the action was taken", "action", action, "run", id, "err", err)
		s.write(w, r, problem{Status: http.StatusInternalServerError, Code: "tasks.audit_failed",
			Detail: "the action was taken but its audit record could not be written"})
		return false
	}
	return true
}

// deny queues a Denied record (async; denials are high-volume) for a refusal
// this package decided.
func (s *Server) deny(r *http.Request, p *auth.Principal, action string, id tasks.RunID, need rbac.Requirement, reason string) {
	e := audit.Event{
		Action: action, Outcome: audit.Denied, Actor: auditActor(p, r), Target: target(id), Reason: reason,
		Route: routePattern(r),
	}
	if !need.IsZero() {
		e.Permission = need.String()
	}
	s.d.Audit.Emit(r.Context(), e)
}

// routePattern is the matched route's pattern ("POST /api/core/v1/tasks/runs/{id}/cancel"),
// never the raw path (05-rbac 7.1: a record names the pattern).
func routePattern(r *http.Request) string {
	p, _ := r.Context().Value(routeKey{}).(string)
	return p
}

// sameActor reports whether a run was started by the caller: the caller's whole
// stamped Actor, user and credential class, equals the run's (the Actor the
// executor stamps and stores, so the two agree on who "the run's actor" is). It
// decides only whether the cancel is audited; it grants nothing, since the run's
// own actor needs the kind's Manage and Cancel like anyone else (owner ruling
// 2026-11-22, F5-18 M1). The same user over an API key after a session start is
// another actor, and its cancel is audited.
func sameActor(p *auth.Principal, v tasks.RunView) bool {
	a := actorOf(p)
	return a != (tasks.Actor{}) && a == v.Actor
}

// cancelRun: POST /runs/{id}/cancel. The permission (the definition's
// Perms.Manage AND its Perms.Cancel, omitted Perms.Start; not the run's own
// actor and not core:tasks.manage alone) is the executor's; this handler adds
// the audit record when the caller is not the run's actor.
func (s *Server) cancelRun(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	id := runID(r)
	// The view may be refused (a run the caller may cancel but not view): the
	// cancel is still the executor's call, and the audit record then cannot
	// show the run's actor, so it records the cancel as another actor's.
	before, viewErr := s.viewable(r)
	if viewErr != nil && !errors.Is(viewErr, tasks.ErrRunNotFound) {
		s.fail(w, r, viewErr)
		return
	}
	// A cancel also takes down the runs the run enqueued, but only those the
	// caller may cancel (F5-18 C6). The ones it left running are listed by the
	// report and named in the audit record, whoever the caller is: a run the
	// caller may not cancel can hang from a run it owns (a child that carries
	// another actor), so skipping one is not limited to a stranger's cancel.
	ctx, report := executor.WithCancelReport(r.Context())
	cancelErr := s.d.Client.Cancel(ctx, id)
	// The error is the executor's answer, but the action may have been taken
	// before it: the run's own stop committed and a later step failed (a child
	// that could not be stopped, a repeat cancel finishing a cascade). A cancel
	// that changed nothing has nothing to audit and fails as before; one that
	// changed something is audited first and then fails.
	if cancelErr != nil && !report.Acted() {
		s.fail(w, r, cancelErr)
		return
	}
	skipped := report.Skipped()
	if viewErr != nil || !sameActor(p, before) || len(skipped) > 0 {
		details := map[string]any{}
		if len(skipped) > 0 {
			ids := make([]string, len(skipped))
			for i, id := range skipped {
				ids[i] = string(id)
			}
			details["skipped"] = ids
		}
		if viewErr == nil {
			details["kind"] = string(before.Kind)
			// A system run is named in its own field rather than as a
			// prefixed run_actor, so a reader never parses an in-band prefix.
			if before.Actor.System != "" {
				details["run_actor_system"] = before.Actor.System
			} else {
				details["run_actor"] = before.Actor.UserID
			}
		}
		if !s.record(w, r, p, actionCancel, id, details) {
			return
		}
	}
	if cancelErr != nil {
		s.fail(w, r, cancelErr)
		return
	}
	s.respondRun(w, r, p, id)
}

// respondRun answers 200 with the run as it reads now; when the re-read
// fails (the run was deleted meanwhile) the action stands and the answer is
// 204.
func (s *Server) respondRun(w http.ResponseWriter, r *http.Request, p *auth.Principal, id tasks.RunID) {
	v, err := s.d.Client.Get(r.Context(), id)
	if err != nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	s.writeJSON(w, http.StatusOK, s.runView(r.Context(), p, v))
}

// discardRun: DELETE /runs/{id} (Client.Discard: the cancel permission rule,
// Manage AND Cancel;
// 409 tasks.run_active while the run is live).
func (s *Server) discardRun(w http.ResponseWriter, r *http.Request, _ *auth.Principal) {
	if err := s.d.Client.Discard(r.Context(), runID(r)); err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// verifiedGate applies approve's and decide's rules in front of the executor:
// the caller satisfies the definition's requirement (need, when the definition
// is known) AND its Perms.Manage (manage, owner ruling 2026-11-22; the executor
// applies the same AND through mayControl, this early refusal is so the denial
// names the scope that is missing), and the credential is a verified method
// (SEC-24, judged against need alone). It answers false, having written the
// refusal and queued its denial record.
func (s *Server) verifiedGate(w http.ResponseWriter, r *http.Request, p *auth.Principal, action string, id tasks.RunID, need, manage rbac.Requirement) bool {
	if !need.IsZero() && !p.Perms.Satisfies(need) {
		s.deny(r, p, action, id, need, "permission_denied")
		s.write(w, r, forbidden(need))
		return false
	}
	if !manage.IsZero() && !p.Perms.Satisfies(manage) {
		s.deny(r, p, action, id, manage, "permission_denied")
		s.write(w, r, forbidden(manage))
		return false
	}
	if !s.verify(p, need) {
		s.deny(r, p, action, id, need, "unverified_method")
		s.write(w, r, problem{Status: http.StatusForbidden, Code: "tasks.verified_method_required",
			Detail: "approving or deciding a run needs an interactive sign-in, or an API key that names the approval scope", Required: need.String()})
		return false
	}
	return true
}

// approveBody is POST /runs/{id}/approve.
type approveBody struct {
	Rows   []string `json:"rows"`
	Reject bool     `json:"reject"`
	Reason string   `json:"reason"`
	Window string   `json:"window"` // wait for this maintenance window instead of running now
}

// approveRun: POST /runs/{id}/approve {rows, reject, reason}. Needs the
// definition's Perms.Manage AND Perms.Approve, and a verified method.
func (s *Server) approveRun(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	raw, bad := readBody(w, r)
	if bad != nil {
		s.write(w, r, *bad)
		return
	}
	var b approveBody
	if bad := decodeStrict(raw, &b); bad != nil {
		s.write(w, r, *bad)
		return
	}
	switch {
	case len(b.Reason) > maxReason:
		s.write(w, r, invalid(fieldError{Field: "/body/reason", Code: "too_long", Message: "must be at most 1024 bytes"}))
		return
	case b.Reject && len(b.Rows) > 0:
		s.write(w, r, invalid(fieldError{Field: "/body/rows", Code: "conflicts_with_reject", Message: "a rejection names no rows"}))
		return
	}
	v, err := s.viewable(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	action := actionApprove
	if b.Reject {
		action = actionReject
	}
	// A run whose definition is not loaded (held, retired) is still behind
	// the verified-method rule; the executor then answers 409 held or 404.
	var need, manage rbac.Requirement
	if def := s.defs[v.Kind]; def != nil {
		perms := tasks.CommonOf(def).Perms
		need, manage = perms.Approve, perms.Manage
	}
	if !s.verifiedGate(w, r, p, action, v.ID, need, manage) {
		return
	}
	// Accepting starts the plan's apply run, which the executor judges on Start
	// and the app's floor against the approver. Checked here first only to
	// shape the answer; a rejection is a decision and is never floored.
	if !b.Reject {
		if f, ok := s.floors[v.Kind]; ok && !p.Perms.Satisfies(f) {
			missing := missingScope(p, f)
			s.deny(r, p, action, v.ID, rbac.Need(missing), reasonCoRequirement)
			s.write(w, r, floorProblem(missing, p.Method == auth.MethodAuthDisabled))
			return
		}
	}
	req := tasks.ApproveRequest{Rows: b.Rows, Reject: b.Reject, Reason: b.Reason, Window: b.Window}
	if err := s.d.Approver.Approve(r.Context(), v.ID, req); err != nil {
		s.fail(w, r, err)
		return
	}
	details := map[string]any{"kind": string(v.Kind), "rows": len(b.Rows)}
	if b.Reason != "" {
		details["reason"] = b.Reason
	}
	if !s.record(w, r, p, action, v.ID, details) {
		return
	}
	s.respondRun(w, r, p, v.ID)
}

// paramsAllow applies the definition's Permissions.ParamRequirement to the run's
// stored params for a decision that carries the run on (resume, finish): a run
// whose params ask for more than its Start requirement covers is continued only
// by a caller who holds that too. A definition without the hook, or not loaded
// here, asks nothing (the executor answers a held kind itself). It answers
// false, having written the refusal and queued its denial record.
func (s *Server) paramsAllow(w http.ResponseWriter, r *http.Request, p *auth.Principal, action string, v tasks.RunView) bool {
	def := s.defs[v.Kind]
	if def == nil {
		return true
	}
	hook := tasks.CommonOf(def).Perms.ParamRequirement
	if hook == nil {
		return true
	}
	rec, err := s.d.Runs.Get(r.Context(), v.ID)
	if err != nil {
		s.fail(w, r, err)
		return false
	}
	need := hook(rec.Params)
	if need.IsZero() || p.Perms.Satisfies(need) {
		return true
	}
	s.deny(r, p, action, v.ID, need, "permission_denied")
	s.write(w, r, forbidden(need))
	return false
}

// decideBody is POST /runs/{id}/decide.
type decideBody struct {
	Decision string `json:"decision"`
}

// decideRun: POST /runs/{id}/decide {"decision": "resume"|"finish"|"drop"}
// for a run awaiting a decision. Needs the definition's Perms.Manage AND its
// Perms.Approve (else Perms.Start), and a verified method. resume and finish record
// core.task.approve, drop records core.task.reject.
func (s *Server) decideRun(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	raw, bad := readBody(w, r)
	if bad != nil {
		s.write(w, r, *bad)
		return
	}
	var b decideBody
	if bad := decodeStrict(raw, &b); bad != nil {
		s.write(w, r, *bad)
		return
	}
	var d tasks.Decision
	action := actionApprove
	switch strings.ToLower(b.Decision) {
	case "resume":
		d = tasks.DecideResume
	case "finish":
		d = tasks.DecideFinish
	case "drop":
		d, action = tasks.DecideDrop, actionReject
	default:
		s.write(w, r, invalid(fieldError{Field: "/body/decision", Code: "invalid_enum", Message: `must be "resume", "finish" or "drop"`}))
		return
	}
	v, err := s.viewable(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var need, manage rbac.Requirement
	if def := s.defs[v.Kind]; def != nil {
		c := tasks.CommonOf(def)
		need, manage = c.Perms.Approve, c.Perms.Manage
		if need.IsZero() {
			need = c.Perms.Start
		}
	}
	if !s.verifiedGate(w, r, p, action, v.ID, need, manage) {
		return
	}
	if d != tasks.DecideDrop && !s.paramsAllow(w, r, p, action, v) {
		return
	}
	if err := s.d.Client.Decide(r.Context(), v.ID, d); err != nil {
		s.fail(w, r, err)
		return
	}
	if !s.record(w, r, p, action, v.ID, map[string]any{"kind": string(v.Kind), "decision": strings.ToLower(b.Decision)}) {
		return
	}
	s.respondRun(w, r, p, v.ID)
}
