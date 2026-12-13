// file: core/kernel/system_start.go
// guid: 5a9d2e71-6c43-4b18-8f0a-3d7e1c9b4a65

package kernel

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/falkcorp/mediacore/internal/bootseam"
	"github.com/falkcorp/mediacore/internal/executor"
	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/outbox"
	"github.com/falkcorp/mediacore/tasks"
)

// P7's check of Permissions.SystemStart (05-tasks 5T.3.8; the executor's
// admitsSystemStart is the rule). A kind carries the flag exactly when the
// executor itself starts it on the system's behalf, and the executor's REAL
// start rule is evaluated for every such start, so the boot can not drift from
// what StartIn does at run time:
//
//   - declarations (systemStartDeclProblems, pure, so Describe shows them): a
//     flagged kind is declared by a Schedule or a Debounce of its own, by a ConsumeIntoTask
//     consumer of its own module, or by a core service that stages it (the AI
//     batch poll's apply kinds); a flag with none of them is an unused grant and
//     is refused, with the outbox or the service wired or not. A consumer's
//     target of another module is refused.
//   - the rule (systemStartRuleProblems, with the built executor): every
//     scheduled kind is started under CheckSchedule, every Debounce kind under
//     CheckDebounce, every consumer's target under CheckOutbox, and each of them under CheckEnqueue, by
//     executor.CheckSystemStart, the function permitStart answers, and every kind
//     a core service declares is started under the service origin by
//     executor.CheckServiceStart. A scheduled
//     kind whose Start its module's system actor cannot hold and that has no
//     flag is refused here, with the refusal StartIn would give, so a schedule
//     that could never fire fails the boot instead of every tick.
//
// An rc.Enqueue by a running system-started run is declared by the run's own
// definition (tasks.Common.Enqueues): the executor refuses a child of a
// system-started run that its parent does not name, and registration refuses a
// name that is not registered or that the declaring module could not reach. A
// kind therefore needs the flag for an enqueue only as a scheduled kind or a
// consumer's target as well, and a flagged kind is reached by a system-started
// run of its module only where that run's definition lists it.

// stageService is a core service that stages module runs through its own
// service stager (executor.ServiceStager): its name, and its answer to "did the
// kind's owner declare it for this service". The owner's declaration is the
// service's own catalog (the AI batch poll's apply kinds are the kinds its
// capabilities registered through BatchApplyTask), so no SDK field names it.
type stageService struct {
	name     string
	declares func(tasks.Kind) bool
}

// stageServices lists the core services that stage module runs: under the
// integrations switch the AI router, whose Stager is built from
// executor.ServiceStager with the router's HasApplyKind as declares
// (integrations_boot.go bindIntegrationsStager), and whatever a test declared
// through bootseam.Seams.StageServices.
func (k *Kernel) stageServices() []stageService {
	out := slices.Clone(k.stageSvcs)
	if k.integ != nil {
		out = append(out, stageService{name: aiStageService, declares: k.aiDeclares})
	}
	if d := k.derivedStage(); d != nil {
		out = append(out, *d) // Run step (3a)'s boot stage of the derived builds
	}
	return out
}

// bootStageServices reads the services a test's boot declared.
func bootStageServices(ctx context.Context) []stageService {
	s := bootseam.From(ctx)
	if s == nil {
		return nil
	}
	var out []stageService
	for _, d := range s.StageServices {
		svc := stageService{name: d.Name}
		if d.Declares != nil {
			svc.declares = func(k tasks.Kind) bool { return d.Declares(string(k)) }
		}
		out = append(out, svc)
	}
	return out
}

// outboxTaskTargets is the ConsumeIntoTask consumers registered with the
// kernel's outbox (outbox.TaskConsumers: a fresh slice under the outbox's mutex),
// or nil when the app built no outbox. The set is complete only after the outbox
// froze (identityConsume: declare, register, freeze): B1's one-shot
// executor.BindOutboxTargets binds whatever the read in constructTasks returns,
// and a read before the freeze sees the consumers registered so far and no more.
func (k *Kernel) outboxTaskTargets() []outbox.TaskConsumer {
	f := k.flip()
	if f == nil {
		return nil
	}
	return f.outbox.ob.TaskConsumers()
}

// outboxTargetKinds is the kinds of the declared consumer targets, the set the
// executor's outbox origin admits (executor.BindOutboxTargets). It is never nil:
// an app with no task consumers binds an empty set, which the executor accepts,
// where a nil set would mean the binding was forgotten and is refused.
func outboxTargetKinds(targets []outbox.TaskConsumer) []tasks.Kind {
	kinds := make([]tasks.Kind, 0, len(targets))
	for _, c := range targets {
		kinds = append(kinds, c.Kind)
	}
	return kinds
}

// systemStartDeclProblems is the declaration half of the check, over defs and
// the declared consumer targets.
func systemStartDeclProblems(defs []tasks.Definition, targets []outbox.TaskConsumer, stages []stageService) []module.Problem {
	var probs []module.Problem
	for _, s := range stages {
		if s.name == "" || strings.Contains(s.name, ":") || s.declares == nil {
			probs = append(probs, module.NewProblem(coreModuleID, module.ProblemInvalidRegistration,
				fmt.Errorf("a service that stages module runs needs a name without ':' and a declaration, got %q", s.name)))
		}
	}
	target := make(map[tasks.Kind]bool, len(targets))
	debounced := make(map[tasks.Kind]bool)
	for _, d := range defs {
		if d != nil && tasks.CommonOf(d).Debounce != nil {
			debounced[d.Kind()] = true
		}
	}
	for _, c := range targets {
		if debounced[c.Kind] {
			// A consumer's start is held, not made: a Debounce start returns no run,
			// and the consumer's cursor advances with the run it staged.
			probs = append(probs, module.NewProblem(module.ID(c.Owner), module.ProblemInvalidRegistration,
				fmt.Errorf("outbox consumer %s targets %s, a Debounce kind: a consumer's start is a run staged with its cursor, and a Debounce start is held, not made", c.Name, c.Kind)))
			continue
		}
		if c.Owner != c.Kind.Module() {
			probs = append(probs, module.NewProblem(module.ID(c.Owner), module.ProblemInvalidRegistration,
				fmt.Errorf("outbox consumer %s starts %s, a kind of module %s: a consumer starts its own module's kinds only", c.Name, c.Kind, c.Kind.Module())))
			continue
		}
		target[c.Kind] = true
	}
	enqueued := enqueuedByOwnModule(defs, systemStartable(defs, targets, stages))
	for _, d := range defs {
		if d == nil {
			continue
		}
		c := tasks.CommonOf(d)
		if c.Perms.SystemStart == "" || c.Schedule != nil || c.Debounce != nil || target[d.Kind()] || declaredByService(stages, d.Kind()) != "" || enqueued[d.Kind()] {
			continue
		}
		probs = append(probs, module.NewProblem(module.ID(d.Kind().Module()), module.ProblemInvalidRegistration,
			fmt.Errorf("task kind %s carries Permissions.SystemStart but declares no Schedule or Debounce and is neither an outbox consumer's target, nor a kind a core service declares, nor a kind a system-started run of its module declares in Enqueues: the grant is unused", d.Kind())))
	}
	return probs
}

// systemStartable is the kinds a run can have that the system started: a kind
// with a Schedule, an outbox consumer's target, a kind a core service declares,
// and, transitively, every kind such a kind declares in Enqueues (a child of a
// system-started run is itself system-started, so what it enqueues is limited
// the same way). It is keyed by kind and holds the kind's definition.
func systemStartable(defs []tasks.Definition, targets []outbox.TaskConsumer, stages []stageService) map[tasks.Kind]tasks.Definition {
	byKind := make(map[tasks.Kind]tasks.Definition, len(defs))
	for _, d := range defs {
		if d != nil {
			byKind[d.Kind()] = d
		}
	}
	consumer := make(map[tasks.Kind]bool, len(targets))
	for _, c := range targets {
		consumer[c.Kind] = true
	}
	out := make(map[tasks.Kind]tasks.Definition)
	var queue []tasks.Definition
	for _, d := range defs { // defs order, so the walk is deterministic
		if d != nil && (tasks.CommonOf(d).Schedule != nil || consumer[d.Kind()] || declaredByService(stages, d.Kind()) != "") {
			out[d.Kind()] = d
			queue = append(queue, d)
		}
	}
	for len(queue) > 0 {
		p := queue[0]
		queue = queue[1:]
		for _, k := range tasks.CommonOf(p).Enqueues {
			if c, ok := byKind[k]; ok && out[k] == nil {
				out[k] = c
				queue = append(queue, c)
			}
		}
	}
	return out
}

// enqueuedByOwnModule is the kinds a system-started run of the SAME module
// declares in Enqueues: the only enqueued kinds whose Permissions.SystemStart
// can apply (moduleReach lifts the requirement for a kind of the enqueuing
// module's own, never for a listed foreign kind).
func enqueuedByOwnModule(defs []tasks.Definition, startable map[tasks.Kind]tasks.Definition) map[tasks.Kind]bool {
	out := make(map[tasks.Kind]bool)
	for _, d := range defs {
		if d == nil || startable[d.Kind()] == nil {
			continue
		}
		for _, k := range tasks.CommonOf(d).Enqueues {
			if k.Module() == d.Kind().Module() {
				out[k] = true
			}
		}
	}
	return out
}

// declaredByService is the name of the first service that declares kind, or "".
func declaredByService(stages []stageService, kind tasks.Kind) string {
	for _, s := range stages {
		if s.declares != nil && s.declares(kind) {
			return s.name
		}
	}
	return ""
}

// systemStartRuleProblems is the rule half of the check: the executor's real
// start rule over every declared start of every kind.
func systemStartRuleProblems(x tasks.Executor, defs []tasks.Definition, targets []outbox.TaskConsumer, stages []stageService) []module.Problem {
	var probs []module.Problem
	check := func(owner string, kind tasks.Kind, from executor.CheckOrigin, what string) {
		if err := executor.CheckSystemStart(x, owner, kind, from); err != nil {
			probs = append(probs, module.NewProblem(module.ID(owner), module.ProblemInvalidRegistration,
				fmt.Errorf("%s %s: its owner's system actor may not start it from the %s origin (%w)", what, kind, from, err)))
		}
	}
	for _, d := range defs {
		if d == nil || tasks.CommonOf(d).Schedule == nil {
			continue
		}
		owner := d.Kind().Module()
		check(owner, d.Kind(), executor.CheckSchedule, "scheduled task kind")
		check(owner, d.Kind(), executor.CheckEnqueue, "scheduled task kind")
	}
	for _, d := range defs {
		// A Debounce kind's flush is the executor's own start of it: the flush
		// origin is asked of the kind itself. It is not a system origin, so the
		// kind's Enqueues are not in systemStartable (their children are judged on
		// Start), and no CheckEnqueue is asked for it.
		if d != nil && tasks.CommonOf(d).Debounce != nil {
			check(d.Kind().Module(), d.Kind(), executor.CheckDebounce, "debounce task kind")
		}
	}
	for _, s := range stages {
		if s.declares == nil {
			continue // refused by systemStartDeclProblems
		}
		for _, d := range defs {
			if d == nil || !s.declares(d.Kind()) {
				continue
			}
			if err := executor.CheckServiceStart(x, s.name, s.declares, d.Kind()); err != nil {
				owner := d.Kind().Module()
				probs = append(probs, module.NewProblem(module.ID(owner), module.ProblemInvalidRegistration,
					fmt.Errorf("task kind %s, declared for the %s service: its owner's system actor may not be started by that service (%w)", d.Kind(), s.name, err)))
			}
		}
	}
	for _, c := range targets {
		if c.Owner != c.Kind.Module() {
			continue // refused by systemStartDeclProblems; the rule is the owner's alone
		}
		check(c.Owner, c.Kind, executor.CheckOutbox, "outbox consumer "+c.Name+" target")
		check(c.Owner, c.Kind, executor.CheckEnqueue, "outbox consumer "+c.Name+" target")
	}
	// Every (parent, target) pair a system-started run declares: the enqueue is
	// started as the parent's module's system actor under the executor's real
	// rule, so a target that actor could not start (no flag where it needs one,
	// or a foreign kind the module does not list) refuses the boot, naming the
	// pair, instead of failing the first time the parent runs.
	startable := systemStartable(defs, targets, stages)
	for _, p := range defs {
		if p == nil || startable[p.Kind()] == nil {
			continue
		}
		for _, k := range tasks.CommonOf(p).Enqueues {
			if startable[k] == nil {
				continue // not a definition: refused by the executor's registration
			}
			if err := executor.CheckChildStart(x, p.Kind(), k); err != nil {
				probs = append(probs, module.NewProblem(module.ID(p.Kind().Module()), module.ProblemInvalidRegistration,
					fmt.Errorf("task kind %s declares Enqueues %s: a run of it the system started could not enqueue it (%w)", p.Kind(), k, err)))
			}
		}
	}
	return probs
}
