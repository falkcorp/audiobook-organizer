// file: core/internal/executor/module_client.go
// guid: 7b3e1a95-0c64-4d28-9f1e-52a8d6c4e703

package executor

import (
	"context"
	"fmt"
	"iter"
	"slices"

	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
)

// moduleKey is the context key of a module client's call. Its type is
// unexported, so only ModuleClient can put a module's name where principal
// reads it: a caller cannot hand the executor a system actor through a
// context.
type moduleKey struct{}

// moduleChecker is the checker of a module's system actor for every operation
// but a start (opsChecker), marked with the module so mayView and moduleMayAct
// can tell a module's own kinds.
type moduleChecker struct {
	rbac.Checker
	module string
}

// principal is the caller of a Client call: the request's principal
// (Options.Principal) when ctx carries one, else, for a call made through a
// ModuleClient, the module's system actor with its checker (SEC2-15), else
// none (a kernel-internal call, which the executor does not permission-check).
// The request's principal wins: a module that serves a request acts as the
// user it serves.
func (e *executor) principal(ctx context.Context) (tasks.Actor, rbac.Checker, bool) {
	if e.opts.Principal != nil {
		if a, who, ok := e.opts.Principal(ctx); ok {
			return a, who, true
		}
	}
	if m, ok := ctx.Value(moduleKey{}).(string); ok && m != "" {
		return tasks.Actor{AuthMethod: systemMethod, System: m}, moduleChecker{Checker: e.opsChecker(m), module: m}, true
	}
	return tasks.Actor{}, nil, false
}

// moduleMayAct is the kind gate Start applies (moduleReach), applied to an
// operation on an existing run: a module's system actor may cancel, discard or
// decide only a run of a kind the module owns or lists in TaskStarts, or a run the
// module itself started. A checker that is not a module's (a request's principal)
// is not gated here: its own permissions decide.
//
// The gate is only half the rule, and deliberately the narrower half for a
// listed foreign kind (least privilege, a ruling that narrows the wording of
// SEC2-15's first draft): opsChecker holds no scope of another namespace, so a
// module may cancel or discard its OWN runs of a listed foreign kind (the actor
// match below) but not anyone else's, although this gate lets that kind through.
func (e *executor) moduleMayAct(who rbac.Checker, rec tasks.RunRecord, actor tasks.Actor) bool {
	mc, ok := who.(moduleChecker)
	if !ok {
		return true
	}
	if actor != (tasks.Actor{}) && actor == rec.Actor {
		return true
	}
	return rec.Kind.Module() == mc.module || slices.Contains(e.starts[mc.module], rec.Kind)
}

// ModuleClient is module's tasks.Client over x (module.Deps.Tasks, 05-tasks
// 5T.3.10). A call made inside a request acts as that request's principal. A
// call with no request in its context acts as the module's system actor:
// Start stamps it over whatever req.Actor the caller set, so a module cannot
// start a run as another actor, and every method applies the route's own
// permission rule to that actor. The actor may start the module's own kinds
// and the kinds its manifest lists in TaskStarts, holds no core:admin and no
// AuthRequired scope, and reads the runs of its own kinds.
//
// x must be an executor this package built.
func ModuleClient(x tasks.Executor, module string) (tasks.Client, error) {
	e, ok := x.(*executor)
	if !ok {
		return nil, fmt.Errorf("executor: ModuleClient over %T, not an executor built by New", x)
	}
	if module == "" {
		return nil, fmt.Errorf("executor: ModuleClient needs a module")
	}
	return moduleClient{e: e, module: module}, nil
}

// moduleClient is tasks.Client with the module in every call's context.
type moduleClient struct {
	e      *executor
	module string
}

var _ tasks.Client = moduleClient{}

var _ tasks.PlanApprover = moduleClient{}
var _ tasks.RunRecords = moduleClient{}
var _ tasks.SubjectRows = moduleClient{}

func (m moduleClient) ctx(ctx context.Context) context.Context {
	return context.WithValue(ctx, moduleKey{}, m.module)
}

func (m moduleClient) Start(ctx context.Context, kind tasks.Kind, req tasks.StartRequest) (tasks.RunRef, error) {
	// The actor is never the caller's to name: with no principal in ctx the
	// executor acts as req.Actor, so it is set here, and with one it is
	// overwritten by the stamp.
	req.Actor = tasks.Actor{AuthMethod: systemMethod, System: m.module}
	return m.e.Start(m.ctx(ctx), kind, req)
}

func (m moduleClient) Get(ctx context.Context, id tasks.RunID) (tasks.RunView, error) {
	return m.e.Get(m.ctx(ctx), id)
}

func (m moduleClient) Rows(ctx context.Context, id tasks.RunID) iter.Seq2[tasks.Row, error] {
	return m.e.Rows(m.ctx(ctx), id)
}

func (m moduleClient) Row(ctx context.Context, id tasks.RunID, rowID string) (tasks.Row, bool, error) {
	return m.e.Row(m.ctx(ctx), id, rowID)
}

func (m moduleClient) Checkpoint(ctx context.Context, id tasks.RunID, name string) ([]byte, bool, error) {
	return m.e.Checkpoint(m.ctx(ctx), id, name)
}

func (m moduleClient) Runs(ctx context.Context, q tasks.RunQuery) iter.Seq2[tasks.RunView, error] {
	return m.e.Runs(m.ctx(ctx), q)
}

func (m moduleClient) Cancel(ctx context.Context, id tasks.RunID) error {
	return m.e.Cancel(m.ctx(ctx), id)
}

func (m moduleClient) Decide(ctx context.Context, id tasks.RunID, d tasks.Decision) error {
	return m.e.Decide(m.ctx(ctx), id, d)
}

func (m moduleClient) Pause(ctx context.Context, reason string) error {
	return m.e.Pause(m.ctx(ctx), reason)
}

func (m moduleClient) Unpause(ctx context.Context) error { return m.e.Unpause(m.ctx(ctx)) }

func (m moduleClient) PauseState(ctx context.Context) (tasks.Pause, bool, error) {
	return m.e.PauseState(m.ctx(ctx))
}

func (m moduleClient) Timeline(ctx context.Context, q tasks.TimelineQuery) ([]tasks.RunView, error) {
	return m.e.Timeline(m.ctx(ctx), q)
}

func (m moduleClient) Log(ctx context.Context, id tasks.RunID, q tasks.PageQuery) iter.Seq2[tasks.LogLine, error] {
	return m.e.Log(m.ctx(ctx), id, q)
}

func (m moduleClient) Discard(ctx context.Context, id tasks.RunID) error {
	return m.e.Discard(m.ctx(ctx), id)
}

// ApprovePlan is tasks.PlanApprover: a module's approval of a Fixer plan run, on
// behalf of the person whose request it serves. It is refused with
// tasks.ErrNotPermitted when ctx carries no request principal: the module's system
// actor never approves a plan, so no hook, worker or run body can write rows a
// person did not pick. With one, the executor's own rule applies (Perms.Manage
// AND Perms.Approve of the run's kind).
func (m moduleClient) ApprovePlan(ctx context.Context, id tasks.RunID, a tasks.ApproveRequest) (tasks.RunRef, error) {
	if m.e.opts.Principal == nil {
		return tasks.RunRef{}, fmt.Errorf("%w: approve %s: no request principal", tasks.ErrNotPermitted, id)
	}
	if _, _, ok := m.e.opts.Principal(ctx); !ok {
		return tasks.RunRef{}, fmt.Errorf("%w: approve %s: no request principal", tasks.ErrNotPermitted, id)
	}
	return m.e.approve(m.ctx(ctx), id, a)
}

func (m moduleClient) Checkpoints(ctx context.Context, id tasks.RunID, prefix string) iter.Seq2[[]byte, error] {
	return m.e.Checkpoints(m.ctx(ctx), id, prefix)
}

func (m moduleClient) RowsBySubject(ctx context.Context, q tasks.SubjectRowQuery) iter.Seq2[tasks.RunRow, error] {
	return m.e.RowsBySubject(m.ctx(ctx), q)
}
