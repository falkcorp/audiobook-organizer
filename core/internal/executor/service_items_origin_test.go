// file: core/internal/executor/service_items_origin_test.go
// version: 0.1.1
// guid: 3b8e51d7-9c40-4a62-b1f5-0d27e6a94c83
// last-edited: 2026-12-07

package executor

import (
	"errors"
	"testing"

	"github.com/falkcorp/mediacore/tasks"
)

// The AI batch poll stages its apply run from inside tasks.RunItems: PollBatches
// hands each job's pollOne the item's context (ic.Context()), and that is the
// context the stage's StartIn receives. The service origin is recognised only by
// the executor's own run key in that context, so a stage made from an item
// context is admitted only if the item context still carries the run. These
// cells drive that exact shape (the router's, batchpoll.go PollBatches) through
// the real executor.

// stageFromItems stages kind through st from inside a RunItems item, as the poll
// does, using the item's context.
func (r *serviceRig) stageFromItems(rc *tasks.RC, st tasks.Stager, kind tasks.Kind) (tasks.RunRef, error) {
	var (
		ref tasks.RunRef
		err error
	)
	_, ierr := tasks.RunItems(rc, tasks.Fixed(1, "poll"), []int{1},
		func(ic *tasks.ItemRC, _ int) error {
			ref, err = r.stageInto(ic.Context(), st, kind)
			return nil
		}, tasks.ItemsOptions[int]{OnError: tasks.Collect})
	if ierr != nil {
		return ref, errors.Join(err, ierr)
	}
	return ref, err
}

// TestServiceStage_AdmittedFromAnItemOfTheCorePoll: the stage made from a
// RunItems item of the core run is admitted through the ServiceStager handle and
// records the service and the core run, as one made from rc.Context() does.
func TestServiceStage_AdmittedFromAnItemOfTheCorePoll(t *testing.T) {
	r := newServiceRig(t)
	st := r.stager(t, aiService, declaresApply)
	res, poll := r.runHook(t, "core.poll", func(rc *tasks.RC) (tasks.RunRef, error) {
		return r.stageFromItems(rc, st, "gotham.ai.apply")
	})
	if res.err != nil {
		t.Fatalf("the service's stage from a RunItems item of a core run: %v, want started", res.err)
	}
	rec := r.get(res.ref.ID)
	want := recordedService + aiService + ":" + string(poll)
	if rec.Actor != gothamSystem || rec.Origin != want {
		t.Fatalf("staged run = actor %+v origin %q, want gotham's system actor and %q", rec.Actor, rec.Origin, want)
	}
}

// TestServiceStage_PlainExecutorFromAnItemCarriesNoOrigin: the same StartIn, from
// the same item context, on the plain executor instead of the ServiceStager
// carries no origin: the run's context alone grants nothing, so the flagged kind
// the owner's system actor cannot hold is refused on Start. The handle, not the
// context, is what names the origin.
func TestServiceStage_PlainExecutorFromAnItemCarriesNoOrigin(t *testing.T) {
	r := newServiceRig(t)
	res, _ := r.runHook(t, "core.poll", func(rc *tasks.RC) (tasks.RunRef, error) {
		return r.stageFromItems(rc, r.x, "gotham.ai.apply")
	})
	if !errors.Is(res.err, tasks.ErrNotPermitted) {
		t.Fatalf("the plain executor's StartIn from an item of a core run: %v, want tasks.ErrNotPermitted", res.err)
	}
}
