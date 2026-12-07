// file: core/internal/executor/enqueues_core_test.go
// version: 0.1.1
// guid: 7d3a9e02-5b68-4c41-a0f7-2e1b8c6d4f93
// last-edited: 2026-12-07

package executor

import (
	"strings"
	"testing"

	"github.com/falkcorp/mediacore/backup"
	"github.com/falkcorp/mediacore/integrations/ai"
	"github.com/falkcorp/mediacore/tasks"
)

// TestEnqueues_CoreSystemKindsReachNoSiblingFlaggedKind runs the real core
// definitions through the real start rule. core.ai.batch-poll and
// core.backup.create are both SystemStart-flagged kinds of module core, so
// before Common.Enqueues a system-started run of either could rc.Enqueue the
// other with core's system authority. Each declares no Enqueues, so neither
// can, and the refusal comes from the declaration: the same parent given the
// target in its Enqueues is admitted by every other check.
func TestEnqueues_CoreSystemKindsReachNoSiblingFlaggedKind(t *testing.T) {
	h := newHarness(t, []tasks.Definition{ai.BatchPollTask(pollStub{}), backup.CreateTask(&backup.Svc{})}, func(o *Options) {
		o.Catalog = catalogWith(t)
		o.Manifests = []Manifest{{Module: "core", Enabled: true}}
	})
	poll, create := h.e.defs[ai.BatchPollKind], h.e.defs[backup.KindCreate]
	if poll == nil || create == nil {
		t.Fatalf("core.ai.batch-poll or core.backup.create is not registered: %v %v", poll, create)
	}
	system := tasks.Actor{AuthMethod: systemMethod, System: "core"}
	for _, c := range []struct {
		name           string
		parent, target *def
	}{
		{"batch-poll to backup.create", poll, create},
		{"backup.create to batch-poll", create, poll},
	} {
		t.Run(c.name, func(t *testing.T) {
			for _, origin := range []string{recordedSchedule, recordedOutbox, recordedChild + "r0"} {
				s := starter{parent: c.parent, parentOrigin: origin, parentRun: "r1"}
				err := h.e.permitStart(c.target, system, s)
				if !isErr(err, tasks.ErrNotPermitted) || !strings.Contains(err.Error(), "Enqueues") {
					t.Errorf("origin %q: %v, want tasks.ErrNotPermitted naming Enqueues", origin, err)
				}
			}
			// The same start with the target declared passes every other check, so
			// the refusal above is the declaration's and nothing else's.
			declared := *c.parent
			declared.c.Enqueues = []tasks.Kind{c.target.kind}
			s := starter{parent: &declared, parentOrigin: recordedSchedule, parentRun: "r1"}
			if err := h.e.permitStart(c.target, system, s); err != nil {
				t.Errorf("with %s declared in Enqueues: %v, want permitted", c.target.kind, err)
			}
		})
	}
}
