// file: core/kernel/system_start.go
// version: 1.0.0
// guid: 5a9d2e71-6c43-4b18-8f0a-3d7e1c9b4a65
// last-edited: 2026-11-28

package kernel

import (
	"context"
	"fmt"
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
//     flagged kind is declared by a Schedule of its own, by a ConsumeIntoTask
//     consumer of its own module, or by a core service that stages it (the AI
//     batch poll's apply kinds); a flag with none of them is an unused grant and
//     is refused, with the outbox or the service wired or not. A consumer's
//     target of another module is refused.
//   - the rule (systemStartRuleProblems, with the built executor): every
//     scheduled kind is started under CheckSchedule, every consumer's target
//     under CheckOutbox, and each of them under CheckEnqueue, by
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

// stageServices lists the core services that stage module runs. No service is
// wired on this branch: the AI router and its batch poll are F7-03 and F7-09's,
// and the router's Stager is built from executor.ServiceStager with the
// router's HasApplyKind as declares; F7-09 returns it here. A test declares
// one through bootseam.Seams.StageServices.
func (k *Kernel) stageServices() []stageService { return k.stageSvcs }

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

// outboxTaskTargets is the ConsumeIntoTask consumers declared at boot. The
// kernel's outbox is not built yet: nothing in boot.go builds a kernelOutbox
// until F6-03 wires Manifest.OutboxConsumers and Registrar.OutboxHandler
// (outbox.go), so there is none to list and no kind may carry SystemStart for a
// consumer; the owner sets the flag only when it declares the consumer (books:
// KindDeps.RelocationConsumer). F6-03 returns ko.ob.TaskConsumers() here.
func (k *Kernel) outboxTaskTargets() []outbox.TaskConsumer { return nil }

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
	for _, c := range targets {
		if c.Owner != c.Kind.Module() {
			probs = append(probs, module.NewProblem(module.ID(c.Owner), module.ProblemInvalidRegistration,
				fmt.Errorf("outbox consumer %s starts %s, a kind of module %s: a consumer starts its own module's kinds only", c.Name, c.Kind, c.Kind.Module())))
			continue
		}
		target[c.Kind] = true
	}
	for _, d := range defs {
		if d == nil {
			continue
		}
		c := tasks.CommonOf(d)
		if c.Perms.SystemStart == "" || c.Schedule != nil || target[d.Kind()] || declaredByService(stages, d.Kind()) != "" {
			continue
		}
		probs = append(probs, module.NewProblem(module.ID(d.Kind().Module()), module.ProblemInvalidRegistration,
			fmt.Errorf("task kind %s carries Permissions.SystemStart but declares no Schedule and is neither an outbox consumer's target nor a kind a core service declares: the grant is unused", d.Kind())))
	}
	return probs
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
	return probs
}
