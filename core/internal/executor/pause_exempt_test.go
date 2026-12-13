// file: core/internal/executor/pause_exempt_test.go
// guid: 732965e2-ad87-4adf-94ea-319e95b5505a

package executor

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/falkcorp/mediacore/tasks"
)

// The pause exemption of F7-09 ruling R24 (05-tasks §5T.3.2 "What the
// operator pause holds"): the kinds in Options.RunWhilePaused (the kernel
// passes its derived-index builds and core.index.rebuild) are claimed and run
// their items while the executor is paused; every other kind is still held
// until Unpause.

const (
	derivedBuildKind = "gotham.derived.casefiles.build"
	indexRebuildKind = "core.index.rebuild"
	ordinaryKind     = "gotham.forgery"
)

// itemsBody runs three items through RunItems, so each passes the pause gate
// (tasks.RC.AwaitUnpaused) before its clock starts.
func itemsBody(rc *tasks.RC, _ noParams) (string, error) {
	res, err := tasks.RunItems(rc, tasks.Sequential("one file at a time"), count(3), func(*tasks.ItemRC, int) error { return nil },
		tasks.ItemsOptions[int]{OnError: tasks.Collect})
	if err != nil {
		return "", err
	}
	if res.Done != 3 {
		return "", context.Canceled
	}
	return "rebuilt", nil
}

func pauseExemptHarness(t *testing.T) *harness {
	t.Helper()
	return newHarness(t, []tasks.Definition{
		taskDef(derivedBuildKind, itemsBody),
		taskDef(indexRebuildKind, itemsBody),
		taskDef(ordinaryKind, okBody),
	}, func(o *Options) {
		synctestConfig(o)
		o.RunWhilePaused = []tasks.Kind{derivedBuildKind, indexRebuildKind}
	})
}

// TestPausedExecutor_RunsDerivedBuildAndRebuild_HoldsOrdinaryKind: on a
// paused executor a derived build and the full-text rebuild run to success,
// items and all, while an ordinary kind stays queued with the paused
// deferral until Unpause, and then runs.
func TestPausedExecutor_RunsDerivedBuildAndRebuild_HoldsOrdinaryKind(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := pauseExemptHarness(t)
		if err := h.x.Pause(context.Background(), "commissioner's briefing"); err != nil {
			t.Fatal(err)
		}
		build := h.start(derivedBuildKind, tasks.StartRequest{})
		rebuild := h.start(indexRebuildKind, tasks.StartRequest{})
		held := h.start(ordinaryKind, tasks.StartRequest{})
		for _, id := range []tasks.RunID{build, rebuild} {
			if r := h.waitState(id, tasks.StateSucceeded, tasks.StateFailed); r.State != tasks.StateSucceeded {
				t.Fatalf("%s ended %s while paused, want succeeded", r.Kind, r.State)
			}
		}
		h.stays(held, tasks.StateQueued, 3*time.Second)
		if v := h.viewOf(held); v.Deferred != deferPaused {
			t.Errorf("ordinary kind's view = %+v, want the paused deferral", v)
		}
		if err := h.x.Unpause(context.Background()); err != nil {
			t.Fatal(err)
		}
		if r := h.waitState(held, tasks.StateSucceeded, tasks.StateFailed); r.State != tasks.StateSucceeded {
			t.Fatalf("ordinary kind ended %s after Unpause, want succeeded", r.State)
		}
	})
}

// TestNew_RunWhilePausedRefusesAnUnregisteredKind: an exemption that names
// no definition is a wiring mistake and fails New.
func TestNew_RunWhilePausedRefusesAnUnregisteredKind(t *testing.T) {
	_, err := pauseExempt([]tasks.Kind{"gotham.derived.missing.build"}, map[tasks.Kind]*def{})
	if err == nil || !strings.Contains(err.Error(), "gotham.derived.missing.build") {
		t.Fatalf("pauseExempt = %v, want a refusal naming the kind", err)
	}
}
