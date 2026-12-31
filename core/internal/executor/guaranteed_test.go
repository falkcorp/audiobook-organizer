// file: core/internal/executor/guaranteed_test.go
// guid: e830a413-f698-41f6-8c05-41c38b144384

package executor

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/falkcorp/mediacore/tasks"
)

const (
	backupKind   = "core.gotham.backup"
	patrolKind   = "gotham.patrol"
	saveKind     = "gotham.save"
	stubbornKind = "gotham.stubborn"
)

// sleepBody is a guaranteed run that takes d.
func sleepBody(d time.Duration) func(*tasks.RC, noParams) (string, error) {
	return func(rc *tasks.RC, _ noParams) (string, error) {
		select {
		case <-time.After(d):
			return "archived", nil
		case <-rc.Context().Done():
			return "", context.Cause(rc.Context())
		}
	}
}

// patrolBody works n items of one second, two at a time, asking the gate before
// each through ForEach's own loop.
func patrolBody(n int, done *atomic.Int64) func(*tasks.RC, noParams) (string, error) {
	return func(rc *tasks.RC, _ noParams) (string, error) {
		_, err := tasks.RunItems(rc, tasks.Fixed(2, "two streets at a time"), count(n), func(*tasks.ItemRC, int) error {
			time.Sleep(time.Second)
			done.Add(1)
			return nil
		}, tasks.ItemsOptions[int]{OnError: tasks.Collect})
		return "patrolled", err
	}
}

// own gives a kind its own write set, so only the gate can hold it.
func own(name string) func(*tasks.Common) {
	return func(c *tasks.Common) { c.Effects = tasks.Writes(tasks.Res("gotham", name)) }
}

func guaranteed(c *tasks.Common) {
	c.Guaranteed, c.Priority, c.Timeout = true, tasks.PrioritySystem, 2*time.Hour
}

// auto starts kind as a script would, with an API key.
func (h *harness) auto(kind string) tasks.RunID {
	h.t.Helper()
	key := context.WithValue(context.Background(), callerKey{}, callerID{tasks.Actor{UserID: "oracle", AuthMethod: "token"}, holdsAll{}})
	ref, err := h.x.Start(key, tasks.Kind(kind), tasks.StartRequest{Mode: tasks.ModeRequestLive})
	if err != nil {
		h.t.Fatalf("start %s: %v", kind, err)
	}
	return ref.ID
}

// While a guaranteed run runs, a running run parks between items, a queued one
// stays queued and says why, and what a person starts goes through. Afterwards both go
// on. The backup takes longer than the parked run's Timeout and ProgressTimeout:
// neither ends it.
func TestGuaranteed_HoldsEverythingElse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var done atomic.Int64
		h := newHarness(t, []tasks.Definition{
			taskDef(backupKind, sleepBody(45*time.Minute), guaranteed),
			taskDef(patrolKind, patrolBody(20, &done), own("streets"), withTimeout(5*time.Minute), func(c *tasks.Common) { c.ProgressTimeout = time.Minute }),
			taskDef(saveKind, okBody, own("notes")),
			taskDef(ordinaryKind, okBody),
		}, synctestConfig)
		patrol := h.auto(patrolKind)
		h.waitState(patrol, tasks.StateRunning)
		time.Sleep(3500 * time.Millisecond)
		backup := h.start(backupKind, tasks.StartRequest{})
		h.waitState(backup, tasks.StateRunning)
		held := h.auto(ordinaryKind)
		save := h.start(saveKind, tasks.StartRequest{})
		if r := h.waitState(save, tasks.StateSucceeded, tasks.StateFailed); r.State != tasks.StateSucceeded {
			t.Fatalf("the save ended %s", r.State)
		}
		time.Sleep(10 * time.Second)
		parkedAt := done.Load()
		if parkedAt == 0 || parkedAt >= 20 {
			t.Fatalf("%d items done when the run parked", parkedAt)
		}
		time.Sleep(30 * time.Minute)
		if got := done.Load(); got != parkedAt {
			t.Fatalf("%d items ran while the backup ran", got-parkedAt)
		}
		if v := h.viewOf(held); v.Deferred != deferGuarded || v.BlockedBy != backup {
			t.Errorf("held view = %+v, want deferred by the backup", v)
		}
		if v := h.viewOf(patrol); v.State != tasks.StateRunning || v.Current != `Paused while "`+h.x.(*executor).defs[backupKind].c.Title+`" runs` {
			t.Errorf("parked view = %s %q", v.State, v.Current)
		}
		for _, id := range []tasks.RunID{backup, held, patrol} {
			time.Sleep(15 * time.Minute)
			if r := h.waitState(id, tasks.StateSucceeded, tasks.StateFailed, tasks.StateTimedOut, tasks.StateCanceled); r.State != tasks.StateSucceeded {
				t.Fatalf("%s ended %s (%s)", r.Kind, r.State, r.Reason)
			}
		}
		if done.Load() != 20 {
			t.Fatalf("%d of 20 items done", done.Load())
		}
	})
}

// The pause only stops the clock: a run still ends at its Timeout of working time.
func TestGuaranteed_TimeoutCountsWorkingTimeOnly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var done atomic.Int64
		h := newHarness(t, []tasks.Definition{
			taskDef(backupKind, sleepBody(10*time.Minute), guaranteed),
			taskDef(patrolKind, patrolBody(600, &done), withTimeout(2*time.Minute)),
		}, synctestConfig)
		patrol := h.auto(patrolKind)
		h.waitState(patrol, tasks.StateRunning)
		began := time.Now()
		time.Sleep(time.Minute)
		h.start(backupKind, tasks.StartRequest{})
		time.Sleep(13 * time.Minute)
		if r := h.waitState(patrol, tasks.StateTimedOut, tasks.StateSucceeded, tasks.StateFailed); r.State != tasks.StateTimedOut {
			t.Fatalf("ended %s, want timed_out", r.State)
		}
		if ran := h.get(patrol).Finished.Sub(began); ran < 11*time.Minute || ran > 13*time.Minute {
			t.Errorf("ended after %s, want about 12m (2m of work, 10m parked)", ran)
		}
	})
}

// A run that never asks the gate keeps running beside the backup, which does not
// wait for it, and is the one watchGuard names.
func TestGuaranteed_DoesNotWaitForARunThatCannotPark(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var done atomic.Int64
		h := newHarness(t, []tasks.Definition{
			taskDef(backupKind, sleepBody(20*time.Minute), guaranteed),
			taskDef(stubbornKind, sleepBody(time.Hour), own("vault")),
			taskDef(patrolKind, patrolBody(20, &done), own("streets")),
		}, synctestConfig)
		h.waitState(h.auto(stubbornKind), tasks.StateRunning)
		h.waitState(h.auto(patrolKind), tasks.StateRunning)
		backup := h.start(backupKind, tasks.StartRequest{})
		h.waitState(backup, tasks.StateRunning)
		time.Sleep(5 * time.Second)
		if got := h.x.(*executor).notParked(); !slices.Equal(got, []string{stubbornKind}) {
			t.Errorf("not parked = %v, want %s alone", got, stubbornKind)
		}
		time.Sleep(20 * time.Minute)
		h.waitState(backup, tasks.StateSucceeded)
	})
}

// A canceled parked run ends at once, and a failed backup lets everything go on.
func TestGuaranteed_CancelWhileParkedAndFailedGuard(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var done atomic.Int64
		fail := func(rc *tasks.RC, _ noParams) (string, error) {
			time.Sleep(time.Minute)
			return "", errors.New("disk full")
		}
		h := newHarness(t, []tasks.Definition{
			taskDef(backupKind, fail, guaranteed),
			taskDef(patrolKind, patrolBody(20, &done), own("streets")),
			taskDef(ordinaryKind, okBody),
		}, synctestConfig)
		patrol := h.auto(patrolKind)
		h.waitState(patrol, tasks.StateRunning)
		backup := h.start(backupKind, tasks.StartRequest{})
		h.waitState(backup, tasks.StateRunning)
		held := h.auto(ordinaryKind)
		time.Sleep(5 * time.Second)
		if err := h.x.CancelAs(context.Background(), patrol, tasks.Actor{System: "gotham"}); err != nil {
			t.Fatal(err)
		}
		h.waitState(patrol, tasks.StateCanceled)
		if s := h.get(backup).State; s != tasks.StateRunning {
			t.Fatalf("backup is %s", s)
		}
		time.Sleep(2 * time.Minute)
		h.waitState(backup, tasks.StateFailed)
		h.waitState(held, tasks.StateSucceeded)
	})
}

// A crash while a run is parked leaves the pause line in its row. The attempt
// that goes on after the restart drops it, also when its body names no line.
func TestGuaranteed_CrashWhileParkedDropsThePauseLine(t *testing.T) {
	var done atomic.Int64
	walk := func(rc *tasks.RC, _ noParams) (string, error) {
		for range 400 {
			if err := tasks.AwaitUnpaused(rc.Context()); err != nil {
				return "", err
			}
			time.Sleep(10 * time.Millisecond)
			rc.Progress().Set(done.Add(1), tasks.Known(400))
		}
		return "patrolled", nil
	}
	defs := []tasks.Definition{
		taskDef(backupKind, sleepBody(time.Hour), guaranteed),
		taskDef(patrolKind, walk, own("streets")),
	}
	h := newHarness(t, defs, nil)
	patrol := h.auto(patrolKind)
	h.waitState(patrol, tasks.StateRunning)
	backup := h.start(backupKind, tasks.StartRequest{})
	h.waitState(backup, tasks.StateRunning)
	eventually(t, "the pause line", func() bool { return isPauseLine(h.get(patrol).Current) })

	h = h.crashBoot(defs, nil)
	if err := h.x.CancelAs(context.Background(), backup, tasks.Actor{System: "gotham"}); err != nil {
		t.Fatal(err)
	}
	h.waitState(backup, tasks.StateCanceled)
	h.waitState(patrol, tasks.StateRunning)
	eventually(t, "a run without the pause line", func() bool { r := h.get(patrol); return r.State == tasks.StateRunning && r.Current == "" })
	if r := h.waitState(patrol, tasks.StateSucceeded, tasks.StateFailed); r.State != tasks.StateSucceeded || r.Current != "" {
		t.Fatalf("ended %s with %q", r.State, r.Current)
	}
}

// Who started a run decides whether the guard holds it.
func TestByHand(t *testing.T) {
	for _, tc := range []struct {
		actor tasks.Actor
		want  bool
	}{
		{tasks.Actor{UserID: "bruce", AuthMethod: "session"}, true},
		{tasks.Actor{UserID: "bruce", AuthMethod: "auth_disabled"}, true},
		{tasks.Actor{UserID: "bruce", AuthMethod: "token"}, false},
		{tasks.Actor{System: "gotham", AuthMethod: "system"}, false},
		{tasks.Actor{System: "gotham"}, false},
		{tasks.Actor{}, false},
	} {
		if got := byHand(tc.actor); got != tc.want {
			t.Errorf("byHand(%+v) = %t, want %t", tc.actor, got, tc.want)
		}
	}
}

// Only core may hold everything else.
func TestGuaranteed_RefusedOnAModuleKind(t *testing.T) {
	_, err := newDef(taskDef(patrolKind, okBody, func(c *tasks.Common) { c.Guaranteed = true }))
	if err == nil {
		t.Fatal("a module kind registered as Guaranteed")
	}
}
