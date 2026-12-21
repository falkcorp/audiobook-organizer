// file: internal/plugins/maintenance/fix_groups_test.go
// guid: 1637548e-5c9d-44ec-be36-0f5a4903743d

package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/fixgroups"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit/enqtest"
)

func testGroup() fixgroups.Group {
	return fixgroups.Group{ID: "t", Title: "Fix tests", Summary: "s", Members: []fixgroups.Member{
		{Kind: "books.maintenance.a"},
		{Kind: "books.repairs.b"},
		{Kind: "books.maintenance.c", FixOff: "merges"},
		{Kind: "books.maintenance.d", NeedsInput: "a list"},
		{Kind: "books.maintenance.e", CheckOnly: true},
	}}
}

// fakeGroupRun is a group run's env over a scripted set of children.
type fakeGroupRun struct {
	live     bool
	started  []string
	plans    []string
	outcomes map[string]tasks.Outcome // by kind
	refuse   map[string]error         // enqueue refusals by kind
	block    map[string]bool          // Await blocks until ctx ends
	cp       json.RawMessage
	deadline time.Time
	now      time.Time
}

func (f *fakeGroupRun) env() fixGroupEnv {
	return fixGroupEnv{
		Live: f.live,
		Enqueue: func(kind string, plan bool) (string, error) {
			if err := f.refuse[kind]; err != nil {
				return "", err
			}
			f.started = append(f.started, kind)
			if plan {
				f.plans = append(f.plans, kind)
			}
			return "run-" + kind, nil
		},
		Await: func(ctx context.Context, id string) (tasks.Outcome, error) {
			kind := strings.TrimPrefix(id, "run-")
			if f.block[kind] {
				<-ctx.Done()
				return tasks.Outcome{}, ctx.Err()
			}
			if o, ok := f.outcomes[kind]; ok {
				return o, nil
			}
			return tasks.Outcome{State: tasks.StateSucceeded}, nil
		},
		Checkpoint: func(v any) error {
			b, err := json.Marshal(v)
			f.cp = b
			return err
		},
		Restore: func(v any) (bool, error) {
			if f.cp == nil {
				return false, nil
			}
			return true, json.Unmarshal(f.cp, v)
		},
		Progress: func(int, int, string) {},
		Log:      func(string) {},
		Deadline: func() time.Time { return f.deadline },
		Now:      func() time.Time { return f.now },
	}
}

func states(r FixGroupResult) string {
	var b []string
	for _, m := range r.Members {
		b = append(b, fmt.Sprintf("%s=%s", strings.TrimPrefix(strings.TrimPrefix(m.Kind, "books.maintenance."), "books.repairs."), m.State))
	}
	return strings.Join(b, " ")
}

func TestFixGroupMembers_DefaultsAndChoices(t *testing.T) {
	g := testGroup()
	fix, err := fixGroupMembers(g, FixGroupParams{}, true)
	if err != nil || strings.Join(fix, ",") != "books.maintenance.a,books.repairs.b,books.maintenance.e" {
		t.Fatalf("fix defaults = %v, %v", fix, err)
	}
	chk, _ := fixGroupMembers(g, FixGroupParams{}, false)
	if len(chk) != 4 {
		t.Fatalf("check defaults = %v: every member but the one needing input", chk)
	}
	got, err := fixGroupMembers(g, FixGroupParams{Members: []string{"books.maintenance.c", "books.maintenance.a"}}, true)
	if err != nil || strings.Join(got, ",") != "books.maintenance.a,books.maintenance.c" {
		t.Fatalf("ticked = %v, %v: a FixOff member can be ticked, and runs in group order", got, err)
	}
	if _, err := fixGroupMembers(g, FixGroupParams{Members: []string{"books.maintenance.d"}}, true); err == nil {
		t.Fatal("a member needing input was accepted")
	}
	if _, err := fixGroupMembers(g, FixGroupParams{Members: []string{"books.maintenance.zz"}}, true); err == nil {
		t.Fatal("a kind outside the group was accepted")
	}
}

func TestFixGroupCore_FixPlansFixersAndKeepsGoingAfterAFailure(t *testing.T) {
	g := testGroup()
	f := &fakeGroupRun{live: true, outcomes: map[string]tasks.Outcome{
		"books.maintenance.a": {State: tasks.StateFailed, Err: "boom"},
	}}
	members, _ := fixGroupMembers(g, FixGroupParams{}, true)
	res, err := fixGroupCore(context.Background(), f.env(), g, members)
	if err != nil {
		t.Fatal(err)
	}
	if got := states(res); got != "a=failed b=planned e=succeeded" {
		t.Fatalf("states = %s", got)
	}
	if strings.Join(f.plans, ",") != "books.repairs.b" {
		t.Fatalf("plans = %v: only a Repairs fixer starts as a plan", f.plans)
	}
	if res.Mode != "fix" || !strings.Contains(res.RunSummary(), "1 fixer plans to review") || !strings.Contains(res.RunSummary(), "1 failed") {
		t.Fatalf("summary = %q", res.RunSummary())
	}
}

func TestFixGroupCore_CheckReportsNoPreviewMembers(t *testing.T) {
	g := testGroup()
	f := &fakeGroupRun{outcomes: map[string]tasks.Outcome{
		"books.maintenance.c": {State: tasks.StateFailed, Err: "books.maintenance.c: preview not supported; start with mode live"},
	}}
	members, _ := fixGroupMembers(g, FixGroupParams{}, false)
	res, err := fixGroupCore(context.Background(), f.env(), g, members)
	if err != nil {
		t.Fatal(err)
	}
	if got := states(res); got != "a=succeeded b=planned c=no_preview e=succeeded" {
		t.Fatalf("states = %s", got)
	}
}

func TestFixGroupCore_RefusedStartIsNotStarted(t *testing.T) {
	g := testGroup()
	f := &fakeGroupRun{live: true, refuse: map[string]error{"books.repairs.b": errors.New("not permitted")}}
	members, _ := fixGroupMembers(g, FixGroupParams{}, true)
	res, err := fixGroupCore(context.Background(), f.env(), g, members)
	if err != nil {
		t.Fatal(err)
	}
	if got := states(res); got != "a=succeeded b=not_started e=succeeded" {
		t.Fatalf("states = %s", got)
	}
}

// A member still running when the attempt's deadline nears: the run yields and
// the next attempt re-attaches to that member instead of starting it again,
// then carries on with the rest.
func TestFixGroupCore_YieldsAndReattaches(t *testing.T) {
	g := testGroup()
	now := time.Unix(1_000_000, 0)
	f := &fakeGroupRun{live: true, now: now, deadline: now.Add(fixGroupYieldMargin + 50*time.Millisecond),
		block: map[string]bool{"books.repairs.b": true}}
	members, _ := fixGroupMembers(g, FixGroupParams{}, true)
	if _, err := fixGroupCore(context.Background(), f.env(), g, members); !errors.Is(err, tasks.ErrContinueInPlace) {
		t.Fatalf("err = %v, want a yield", err)
	}
	f.block = nil
	f.deadline = time.Time{}
	res, err := fixGroupCore(context.Background(), f.env(), g, members)
	if err != nil {
		t.Fatal(err)
	}
	if got := states(res); got != "a=succeeded b=planned e=succeeded" {
		t.Fatalf("states = %s", got)
	}
	if strings.Join(f.started, ",") != "books.maintenance.a,books.repairs.b,books.maintenance.e" {
		t.Fatalf("started = %v: a re-attach must not start the member twice", f.started)
	}
}

func TestFixGroupCore_CancelStops(t *testing.T) {
	g := testGroup()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f := &fakeGroupRun{live: true}
	members, _ := fixGroupMembers(g, FixGroupParams{}, true)
	if _, err := fixGroupCore(ctx, f.env(), g, members); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if len(f.started) != 0 {
		t.Fatalf("started %v after cancel", f.started)
	}
}

// The real definitions: one per group, read-only, enqueuing exactly the
// members a run may start.
func TestFixGroupKinds_Definitions(t *testing.T) {
	defs := fixGroupKinds(nil)
	if len(defs) != len(fixgroups.Groups()) {
		t.Fatalf("%d definitions for %d groups", len(defs), len(fixgroups.Groups()))
	}
	for i, g := range fixgroups.Groups() {
		c := tasks.CommonOf(defs[i])
		if string(defs[i].Kind()) != g.Kind() || !c.Effects.IsReadOnly() || c.Resume != tasks.ResumeContinue {
			t.Errorf("%s: kind %s, read-only %v, resume %v", g.ID, defs[i].Kind(), c.Effects.IsReadOnly(), c.Resume)
		}
		want := 0
		for _, m := range g.Members {
			if m.NeedsInput == "" && m.Held == "" {
				want++
			}
		}
		if len(c.Enqueues) != want {
			t.Errorf("%s enqueues %d kinds, want %d", g.ID, len(c.Enqueues), want)
		}
	}
}

// TestEnqueues_FixGroupsDeclareWhatTheirBodiesEnqueue runs every group's body
// under the kit cell's recording host (live, zero params: the Fix defaults).
// The host's Await does not return a child's end, so the cell sees each body
// start its first member only. Every other declared member is pinned by hand:
// TestFixGroupCore_* run the body's loop over every member in order (and a
// ticked FixOff member, TestFixGroupMembers_DefaultsAndChoices), and
// TestFixGroupKinds_Definitions pins that the declared set is every member but
// the NeedsInput and Held ones.
func TestEnqueues_FixGroupsDeclareWhatTheirBodiesEnqueue(t *testing.T) {
	defs := fixGroupKinds(nil)
	rep := enqtest.Check(t, defs...)
	want := map[tasks.Kind][]tasks.Kind{}
	for i, g := range fixgroups.Groups() {
		first := g.Defaults(true)[0]
		for _, k := range tasks.CommonOf(defs[i]).Enqueues {
			if string(k) != first {
				want[tasks.Kind(g.Kind())] = append(want[tasks.Kind(g.Kind())], k)
			}
		}
	}
	enqtest.AssertUnseen(t, rep, want)
}
