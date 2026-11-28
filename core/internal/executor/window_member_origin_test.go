// file: core/internal/executor/window_member_origin_test.go
// version: 0.1.0
// guid: 7d21c6e8-4b93-4a50-9e07-1f58a3c0d6b2
// last-edited: 2026-11-28

package executor

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// memberStart is one member start the window body made.
type memberStart struct {
	kind tasks.Kind
	ref  tasks.RunRef
	err  error
}

// memberWindow is a nightly window whose body starts its members the way the
// scheduler's runWindow does: through the schedule handle, from inside the window
// run, with the window run as the parent. It records each start's result.
type memberWindow struct {
	h       *harness
	mu      sync.Mutex
	started []memberStart
}

func newMemberWindow(t *testing.T) *memberWindow {
	t.Helper()
	w := &memberWindow{}
	members := []tasks.Kind{"gotham.member", "gotham.flagged"}
	start := func(rc *tasks.RC, members []tasks.Kind) {
		st := kitStager(t, w.h.x)
		for _, k := range members {
			var ref tasks.RunRef
			err := w.h.e.write(rc.Context(), func(ctx context.Context, b *storage.Batch) error {
				var err error
				ref, err = st.StartIn(ctx, b, k, tasks.StartRequest{Mode: tasks.ModeRequestLive, Trigger: tasks.TriggerWindow, Parent: rc.RunID()})
				return err
			})
			w.mu.Lock()
			w.started = append(w.started, memberStart{k, ref, err})
			w.mu.Unlock()
		}
	}
	body := func(rc *tasks.RC, _ noParams) (string, error) {
		start(rc, members)
		return "closed", nil
	}
	// plainParent is a run of a kind that is no window: when the schedule starts
	// it, it starts the flagged kind through the same handle the window body uses.
	plainParent := func(rc *tasks.RC, _ noParams) (string, error) {
		start(rc, []tasks.Kind{"gotham.flagged"})
		return "closed", nil
	}
	flagged := func(c *tasks.Common) {
		c.Perms.Start = rbac.AllOf("core:tasks.manage", "core:system.manage", "gotham:run")
		c.Perms.SystemStart = sysStartReason
		c.Schedule = tasks.ScheduleFromConfig("modules.gotham.test.schedules.fire").Live()
	}
	w.h = newHarness(t, []tasks.Definition{
		taskDef(nightly, body, readOnly(nightly), func(c *tasks.Common) {
			c.Perms = tasks.Permissions{Start: rbac.Need(manageKey)}
			c.Priority = tasks.PrioritySystem
		}),
		taskDef("gotham.plainparent", plainParent, func(c *tasks.Common) { c.Perms.Start = rbac.Need("gotham:run") }),
		taskDef("gotham.member", okBody, func(c *tasks.Common) { c.Perms.Start = rbac.Need("gotham:run") }),
		taskDef("gotham.flagged", okBody, flagged),
	}, func(o *Options) {
		withPrincipal(o)
		o.WindowMembers = func(string) []tasks.Kind { return members }
		o.Catalog = catalogWith(t, "gotham:run")
		o.Manifests = []Manifest{{Module: "gotham", Enabled: true}}
	})
	return w
}

func (w *memberWindow) result(kind tasks.Kind) memberStart {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, s := range w.started {
		if s.kind == kind {
			return s
		}
	}
	w.h.t.Fatalf("the window body never started %s", kind)
	return memberStart{}
}

// TestWindowMembers_OriginFollowsTheWindowRun: a window member takes the schedule
// origin only when the window run itself began from the schedule. Started by a
// person, the same body's member starts carry an origin of their own, which is
// not a system origin: a flagged member is refused for want of SystemStart, and a
// plain member's run is never a system parent, so what it enqueues is judged on
// Start like a person's run's children.
func TestWindowMembers_OriginFollowsTheWindowRun(t *testing.T) {
	t.Run("scheduled window: members carry the schedule origin", func(t *testing.T) {
		w := newMemberWindow(t)
		var win tasks.RunRef
		err := w.h.e.write(context.Background(), func(ctx context.Context, b *storage.Batch) error {
			var err error
			win, err = kitStager(t, w.h.x).StartIn(ctx, b, nightly, tasks.StartRequest{Mode: tasks.ModeRequestLive, Trigger: tasks.TriggerWindow})
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		w.h.waitState(win.ID, tasks.StateSucceeded)
		for _, k := range []tasks.Kind{"gotham.member", "gotham.flagged"} {
			s := w.result(k)
			if s.err != nil {
				t.Fatalf("%s from a scheduled window: %v, want started", k, s.err)
			}
			if got := w.h.get(s.ref.ID).Origin; got != recordedSchedule {
				t.Errorf("%s from a scheduled window records origin %q, want %q", k, got, recordedSchedule)
			}
		}
	})

	t.Run("person-started window: members carry no system origin", func(t *testing.T) {
		w := newMemberWindow(t)
		win, err := w.h.x.Start(asAll(), nightly, tasks.StartRequest{Mode: tasks.ModeRequestLive, Trigger: tasks.TriggerManual})
		if err != nil {
			t.Fatal(err)
		}
		w.h.waitState(win.ID, tasks.StateSucceeded)
		plain := w.result("gotham.member")
		if plain.err != nil {
			t.Fatalf("gotham.member from a person-started window: %v, want started", plain.err)
		}
		got := w.h.get(plain.ref.ID).Origin
		if !strings.HasPrefix(got, recordedWindowMember) || systemOrigin(got) {
			t.Errorf("a member of a person-started window records origin %q, want a %s* origin that is not a system origin", got, recordedWindowMember)
		}
		if got := w.result("gotham.flagged"); !isErr(got.err, ErrNotPermitted) {
			t.Errorf("a flagged member of a person-started window: %v, want ErrNotPermitted (SystemStart is for the schedule's own start)", got.err)
		}
	})

	t.Run("a scheduled run that is no window passes no schedule origin on", func(t *testing.T) {
		w := newMemberWindow(t)
		var parent tasks.RunRef
		err := w.h.e.write(context.Background(), func(ctx context.Context, b *storage.Batch) error {
			var err error
			parent, err = kitStager(t, w.h.x).StartIn(ctx, b, "gotham.plainparent", tasks.StartRequest{Mode: tasks.ModeRequestLive, Trigger: tasks.TriggerSchedule})
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		w.h.waitState(parent.ID, tasks.StateSucceeded)
		if got := w.h.get(parent.ID).Origin; got != recordedSchedule {
			t.Fatalf("the parent records origin %q, want %q (the cell needs a schedule-origin run that is no window)", got, recordedSchedule)
		}
		s := w.result("gotham.flagged")
		if !isErr(s.err, ErrNotPermitted) {
			t.Fatalf("a flagged kind started from inside a schedule-origin run that is no window: %v, want ErrNotPermitted", s.err)
		}
		if s.ref.ID != "" {
			t.Errorf("the refused start still returned run %q", s.ref.ID)
		}
	})
}
