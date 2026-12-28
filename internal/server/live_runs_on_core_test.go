// file: internal/server/live_runs_on_core_test.go
// guid: b4f556e6-c4d2-49ac-8f96-d36f6b678d9c

package server

import (
	"errors"
	"fmt"
	"testing"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart"
)

// TestLiveRunIDs: every state a run can still write from counts, a finished run
// does not, and runs past the first page are read too.
func TestLiveRunIDs(t *testing.T) {
	runs := &memRuns{}
	want := map[string]bool{}
	add := func(id string, st tasks.RunState, live bool) {
		runs.recs = append(runs.recs, tasks.RunRecord{ID: tasks.RunID(id), Kind: "books.library.scan", State: st})
		if live {
			want[id] = true
		}
	}
	for i := range 1001 {
		add(fmt.Sprintf("queued-%04d", i), tasks.StateQueued, true)
	}
	for _, st := range []tasks.RunState{
		tasks.StateWaitingDeps, tasks.StateRunning, tasks.StateStopping,
		tasks.StateInterrupted, tasks.StateInterruptedQuiesced, tasks.StateAwaitingDecision,
	} {
		add("live-"+string(st), st, true)
	}
	for _, st := range []tasks.RunState{tasks.StateSucceeded, tasks.StateFailed, tasks.StateCanceled} {
		add("over-"+string(st), st, false)
	}

	got, err := (&Server{taskRows: func() TaskRows { return runs }}).liveRunIDs()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("got %d live runs, want %d", len(got), len(want))
	}
	for id := range want {
		if _, ok := got[id]; !ok {
			t.Errorf("live run %s missing", id)
		}
	}
}

// TestLiveRunIDs_NoRunStore: without core's run store the answer is an error,
// never "nothing is running".
func TestLiveRunIDs_NoRunStore(t *testing.T) {
	for name, s := range map[string]*Server{
		"not wired": {},
		"nil store": {taskRows: func() TaskRows { return nil }},
	} {
		if ids, err := s.liveRunIDs(); !errors.Is(err, taskstart.ErrNoClient) {
			t.Errorf("%s: got %v, %v; want ErrNoClient", name, ids, err)
		}
	}
}
