// file: core/internal/executor/batchpoll_start_test.go
// version: 0.1.1
// guid: b4e07c9a-52d1-4f38-8a6e-1d93c70f25b8
// last-edited: 2026-12-07

package executor

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/falkcorp/mediacore/integrations/ai"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

type pollStub struct{}

func (pollStub) PollBatches(*tasks.RC, ai.BatchPollParams) (ai.BatchPollResult, error) {
	return ai.BatchPollResult{}, nil
}

// TestBatchPollKind_StartRuleOverTheRealDefinition boots the executor over the
// real core.ai.batch-poll definition. HEAD's scheduled batch_poller becomes its
// schedule, so the schedule origin must admit the run although core's system
// actor cannot hold the operator requirement (core:system.manage is
// AuthRequired); a person still needs every scope of the requirement, and
// core:integrations.manage alone, which the kind used to ask for, starts nothing.
func TestBatchPollKind_StartRuleOverTheRealDefinition(t *testing.T) {
	h := newHarness(t, []tasks.Definition{ai.BatchPollTask(pollStub{})}, func(o *Options) {
		withPrincipal(o)
		o.Catalog = catalogWith(t)
	})
	kind := ai.BatchPollKind

	st, err := ScheduleStager(h.x)
	if err != nil {
		t.Fatal(err)
	}
	err = h.e.write(context.Background(), func(ctx context.Context, b *storage.Batch) error {
		_, err := st.StartIn(ctx, b, kind, tasks.StartRequest{Mode: tasks.ModeRequestLive, Trigger: tasks.TriggerSchedule})
		return err
	})
	if err != nil {
		t.Errorf("the schedule origin: %v, want started", err)
	}

	all := rbac.OperatorRequirement().Permissions()
	start := func(perms ...rbac.Permission) error {
		_, err := h.x.Start(asUser("bruce", perms...), kind, tasks.StartRequest{Mode: tasks.ModeRequestLive})
		return err
	}
	if err := start(all...); err != nil {
		t.Errorf("a person holding the operator requirement: %v, want started", err)
	}
	if err := start("core:integrations.manage"); !errors.Is(err, tasks.ErrNotPermitted) {
		t.Errorf("core:integrations.manage alone: %v, want tasks.ErrNotPermitted", err)
	}
	for _, drop := range all {
		fewer := slices.DeleteFunc(slices.Clone(all), func(p rbac.Permission) bool { return p == drop })
		if err := start(fewer...); !errors.Is(err, tasks.ErrNotPermitted) {
			t.Errorf("the operator requirement without %s: %v, want tasks.ErrNotPermitted", drop, err)
		}
	}
}
