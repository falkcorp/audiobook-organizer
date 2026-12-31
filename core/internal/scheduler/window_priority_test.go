// file: core/internal/scheduler/window_priority_test.go
// guid: 112201ac-fb67-490e-912c-37d56a75c83d

package scheduler

import (
	"context"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/falkcorp/mediacore/tasks"
)

func nightKey(k tasks.Kind) string {
	return "modules.gotham.night.schedules." + string(k)[len("gotham."):]
}

func nightAt(order, priority int) tasks.ScheduleConfig {
	return tasks.ScheduleConfig{Enabled: true, Window: "nightly", Order: order, Priority: priority}
}

// The higher priority goes first, whatever the order, and a priority changed
// while the window runs counts for the jobs that have not started.
func TestRunWindow_PriorityIsReadAgainForEachJob(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := true
		f, _ := windowFixture(t, &gate)
		f.cfg.set(nightKey(delta), nightAt(3, 90))
		f.setNow(day(2, 1, 1))
		h := newWindowHooks()
		h.onAwait = func(k tasks.Kind) {
			if k == delta {
				f.cfg.set(nightKey(alpha), nightAt(2, 80))
				f.cfg.set(nightKey(bravo), nightAt(1, 10))
				f.cfg.set(nightKey(echo), nightAt(0, 1)) // switched on during the night
			}
		}
		if err := f.runWindowOnce(h, nil); err != nil {
			t.Fatal(err)
		}
		if want := []tasks.Kind{delta, alpha, charlie, bravo, echo}; !slices.Equal(h.awaited, want) {
			t.Fatalf("ran %v, want %v", h.awaited, want)
		}
	})
}

// Parallel is how many jobs run at once.
func TestRunWindow_RunsSeveralAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := true
		f, _ := windowFixture(t, &gate)
		f.cfg.setWindow("nightly", WindowConfig{Start: 1, End: 4, Enabled: true, Parallel: 2})
		f.setNow(day(2, 1, 1))
		var mu sync.Mutex
		live, most := 0, 0
		h := newWindowHooks()
		h.onAwait = func(tasks.Kind) {
			mu.Lock()
			live++
			most = max(most, live)
			mu.Unlock()
			time.Sleep(time.Second)
			mu.Lock()
			live--
			mu.Unlock()
		}
		if err := f.runWindowOnce(h, nil); err != nil {
			t.Fatal(err)
		}
		if len(h.awaited) != 4 || most != 2 {
			t.Fatalf("ran %v, at most %d at once; want 4 jobs, 2 at once", h.awaited, most)
		}
	})
}

// A run that waits for the window goes before every member.
func TestRunWindow_WaitingRunsGoFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := true
		f, _ := windowFixture(t, &gate)
		f.cfg.set(nightKey(bravo), nightAt(1, 100))
		f.setNow(day(2, 1, 1))
		ref, err := f.x.Start(operatorCtx(), echo, tasks.StartRequest{Mode: tasks.ModeRequestLive, Window: "nightly"})
		if err != nil {
			t.Fatal(err)
		}
		h := newWindowHooks()
		if err := f.runWindowOnce(h, nil); err != nil {
			t.Fatal(err)
		}
		if want := []tasks.Kind{echo, bravo, charlie, alpha, delta}; !slices.Equal(h.awaited, want) {
			t.Fatalf("ran %v, want %v", h.awaited, want)
		}
		if r, err := f.st.Runs.Get(context.Background(), ref.ID); err != nil || !r.WindowReleased {
			t.Fatalf("waiting run %+v, %v: not released", r, err)
		}
	})
}

// A job the window did not reach for some nights moves up, but by a bounded
// amount.
func TestNightPriority_RisesWithTheWait(t *testing.T) {
	gate := true
	f, _ := windowFixture(t, &gate)
	s := f.scheduler()
	m := func() member {
		for _, m := range s.members("nightly") {
			if m.e.kind == alpha {
				return m
			}
		}
		t.Fatal("alpha is no member")
		return member{}
	}()
	if got := s.nightPriority(context.Background(), m); got != 50 {
		t.Fatalf("never ran: %d, want 50", got)
	}
	f.setNow(day(2, 2, 0))
	if _, err := f.x.Start(operatorCtx(), alpha, tasks.StartRequest{Mode: tasks.ModeRequestLive}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ day, want int }{{3, 50}, {4, 55}, {6, 65}, {28, 75}} {
		f.setNow(day(tc.day, 2, 0))
		if got := s.nightPriority(context.Background(), m); got != tc.want {
			t.Errorf("on day %d: %d, want %d", tc.day, got, tc.want)
		}
	}
}
