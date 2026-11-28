// file: core/internal/scheduler/window_e2e_test.go
// version: 1.0.0
// guid: 8b2d4e61-77c3-4f0a-9e15-c6a0d3b9f472
// last-edited: 2026-11-11

package scheduler

import (
	"context"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/falkcorp/mediacore/tasks"
)

// TestWindow_RunsMembersUnderTheExecutor: end to end inside a synctest
// bubble (the executor's dispatch tick is bubble time, so the waits below
// are fake): the window fires, the executor runs the window kind's body
// (WindowDefinition over RunWindow, through a real *tasks.RC), and each
// member runs to completion in order as a child of the window run.
func TestWindow_RunsMembersUnderTheExecutor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := true
		f, parent := liveWindowFixture(t, &gate)
		f.setNow(day(2, 1, 1))
		if err := f.x.Run(context.Background()); err != nil {
			t.Fatalf("executor Run: %v", err)
		}
		var win tasks.RunRecord
		for range 200 {
			time.Sleep(100 * time.Millisecond) // bubble time: one dispatch tick
			synctest.Wait()
			r, err := f.st.Runs.Get(context.Background(), parent)
			if err != nil {
				t.Fatal(err)
			}
			if win = r; r.State.Terminal() {
				break
			}
		}
		if win.State != tasks.StateSucceeded {
			t.Fatalf("window run %s (%q), want succeeded", win.State, win.Error)
		}
		for _, k := range []tasks.Kind{bravo, charlie, alpha, delta} {
			rs := runsOf(t, f.st, k)
			if len(rs) != 1 || rs[0].State != tasks.StateSucceeded || rs[0].Parent != parent || rs[0].Trigger != tasks.TriggerWindow {
				t.Fatalf("%s runs %+v, want one succeeded child of the window run", k, rs)
			}
		}
		// The observer sees each start as it commits; the body awaits each
		// member before starting the next, so this is the run order.
		var starts []string
		for _, e := range f.rec.take() {
			if strings.Contains(e, " enqueue ") {
				starts = append(starts, e[strings.Index(e, " enqueue ")+1:])
			}
		}
		want := []string{"enqueue gotham.bravo window", "enqueue gotham.charlie window", "enqueue gotham.alpha window", "enqueue gotham.delta window"}
		if !slices.Equal(starts, want) {
			t.Fatalf("starts %q, want %q", starts, want)
		}
		if rs := runsOf(t, f.st, echo); len(rs) != 0 {
			t.Fatalf("a disabled member ran: %+v", rs)
		}
		if err := f.x.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
	})
}

// waitWindowRun waits, in bubble time, for the run to end and returns its record.
func waitWindowRun(t *testing.T, f *fixture, id tasks.RunID) tasks.RunRecord {
	t.Helper()
	var win tasks.RunRecord
	for range 200 {
		time.Sleep(100 * time.Millisecond) // bubble time: one dispatch tick
		synctest.Wait()
		r, err := f.st.Runs.Get(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if win = r; r.State.Terminal() {
			return win
		}
	}
	t.Fatalf("window run %s still %s", id, win.State)
	return win
}

// TestWindow_MemberOriginFollowsTheWindowRun_RealScheduler: the origin a window's
// members record, through the real RunWindow body, the executor's run context and
// a real *tasks.RC (not a simulated body). A window the schedule opens starts its
// members with the schedule origin; a window a person starts starts them with the
// window-member origin of that run, which is no system origin and so never lets a
// member's Perms.SystemStart apply.
func TestWindow_MemberOriginFollowsTheWindowRun_RealScheduler(t *testing.T) {
	members := []tasks.Kind{bravo, charlie, alpha, delta}
	t.Run("scheduled window", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			gate := true
			f, parent := liveWindowFixture(t, &gate)
			f.setNow(day(2, 1, 1))
			if err := f.x.Run(context.Background()); err != nil {
				t.Fatalf("executor Run: %v", err)
			}
			if win := waitWindowRun(t, f, parent); win.State != tasks.StateSucceeded || win.Origin != "schedule" {
				t.Fatalf("window run %s origin %q (%q), want succeeded from the schedule", win.State, win.Origin, win.Error)
			}
			for _, k := range members {
				rs := runsOf(t, f.st, k)
				if len(rs) != 1 || rs[0].Origin != "schedule" {
					t.Errorf("%s runs %+v, want one with origin %q", k, rs, "schedule")
				}
			}
			if err := f.x.Shutdown(context.Background()); err != nil {
				t.Fatal(err)
			}
		})
	})
	t.Run("person-started window", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			gate := true
			f, _ := liveWindowFixtureOpening(t, &gate, false)
			f.setNow(day(2, 1, 1))
			if err := f.x.Run(context.Background()); err != nil {
				t.Fatalf("executor Run: %v", err)
			}
			ref, err := f.x.Start(operatorCtx(), tasks.WindowNightly, tasks.StartRequest{Mode: tasks.ModeRequestLive, Trigger: tasks.TriggerManual})
			if err != nil {
				t.Fatalf("a person's start of the window: %v", err)
			}
			if win := waitWindowRun(t, f, ref.ID); win.State != tasks.StateSucceeded || win.Origin != "" {
				t.Fatalf("window run %s origin %q (%q), want succeeded with no origin", win.State, win.Origin, win.Error)
			}
			for _, k := range members {
				rs := runsOf(t, f.st, k)
				if len(rs) != 1 || rs[0].Origin != "window-member:"+string(ref.ID) {
					t.Errorf("%s runs %+v, want one with origin window-member:%s, never \"schedule\"", k, rs, ref.ID)
				}
			}
			if err := f.x.Shutdown(context.Background()); err != nil {
				t.Fatal(err)
			}
		})
	})
}
