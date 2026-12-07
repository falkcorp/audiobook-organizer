// file: core/internal/executor/window_member_origin_test.go
// version: 0.1.2
// guid: 7d21c6e8-4b93-4a50-9e07-1f58a3c0d6b2
// last-edited: 2026-12-07

package executor

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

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
	// late is a flagged, scheduled kind the window body also starts but the member
	// list never named: a member that joined the window after a person started it.
	const late = tasks.Kind("gotham.late")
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
		start(rc, append(slices.Clone(members), late))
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
			c.Perms = tasks.Permissions{Start: rbac.Need(manageKey), Manage: rbac.Need(manageKey)}
			c.Priority = tasks.PrioritySystem
		}),
		taskDef("gotham.plainparent", plainParent, func(c *tasks.Common) { c.Perms.Start = rbac.Need("gotham:run") }),
		taskDef("gotham.member", okBody, func(c *tasks.Common) { c.Perms.Start = rbac.Need("gotham:run") }),
		taskDef("gotham.flagged", okBody, flagged),
		taskDef(string(late), okBody, flagged),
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
// not a system origin: a flagged member is admitted only when its kind is in the
// set the person was checked for at the window's start (WindowChecked), and is
// refused for any other kind. A member's run is never a system parent, so what it
// enqueues is judged on Start like a person's run's children.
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

	t.Run("person-started window: members the person was checked for start, with no system origin", func(t *testing.T) {
		w := newMemberWindow(t)
		win, err := w.h.x.Start(asAll(), nightly, tasks.StartRequest{Mode: tasks.ModeRequestLive, Trigger: tasks.TriggerManual})
		if err != nil {
			t.Fatal(err)
		}
		w.h.waitState(win.ID, tasks.StateSucceeded)
		if got := w.h.get(win.ID).WindowChecked; !slices.Equal(got, []tasks.Kind{"gotham.member", "gotham.flagged"}) {
			t.Fatalf("the window record's WindowChecked is %v, want the two listed members", got)
		}
		// Both members, the flagged one too: the person holds its Start requirement
		// (permitWindow checked it at the window's start), so the SystemStart
		// reason stands in for the AuthRequired scope the system actor cannot hold.
		for _, k := range []tasks.Kind{"gotham.member", "gotham.flagged"} {
			s := w.result(k)
			if s.err != nil {
				t.Fatalf("%s from a person-started window: %v, want started", k, s.err)
			}
			got := w.h.get(s.ref.ID).Origin
			if !strings.HasPrefix(got, recordedWindowMember) || systemOrigin(got) {
				t.Errorf("%s of a person-started window records origin %q, want a %s* origin that is not a system origin", k, got, recordedWindowMember)
			}
		}
		// A kind the window starts that the person was NOT checked for (it joined
		// after the start) is refused, flag or not.
		if got := w.result("gotham.late"); !isErr(got.err, tasks.ErrNotPermitted) {
			t.Errorf("a flagged member the person was not checked for: %v, want tasks.ErrNotPermitted", got.err)
		}
	})

	t.Run("a person who lacks a member's start requirement cannot start the window", func(t *testing.T) {
		w := newMemberWindow(t)
		// Holds the window's own requirement (core:tasks.manage) and gotham:run, not
		// the flagged member's core:system.manage.
		_, err := w.h.x.Start(asUser("harvey.dent", manageKey, "gotham:run"), nightly, tasks.StartRequest{Mode: tasks.ModeRequestLive, Trigger: tasks.TriggerManual})
		if !isErr(err, tasks.ErrNotPermitted) {
			t.Fatalf("a person without the flagged member's requirement starting the window: %v, want tasks.ErrNotPermitted", err)
		}
	})

	t.Run("a window record written before WindowChecked existed starts no flagged member", func(t *testing.T) {
		w := newMemberWindow(t)
		// What an older binary left in the store: a person-started window run
		// (origin empty) whose record has no WindowChecked at all. It is queued
		// and runs on this executor, so its members are judged on what the
		// record says, which is nothing: they fail closed.
		id, err := w.h.stores.Runs.NewID(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		err = w.h.e.write(context.Background(), func(ctx context.Context, b *storage.Batch) error {
			return w.h.stores.Runs.Insert(ctx, b, tasks.RunRecord{
				ID: id, Kind: nightly, Mode: tasks.ModeLive, State: tasks.StateQueued, Actor: kitActor,
				Trigger: tasks.TriggerManual, Created: time.Now(), Priority: tasks.PrioritySystem,
			})
		})
		if err != nil {
			t.Fatal(err)
		}
		w.h.waitState(id, tasks.StateSucceeded)
		if got := w.h.get(id).WindowChecked; len(got) != 0 {
			t.Fatalf("the seeded record has WindowChecked %v, want none", got)
		}
		if s := w.result("gotham.member"); s.err != nil {
			t.Errorf("a plain member of the older window run: %v, want started (it needs no exemption)", s.err)
		}
		for _, k := range []tasks.Kind{"gotham.flagged", "gotham.late"} {
			if s := w.result(k); !isErr(s.err, tasks.ErrNotPermitted) {
				t.Errorf("%s from a window record with no WindowChecked: %v, want tasks.ErrNotPermitted (fail closed)", k, s.err)
			}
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
		if !isErr(s.err, tasks.ErrNotPermitted) {
			t.Fatalf("a flagged kind started from inside a schedule-origin run that is no window: %v, want tasks.ErrNotPermitted", s.err)
		}
		if s.ref.ID != "" {
			t.Errorf("the refused start still returned run %q", s.ref.ID)
		}
	})
}

// TestScheduleStager_NamingAParentFailsClosed: the schedule handle gives a
// window member the schedule origin only after reading the window run its
// context names, so a start that names a parent (the scheduler's own poll names
// none) is made only from inside that run. With no run in the context, or another
// run, the start would read as the poll and take the full schedule origin: it is
// refused instead, and stages nothing.
func TestScheduleStager_NamingAParentFailsClosed(t *testing.T) {
	w := newMemberWindow(t)
	st := kitStager(t, w.h.x)
	startNaming := func(ctx context.Context, parent tasks.RunID) (tasks.RunRef, error) {
		var ref tasks.RunRef
		err := w.h.e.write(ctx, func(ctx context.Context, b *storage.Batch) error {
			var err error
			ref, err = st.StartIn(ctx, b, "gotham.flagged", tasks.StartRequest{Mode: tasks.ModeRequestLive, Trigger: tasks.TriggerWindow, Parent: parent})
			return err
		})
		return ref, err
	}
	t.Run("no run in the context", func(t *testing.T) {
		ref, err := startNaming(context.Background(), "01GOTHAMWINDOWRUN")
		if !isErr(err, tasks.ErrNotPermitted) {
			t.Fatalf("a start naming a parent from outside any run: %v, want tasks.ErrNotPermitted", err)
		}
		if ref.ID != "" {
			t.Errorf("the refused start returned run %q", ref.ID)
		}
	})
	t.Run("the context names another run", func(t *testing.T) {
		ctx := context.WithValue(context.Background(), runKey{}, runInfo{id: "01GOTHAMOTHERRUN", kind: nightly, origin: recordedSchedule})
		_, err := startNaming(ctx, "01GOTHAMWINDOWRUN")
		if !isErr(err, tasks.ErrNotPermitted) {
			t.Fatalf("a start naming a parent from inside a different run: %v, want tasks.ErrNotPermitted", err)
		}
	})
	t.Run("the scheduler's own poll names no parent and is unchanged", func(t *testing.T) {
		if _, err := startNaming(context.Background(), ""); err != nil {
			t.Fatalf("a start naming no parent from outside any run: %v, want started", err)
		}
	})
}

// TestWindowMembers_ChildrenOfAPersonWindowMemberAreJudgedOnStart: a member of a
// person-started window may be admitted for its own start, but its run is not a
// system parent: when it rc.Enqueues a flagged kind (declared in its Enqueues, so
// the declaration is not what refuses it) the child is judged on Start like any
// person's child and the system actor, which cannot hold the AuthRequired scope,
// is refused. The same enqueue from a member of a SCHEDULED window is admitted,
// which shows the refusal is the origin's and not the fixture's.
func TestWindowMembers_ChildrenOfAPersonWindowMemberAreJudgedOnStart(t *testing.T) {
	const enqMember = tasks.Kind("gotham.enqmember")
	build := func(t *testing.T) (*harness, func() error) {
		t.Helper()
		var (
			h      *harness
			mu     sync.Mutex
			enqErr error
			done   = make(chan struct{})
		)
		body := func(rc *tasks.RC, _ noParams) (string, error) {
			st := kitStager(t, h.x)
			return "closed", h.e.write(rc.Context(), func(ctx context.Context, b *storage.Batch) error {
				_, err := st.StartIn(ctx, b, enqMember, tasks.StartRequest{Mode: tasks.ModeRequestLive, Trigger: tasks.TriggerWindow, Parent: rc.RunID()})
				return err
			})
		}
		member := func(rc *tasks.RC, _ noParams) (string, error) {
			_, err := rc.Enqueue("gotham.flagged", noParams{})
			mu.Lock()
			enqErr = err
			mu.Unlock()
			close(done)
			return "closed", nil
		}
		h = newHarness(t, []tasks.Definition{
			taskDef(nightly, body, readOnly(nightly), func(c *tasks.Common) {
				c.Perms = tasks.Permissions{Start: rbac.Need(manageKey), Manage: rbac.Need(manageKey)}
				c.Priority = tasks.PrioritySystem
			}),
			taskDef(string(enqMember), member, func(c *tasks.Common) {
				c.Perms.Start = rbac.Need("gotham:run")
				c.Enqueues = []tasks.Kind{"gotham.flagged"}
			}),
			taskDef("gotham.flagged", okBody, func(c *tasks.Common) {
				c.Perms.Start = rbac.AllOf("core:tasks.manage", "core:system.manage", "gotham:run")
				c.Perms.SystemStart = sysStartReason
				c.Schedule = tasks.ScheduleFromConfig("modules.gotham.test.schedules.fire").Live()
			}),
		}, func(o *Options) {
			withPrincipal(o)
			o.WindowMembers = func(string) []tasks.Kind { return []tasks.Kind{enqMember} }
			o.Catalog = catalogWith(t, "gotham:run")
			o.Manifests = []Manifest{{Module: "gotham", Enabled: true}}
		})
		return h, func() error {
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("the member never ran its enqueue")
			}
			mu.Lock()
			defer mu.Unlock()
			return enqErr
		}
	}
	t.Run("scheduled window: the member's flagged child is admitted", func(t *testing.T) {
		h, enqueued := build(t)
		var win tasks.RunRef
		err := h.e.write(context.Background(), func(ctx context.Context, b *storage.Batch) error {
			var err error
			win, err = kitStager(t, h.x).StartIn(ctx, b, nightly, tasks.StartRequest{Mode: tasks.ModeRequestLive, Trigger: tasks.TriggerWindow})
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		h.waitState(win.ID, tasks.StateSucceeded)
		if err := enqueued(); err != nil {
			t.Fatalf("a member of a scheduled window enqueueing a flagged kind it declares: %v, want started", err)
		}
	})
	t.Run("person-started window: the member's flagged child is refused", func(t *testing.T) {
		h, enqueued := build(t)
		win, err := h.x.Start(asAll(), nightly, tasks.StartRequest{Mode: tasks.ModeRequestLive, Trigger: tasks.TriggerManual})
		if err != nil {
			t.Fatal(err)
		}
		h.waitState(win.ID, tasks.StateSucceeded)
		if got := h.get(win.ID).WindowChecked; !slices.Equal(got, []tasks.Kind{enqMember}) {
			t.Fatalf("the window record's WindowChecked is %v, want the one member", got)
		}
		if err := enqueued(); !isErr(err, tasks.ErrNotPermitted) {
			t.Fatalf("a member of a person-started window enqueueing a flagged kind: %v, want tasks.ErrNotPermitted", err)
		}
	})
}
