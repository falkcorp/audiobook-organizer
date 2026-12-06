// file: core/kernel/system_start_test.go
// version: 1.0.1
// guid: c41d7a92-3e58-4f06-b9a1-72d0e8c5f3b4
// last-edited: 2026-12-06

package kernel

import (
	"github.com/falkcorp/mediacore/internal/bootseam"
	"slices"
	"strings"
	"testing"

	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/outbox"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
)

const vaultReason = "started by the scheduler's tick as gotham's system actor, which cannot hold gotham:vault (AuthRequired)"

// vaultPatrol is gotham's scheduled kind whose Start is an AuthRequired scope, so
// gotham's system actor cannot hold it (the shape of core:system.manage).
func vaultPatrol(systemStart string) tasks.Definition {
	return patrol(func(s *tasks.TaskSpec[struct{}, struct{}]) {
		s.Perms.Start = rbac.Need("gotham:vault")
		s.Perms.SystemStart = systemStart
		s.Schedule = tasks.ScheduleFromConfig("modules.gotham.tasks.schedules.patrol").Live()
	})
}

// TestSystemStart_P7RuleAtBoot: P7 runs the executor's real start rule for every
// scheduled kind. A scheduled kind whose Start its module's system actor cannot
// hold boots only with SystemStart; without it the schedule could never fire, and
// boot refuses (SystemStart necessary), and the flag on a kind a system actor
// holds changes nothing.
func TestSystemStart_P7RuleAtBoot(t *testing.T) {
	boot := func(t *testing.T, def tasks.Definition) error {
		h := newSwapHost(t)
		c := h.envConfig(nil)
		c.Modules = append(c.Modules, gotham([]tasks.Kind{patrolKind}, def).with(func(m *module.Manifest) {
			m.Settings = []module.SettingsSection{module.Settings(rooftopSection)}
			m.Permissions = []rbac.PermissionSpec{{Name: "gotham:patrol", Title: "Patrol"}, {Name: "gotham:vault", Title: "Vault", AuthRequired: true}}
		}))
		_, err := h.boot(c)
		return err
	}
	if err := boot(t, vaultPatrol(vaultReason)); err != nil {
		t.Fatalf("a scheduled kind with SystemStart whose Start the system actor cannot hold: %v, want it booted", err)
	}
	err := boot(t, vaultPatrol(""))
	if !hasKind(err, module.ProblemInvalidRegistration) || !strings.Contains(err.Error(), "scheduled task kind gotham.patrol") {
		t.Fatalf("an unflagged scheduled kind the system actor cannot hold: %v, want an invalid registration naming it", err)
	}
	holdable := patrol(func(s *tasks.TaskSpec[struct{}, struct{}]) {
		s.Perms.SystemStart = vaultReason
		s.Schedule = tasks.ScheduleFromConfig("modules.gotham.tasks.schedules.patrol").Live()
	})
	if err := boot(t, holdable); err != nil {
		t.Fatalf("a flagged scheduled kind the system actor holds: %v, want it booted", err)
	}
}

func flagged(kind tasks.Kind, reason string, scheduled bool) tasks.Definition {
	return tasks.Task(kind, tasks.TaskSpec[struct{}, struct{}]{
		Title: "Relocate the Batmobile", Effects: tasks.ReadOnly(), Resume: tasks.ResumeFromZero,
		Perms: tasks.Permissions{Start: rbac.Need("gotham:patrol"), SystemStart: reason, Manage: rbac.Need("gotham:patrol")},
		Schedule: func() *tasks.Schedule {
			if scheduled {
				return tasks.ScheduleFromConfig("modules.gotham.tasks.schedules.patrol").Live()
			}
			return nil
		}(),
		Run: func(*tasks.RC, struct{}) (struct{}, error) { return struct{}{}, nil },
	})
}

// TestSystemStart_DeclarationsP7: a flagged kind is declared by a Schedule of its
// own or by a consumer of its own module; a flag with neither is refused (an
// unused grant), with no gate on the outbox being wired, and a consumer's target
// of another module is refused.
func TestSystemStart_DeclarationsP7(t *testing.T) {
	const kind tasks.Kind = "gotham.relocate"
	consumer := func(owner string, k tasks.Kind) []outbox.TaskConsumer {
		return []outbox.TaskConsumer{{Name: "gotham.relocated", Owner: owner, Kind: k}}
	}
	cases := []struct {
		name    string
		def     tasks.Definition
		targets []outbox.TaskConsumer
		problem string // substring; "" means none
	}{
		{"flag declared by a Schedule", flagged(kind, vaultReason, true), nil, ""},
		{"flag declared by a consumer of its module", flagged(kind, vaultReason, false), consumer("gotham", kind), ""},
		{"flag with no declaration", flagged(kind, vaultReason, false), nil, "the grant is unused"},
		{"a consumer's target of another module", flagged(kind, vaultReason, false), consumer("arkham", kind), "a consumer starts its own module's kinds only"},
		{"no flag and no declaration", flagged(kind, "", false), nil, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			probs := systemStartDeclProblems([]tasks.Definition{tc.def}, tc.targets, nil)
			switch {
			case tc.problem == "" && len(probs) != 0:
				t.Fatalf("problems = %v, want none", probs)
			case tc.problem != "" && !slices.ContainsFunc(probs, func(p module.Problem) bool { return strings.Contains(p.Error(), tc.problem) }):
				t.Fatalf("problems = %v, want one containing %q", probs, tc.problem)
			}
		})
	}
}

// TestSystemStart_DebounceKindIsNoConsumerTarget (F5-18 cell 18): a ConsumeIntoTask
// consumer stages its run with its cursor in one batch, and a Debounce start is
// held, not made, so a Debounce kind is refused as a consumer's target; the same
// consumer of a kind without Debounce is accepted.
func TestSystemStart_DebounceKindIsNoConsumerTarget(t *testing.T) {
	const kind tasks.Kind = "gotham.relocate"
	target := []outbox.TaskConsumer{{Name: "gotham.relocated", Owner: "gotham", Kind: kind}}
	build := func(debounced bool) tasks.Definition {
		return tasks.Task(kind, tasks.TaskSpec[struct{}, struct{}]{
			Title: "Relocate the Batmobile", Effects: tasks.ReadOnly(), Resume: tasks.ResumeFromZero,
			Perms: tasks.Permissions{Start: rbac.Need("gotham:patrol"), Manage: rbac.Need("gotham:patrol")},
			Debounce: func() *tasks.Debounce {
				if debounced {
					return &tasks.Debounce{}
				}
				return nil
			}(),
			Run: func(*tasks.RC, struct{}) (struct{}, error) { return struct{}{}, nil },
		})
	}
	if probs := systemStartDeclProblems([]tasks.Definition{build(false)}, target, nil); len(probs) != 0 {
		t.Fatalf("a consumer of a plain kind: problems = %v, want none", probs)
	}
	probs := systemStartDeclProblems([]tasks.Definition{build(true)}, target, nil)
	if !slices.ContainsFunc(probs, func(p module.Problem) bool { return strings.Contains(p.Error(), "a Debounce kind") }) {
		t.Fatalf("a consumer of a Debounce kind: problems = %v, want the Debounce refusal", probs)
	}
}

// serviceDeclares is a core service's declaration of exactly the named kinds.
func serviceDeclares(name string, kinds ...tasks.Kind) []stageService {
	return []stageService{{name: name, declares: func(k tasks.Kind) bool { return slices.Contains(kinds, k) }}}
}

// vaultApply is gotham's flagged kind with an AuthRequired Start and no Schedule:
// the shape of an AI apply kind, declared by a core service and no one else.
func vaultApply(systemStart string) tasks.Definition {
	return patrol(func(s *tasks.TaskSpec[struct{}, struct{}]) {
		s.Perms.Start = rbac.Need("gotham:vault")
		s.Perms.SystemStart = systemStart
	})
}

// TestSystemStart_ServiceDeclarationP7: a flagged kind with no Schedule and no
// consumer is declared by a core service that stages it; a flag nothing declares
// is still an unused grant, and a service that names no one is refused.
func TestSystemStart_ServiceDeclarationP7(t *testing.T) {
	def := flagged("gotham.patrol", vaultReason, false)
	for _, c := range []struct {
		name    string
		stages  []stageService
		problem string
	}{
		{"declared by the service", serviceDeclares("ai", "gotham.patrol"), ""},
		{"declared by no service", serviceDeclares("ai", "gotham.other"), "the grant is unused"},
		{"no service at all", nil, "the grant is unused"},
		{"a service with no name", serviceDeclares("", "gotham.patrol"), "needs a name"},
		{"a service name with a colon", serviceDeclares("a:b", "gotham.patrol"), "needs a name"},
		{"a service with no declaration", []stageService{{name: "ai"}}, "needs a name"},
	} {
		probs := systemStartDeclProblems([]tasks.Definition{def}, nil, c.stages)
		switch {
		case c.problem == "" && len(probs) != 0:
			t.Errorf("%s: problems = %v, want none", c.name, probs)
		case c.problem != "" && !slices.ContainsFunc(probs, func(p module.Problem) bool { return strings.Contains(p.Error(), c.problem) }):
			t.Errorf("%s: problems = %v, want one containing %q", c.name, probs, c.problem)
		}
	}
}

// TestSystemStart_ServiceStageRuleAtBoot: P7 runs the executor's real start rule
// for every kind a service declares. A flagged kind the system actor cannot hold
// boots when the service declares it; an unflagged one the service declares is
// refused at boot with the refusal the poll's stage would get, instead of at the
// first job; a flag nothing declares is refused.
func TestSystemStart_ServiceStageRuleAtBoot(t *testing.T) {
	boot := func(t *testing.T, def tasks.Definition, stages []stageService) error {
		h := newSwapHost(t)
		seams := &bootseam.Seams{BuildID: swapBuild}
		for _, s := range stages {
			seams.StageServices = append(seams.StageServices, bootseam.StageServiceSeed{Name: s.name, Declares: func(k string) bool { return s.declares(tasks.Kind(k)) }})
		}
		h.ctx = bootseam.With(h.ctx, seams)
		c := h.envConfig(nil)
		c.Modules = append(c.Modules, gotham([]tasks.Kind{patrolKind}, def).with(func(m *module.Manifest) {
			m.Settings = []module.SettingsSection{module.Settings(rooftopSection)}
			m.Permissions = []rbac.PermissionSpec{{Name: "gotham:vault", Title: "Vault", AuthRequired: true}}
		}))
		_, err := h.boot(c)
		return err
	}
	if err := boot(t, vaultApply(vaultReason), serviceDeclares("ai", patrolKind)); err != nil {
		t.Fatalf("a flagged kind a service declares: %v, want it booted", err)
	}
	// A service's declaration is asked only of the kinds it names: a service that
	// declares some other kind leaves this unflagged kind to the ordinary rule.
	if err := boot(t, vaultApply(""), serviceDeclares("ai", "gotham.other")); err != nil {
		t.Fatalf("a kind no service declares, with no flag: %v, want it booted", err)
	}
	err := boot(t, vaultApply(""), serviceDeclares("ai", patrolKind))
	if !hasKind(err, module.ProblemInvalidRegistration) || !strings.Contains(err.Error(), "declared for the ai service") {
		t.Fatalf("an unflagged kind the service declares and the system actor cannot hold: %v, want an invalid registration naming the service", err)
	}
	err = boot(t, vaultApply(vaultReason), nil)
	if !hasKind(err, module.ProblemInvalidRegistration) || !strings.Contains(err.Error(), "the grant is unused") {
		t.Fatalf("a flagged kind no service declares: %v, want the unused-grant refusal", err)
	}
}

// sweepKind is gotham's unscheduled kind that a scheduled parent enqueues (sweeper
// builds it): its Start
// is an AuthRequired scope, so gotham's system actor cannot hold it (the shape of
// the label-refinement children, whose Start asks for core:system.manage).
const sweepKind tasks.Kind = "gotham.sweep"

func vaultSweep(kind tasks.Kind, systemStart string) tasks.Definition {
	return tasks.Task(kind, tasks.TaskSpec[struct{}, struct{}]{
		Title: "Sweep the rooftops", Effects: tasks.ReadOnly(), Resume: tasks.ResumeFromZero,
		Perms: tasks.Permissions{Start: rbac.Need("gotham:vault"), SystemStart: systemStart, Manage: rbac.Need("gotham:vault")},
		Run:   func(*tasks.RC, struct{}) (struct{}, error) { return struct{}{}, nil },
	})
}

// enqueuing is a gotham kind that declares targets in Enqueues, scheduled or not.
func enqueuing(kind tasks.Kind, scheduled bool, targets ...tasks.Kind) tasks.Definition {
	return tasks.Task(kind, tasks.TaskSpec[struct{}, struct{}]{
		Title: "Patrol and sweep", Effects: tasks.ReadOnly(), Resume: tasks.ResumeFromZero,
		Perms:    tasks.Permissions{Start: rbac.Need("gotham:patrol"), Manage: rbac.Need("gotham:patrol")},
		Enqueues: targets,
		Schedule: func() *tasks.Schedule {
			if scheduled {
				return tasks.ScheduleFromConfig("modules.gotham.tasks.schedules.patrol").Live()
			}
			return nil
		}(),
		Run: func(*tasks.RC, struct{}) (struct{}, error) { return struct{}{}, nil },
	})
}

// TestSystemStart_EnqueuesTargetGrantP7: a kind that a system-started run of its
// own module declares in Enqueues may carry SystemStart (the declaration is the
// grant's, as a Schedule or a consumer is); a flag on a kind nothing of these
// declares is still an unused grant, whether the kind is declared by a run that
// cannot be system-started, by a run of another module, or by no one.
func TestSystemStart_EnqueuesTargetGrantP7(t *testing.T) {
	const arkhamKind tasks.Kind = "arkham.sweep"
	const midKind tasks.Kind = "gotham.mid"
	unused := "the grant is unused"
	cases := []struct {
		name    string
		defs    []tasks.Definition
		problem string // substring; "" means none
	}{
		{"a flagged target of a scheduled parent of its module",
			[]tasks.Definition{enqueuing("gotham.patrol", true, sweepKind), vaultSweep(sweepKind, vaultReason)}, ""},
		{"a flagged target two links down a scheduled chain",
			[]tasks.Definition{enqueuing("gotham.patrol", true, midKind), enqueuing(midKind, false, sweepKind), vaultSweep(sweepKind, vaultReason)}, ""},
		{"a flagged kind no one declares",
			[]tasks.Definition{enqueuing("gotham.patrol", true), vaultSweep(sweepKind, vaultReason)}, unused},
		{"a flagged target of a parent nothing system-starts",
			[]tasks.Definition{enqueuing("gotham.patrol", false, sweepKind), vaultSweep(sweepKind, vaultReason)}, unused},
		{"a flagged target of ANOTHER module's scheduled parent",
			[]tasks.Definition{enqueuing("gotham.patrol", true, arkhamKind), vaultSweep(arkhamKind, vaultReason)}, unused},
		{"an unflagged target is no declaration problem",
			[]tasks.Definition{enqueuing("gotham.patrol", true, sweepKind), vaultSweep(sweepKind, "")}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			probs := systemStartDeclProblems(tc.defs, nil, nil)
			switch {
			case tc.problem == "" && len(probs) != 0:
				t.Fatalf("problems = %v, want none", probs)
			case tc.problem != "" && !slices.ContainsFunc(probs, func(p module.Problem) bool { return strings.Contains(p.Error(), tc.problem) }):
				t.Fatalf("problems = %v, want one containing %q", probs, tc.problem)
			}
		})
	}
}

// TestSystemStart_EnqueuesPairRuleAtBoot: P7 runs the executor's real start rule
// for every (parent, target) pair of a system-startable parent, so a target the
// parent's module system actor cannot start fails the boot naming the pair and
// not at the first tick, and the flag the grant allows makes the same pair boot.
func TestSystemStart_EnqueuesPairRuleAtBoot(t *testing.T) {
	boot := func(t *testing.T, defs ...tasks.Definition) error {
		h := newSwapHost(t)
		c := h.envConfig(nil)
		c.Modules = append(c.Modules, gotham([]tasks.Kind{patrolKind, sweepKind}, defs...).with(func(m *module.Manifest) {
			m.Settings = []module.SettingsSection{module.Settings(rooftopSection)}
			m.Permissions = []rbac.PermissionSpec{{Name: "gotham:patrol", Title: "Patrol"}, {Name: "gotham:vault", Title: "Vault", AuthRequired: true}}
		}))
		_, err := h.boot(c)
		return err
	}
	parent := func() tasks.Definition { return enqueuing(patrolKind, true, sweepKind) }
	if err := boot(t, parent(), vaultSweep(sweepKind, vaultReason)); err != nil {
		t.Fatalf("a flagged target the system actor cannot hold: %v, want it booted", err)
	}
	err := boot(t, parent(), vaultSweep(sweepKind, ""))
	if !hasKind(err, module.ProblemInvalidRegistration) || !strings.Contains(err.Error(), "gotham.patrol declares Enqueues gotham.sweep") {
		t.Fatalf("an unflagged target the system actor cannot hold: %v, want an invalid registration naming the pair", err)
	}
	// The same target, enqueued by a parent nothing system-starts, is not asked:
	// a person's run's children are judged on Start where they run.
	if err := boot(t, enqueuing(patrolKind, false, sweepKind), vaultSweep(sweepKind, "")); err != nil {
		t.Fatalf("an unflagged target of a parent nothing system-starts: %v, want it booted", err)
	}
}

// debouncedPatrol is gotham's Debounce kind whose Start is an AuthRequired scope, so
// gotham's system actor cannot hold it: the executor's flush start is the one start
// of it that skips Start.
func debouncedPatrol(systemStart string) tasks.Definition {
	return patrol(func(s *tasks.TaskSpec[struct{}, struct{}]) {
		s.Perms.Start = rbac.Need("gotham:vault")
		s.Perms.SystemStart = systemStart
		s.Debounce = &tasks.Debounce{}
	})
}

// TestSystemStart_DebounceKindDeclaresItsOwnSystemStart (F5-18 cell 18, owner item
// 35): a Debounce kind is started by the executor's flush, so a SystemStart on it
// is declared with no Schedule, no consumer and no parent run, and P7 does not
// call it an unused grant; a flag on a kind with none of the four is still
// refused. Mutant: the declaration check without the Debounce clause.
func TestSystemStart_DebounceKindDeclaresItsOwnSystemStart(t *testing.T) {
	const kind tasks.Kind = "gotham.relocate"
	build := func(debounced bool) tasks.Definition {
		return tasks.Task(kind, tasks.TaskSpec[struct{}, struct{}]{
			Title: "Relocate the Batmobile", Effects: tasks.ReadOnly(), Resume: tasks.ResumeFromZero,
			Perms: tasks.Permissions{Start: rbac.Need("gotham:patrol"), SystemStart: vaultReason, Manage: rbac.Need("gotham:patrol")},
			Debounce: func() *tasks.Debounce {
				if debounced {
					return &tasks.Debounce{}
				}
				return nil
			}(),
			Run: func(*tasks.RC, struct{}) (struct{}, error) { return struct{}{}, nil },
		})
	}
	if probs := systemStartDeclProblems([]tasks.Definition{build(true)}, nil, nil); len(probs) != 0 {
		t.Fatalf("a flagged Debounce kind: problems = %v, want none", probs)
	}
	probs := systemStartDeclProblems([]tasks.Definition{build(false)}, nil, nil)
	if !slices.ContainsFunc(probs, func(p module.Problem) bool { return strings.Contains(p.Error(), "the grant is unused") }) {
		t.Fatalf("a flagged kind with no Debounce, Schedule, consumer or parent: problems = %v, want the unused-grant refusal", probs)
	}
}

// TestSystemStart_P7AsksTheFlushOriginOfADebounceKind (F5-18 cell 18): P7 evaluates
// the executor's real rule for the flush origin of every Debounce kind. A Debounce
// kind whose Start the system actor cannot hold boots with SystemStart; one
// without it does not boot (registration refuses it); and the rule half, asked
// of the booted executor with a Debounce kind it does not know, names that kind
// under the "debounce task kind" ask, so the ask is made for every Debounce kind
// and not only the booted ones. Mutants: systemStartRuleProblems makes no
// CheckDebounce ask (the last check); CheckSystemStart without the debounce
// origin answers "unknown origin" (the first).
func TestSystemStart_P7AsksTheFlushOriginOfADebounceKind(t *testing.T) {
	h := newSwapHost(t)
	boot := func(def tasks.Definition) (*Kernel, error) {
		c := h.envConfig(nil)
		c.Modules = append(c.Modules, gotham([]tasks.Kind{patrolKind}, def).with(func(m *module.Manifest) {
			m.Settings = []module.SettingsSection{module.Settings(rooftopSection)}
			m.Permissions = []rbac.PermissionSpec{{Name: "gotham:patrol", Title: "Patrol"}, {Name: "gotham:vault", Title: "Vault", AuthRequired: true}}
		}))
		return h.boot(c)
	}
	k, err := boot(debouncedPatrol(vaultReason))
	if err != nil {
		t.Fatalf("a Debounce kind with SystemStart whose Start the system actor cannot hold: %v, want it booted", err)
	}
	if _, err := boot(debouncedPatrol("")); err == nil {
		t.Fatal("a Debounce kind with no SystemStart booted, want registration to refuse it")
	}
	if probs := systemStartRuleProblems(k.tasks.exec, k.tasks.defs, nil, nil); len(probs) != 0 {
		t.Fatalf("the booted Debounce kind: rule problems = %v, want none", probs)
	}
	ghost := tasks.Task("gotham.ghost", tasks.TaskSpec[struct{}, struct{}]{
		Title: "Haunt the belfry", Effects: tasks.ReadOnly(), Resume: tasks.ResumeFromZero,
		Perms:    tasks.Permissions{Start: rbac.Need("gotham:patrol"), SystemStart: vaultReason, Manage: rbac.Need("gotham:patrol")},
		Debounce: &tasks.Debounce{},
		Run:      func(*tasks.RC, struct{}) (struct{}, error) { return struct{}{}, nil },
	})
	probs := systemStartRuleProblems(k.tasks.exec, append(slices.Clone(k.tasks.defs), ghost), nil, nil)
	if !slices.ContainsFunc(probs, func(p module.Problem) bool {
		return strings.Contains(p.Error(), "debounce task kind gotham.ghost") && strings.Contains(p.Error(), "debounce origin")
	}) {
		t.Fatalf("a Debounce kind the executor does not know: rule problems = %v, want the debounce ask to name it", probs)
	}
}
