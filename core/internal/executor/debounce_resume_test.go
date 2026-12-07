// file: core/internal/executor/debounce_resume_test.go
// version: 0.1.0
// guid: e3b0e042-538f-4c9e-b02b-2e3f961ae727
// last-edited: 2026-11-28

package executor

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// seedWaiting stores a waiting_deps run as the cutover imports one: HEAD's
// deps wait carries no reason, and its params are copied verbatim.
func (h *harness) seedWaiting(kind, reason, params string) tasks.RunID {
	h.t.Helper()
	return h.seedRun(kind, tasks.StateWaitingDeps, reason, params)
}

// seedRun stores an unfinished run in state, as an import or a crash leaves it.
func (h *harness) seedRun(kind string, state tasks.RunState, reason, params string) tasks.RunID {
	h.t.Helper()
	id, err := h.stores.Runs.NewID(context.Background())
	if err != nil {
		h.t.Fatal(err)
	}
	err = h.e.write(context.Background(), func(ctx context.Context, b *storage.Batch) error {
		return h.stores.Runs.Insert(ctx, b, tasks.RunRecord{
			ID: id, Kind: tasks.Kind(kind), Mode: tasks.ModeLive, State: state, Reason: reason,
			Actor: tasks.Actor{AuthMethod: systemMethod, System: "gotham"}, Trigger: tasks.TriggerManual,
			Params: []byte(params), Created: time.Now().Add(-time.Hour), Priority: tasks.PriorityNormal,
		})
	})
	if err != nil {
		h.t.Fatal(err)
	}
	return id
}

// TestDebounceResume_AnImportedWaitIsHeldNotReleased (design cells 15 and 25): a
// waiting_deps run of a Requires kind that the cutover imported is not released
// ungated at boot (the dispatcher releases waiting runs on NotWhile alone). One whose
// params name subjects ends interrupted_dropped, "moved to the debounce hold", and its
// subjects are held and then judged and flushed like an arrival; one whose params name
// none ends with the reason saying so; neither is dispatched. A wait this executor made
// itself (reason not_while) is left to the dispatcher as before. Mutants: the resume
// leaves the imported wait alone (today's behaviour); the reason is not looked at.
func TestDebounceResume_AnImportedWaitIsHeldNotReleased(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		req := newFakeReq()
		req.set("glove", tasks.SubjectReady)
		req.set("scarf", tasks.SubjectWaiting)
		defs := []tasks.Definition{debounceKind("gotham.clues", time.Second, 5*time.Second, requiring(req, 0))}
		h := newHarness(t, defs, withFlushStart)
		if err := h.x.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
		withSubjects := h.seedWaiting("gotham.clues", "", `{"subjects":[{"module":"gotham","kind":"clues","id":"glove"},{"module":"gotham","kind":"clues","id":"scarf"}]}`)
		empty := h.seedWaiting("gotham.clues", "", `{}`)
		singular := h.seedWaiting("gotham.clues", "", `{"subject":{"module":"gotham","kind":"clues","id":"cufflink"}}`)
		native := h.seedWaiting("gotham.clues", reasonNotWhile, `{"subjects":[{"module":"gotham","kind":"clues","id":"batarang"}]}`)
		req.set("batarang", tasks.SubjectReady)

		h2 := h.reboot(defs, withFlushStart)
		time.Sleep(4 * time.Second)
		synctest.Wait()

		for id, want := range map[tasks.RunID]string{withSubjects: reasonMovedToHold, empty: reasonNoSubject, singular: reasonNoSubject} {
			if got := h2.get(id); got.State != tasks.StateInterruptedDropped || got.Reason != want {
				t.Errorf("imported wait %s: state %s reason %q, want interrupted_dropped %q", id, got.State, got.Reason, want)
			}
		}
		if got := h2.get(native); got.State != tasks.StateSucceeded {
			t.Errorf("a wait this executor made (reason %q) is %s %q, want released by the dispatcher and run", reasonNotWhile, got.State, got.Reason)
		}
		recs, subjects := h2.flushedRuns("gotham.clues")
		var flushed [][]string
		for i, r := range recs {
			if r.Trigger == tasks.TriggerDebounce {
				flushed = append(flushed, subjectIDs(subjects[i]))
			}
		}
		if !slices.EqualFunc(flushed, [][]string{{"glove"}}, slices.Equal[[]string]) {
			t.Fatalf("flushed runs %v, want one for the ready subject of the imported wait", flushed)
		}
		rows := h2.heldRowsOf("gotham.clues")
		if len(rows) != 1 || rows[0].Bucket != subjectBucket(clue("scarf")) {
			t.Fatalf("rows = %+v, want the waiting subject alone", rows)
		}
		if first := rows[0].First; time.Since(first) < 50*time.Minute {
			t.Errorf("the held row's First is %v, want the imported run's creation (an hour ago): the subject already waited", first)
		}
		// Not dispatched: of the imported runs only the flush's run and the native
		// wait ever ran.
		for _, id := range []tasks.RunID{withSubjects, empty, singular} {
			if got := h2.get(id); got.Attempt != 0 {
				t.Errorf("imported wait %s was started", id)
			}
		}
	})
}

// TestDebounceResume_OnlyAnImportedWaitIsMovedToTheHold (design cell 21, this unit's
// half): a restored or crashed run of a Requires kind in any other unfinished state
// (queued, running) keeps what the resume policy already does with it, and no hold row
// is written from its stored params (ruling D3: no re-hold; what happens to a restored
// non-terminal check-book run is the restore sweep's, which is not in this tree).
// Mutant: the queued or running run is moved to the hold like an imported wait.
func TestDebounceResume_OnlyAnImportedWaitIsMovedToTheHold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		req := newFakeReq()
		req.set("glove", tasks.SubjectWaiting)
		defs := []tasks.Definition{debounceKind("gotham.clues", time.Second, 5*time.Second, requiring(req, 0), func(c *tasks.Common) {
			c.Resume = tasks.ResumeDrop
		})}
		h := newHarness(t, defs, withFlushStart)
		if err := h.x.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
		params := `{"subjects":[{"module":"gotham","kind":"clues","id":"glove"}]}`
		queued := h.seedRun("gotham.clues", tasks.StateQueued, "", params)
		running := h.seedRun("gotham.clues", tasks.StateRunning, "", params)
		h2 := h.reboot(defs, withFlushStart)
		time.Sleep(4 * time.Second)
		synctest.Wait()
		if rows := h2.heldRowsOf("gotham.clues"); len(rows) != 0 {
			t.Fatalf("%d hold rows written from the stored params of a queued or running run: %+v", len(rows), rows)
		}
		if got := h2.get(running); got.State != tasks.StateInterruptedDropped || got.Reason != "resume_drop" {
			t.Errorf("the running run: %s %q, want the kind's own ResumeDrop", got.State, got.Reason)
		}
		if got := h2.get(queued); got.Reason == reasonMovedToHold || got.Reason == reasonNoSubject {
			t.Errorf("the queued run ended %q: only an imported deps wait is moved to the hold", got.Reason)
		}
	})
}
