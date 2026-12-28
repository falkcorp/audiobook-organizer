// file: internal/books/repairs_follow_on_start_test.go
// guid: ada1c90b-8117-4073-a0af-ac60f1de6dec

package books

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/metabatch"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

// TestRepairFollowOn_IsAChildOfTheApply boots the composed app and runs an
// author-named-series repair, plan and apply, as a person who holds only what
// the fixer and an approval ask for. Its follow-on, the metadata candidate fetch, must be
// admitted (an rc.Enqueue is judged on the starter's checked children or the
// module's reach, and the ASIN follow-on was once refused there), hang from the
// apply run and run for the same person. The parent link is what makes a cancel of the apply cancel the fetch.
func TestRepairFollowOn_IsAChildOfTheApply(t *testing.T) {
	if parent, out := inFreshProcess(t); parent {
		logCells(t, out)
		return
	}
	const kind = tasks.Kind("books.repairs.maintenance.author-named-series")
	reg := &pairRegistration{}
	runComposedWith(t, func(c *config.Config) { c.EnableAuth = true }, func(st *database.PebbleStore) {
		a, err := st.CreateAuthor("Brandon Sanderson")
		if err != nil {
			t.Fatal(err)
		}
		s, err := st.CreateSeries("Brandon Sanderson", &a.ID)
		if err != nil {
			t.Fatal(err)
		}
		// A book of the author outside the series: without one the fixer takes the
		// author row for the junk, not the series.
		for title, series := range map[string]*int{"Elantris": &s.ID, "Mistborn": nil} {
			if _, err := st.CreateBook(&database.Book{Title: title, AuthorID: &a.ID, SeriesID: series, FilePath: "/srv/library/" + title + ".m4b", Format: "m4b"}); err != nil {
				t.Fatal(err)
			}
		}
	}, nil, nil, func(m module.Module) module.Module { reg.Module = m; return reg })

	person := scopeHolder{held: map[rbac.Permission]bool{}}
	for _, a := range AtomTable() {
		if slices.Contains([]string{"library.view", "library.edit_metadata", "settings.manage"}, string(a.Name)) {
			for _, p := range a.Scopes {
				person.held[p] = true
			}
		}
	}
	ctx := personContext(t.Context(), person)
	wait := func(id tasks.RunID) tasks.RunView {
		t.Helper()
		for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			v, err := reg.client.Get(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if v.State.Terminal() {
				if v.State != tasks.StateSucceeded {
					t.Fatalf("run %s of %s ended %s: %s", id, v.Kind, v.State, v.Reason)
				}
				return v
			}
			if time.Now().After(deadline) {
				t.Fatalf("run %s of %s is still %s", id, v.Kind, v.State)
			}
		}
	}

	plan, err := reg.client.Start(ctx, kind, tasks.StartRequest{Mode: tasks.ModeRequestPreview, Trigger: tasks.TriggerManual})
	if err != nil {
		t.Fatalf("start the plan: %v", err)
	}
	wait(plan.ID)
	var rows []string
	for r, err := range reg.client.(tasks.RunRecords).Rows(ctx, plan.ID) {
		if err != nil {
			t.Fatal(err)
		}
		rows = append(rows, strings.TrimPrefix(r.ID, repairs.NativePlanRowPrefix))
	}
	if len(rows) != 1 {
		t.Fatalf("the plan has rows %v, want the one book in the author-named series", rows)
	}
	apply, err := reg.client.(tasks.PlanApprover).ApprovePlan(ctx, plan.ID, tasks.ApproveRequest{Rows: rows})
	if err != nil {
		t.Fatalf("approve the plan: %v", err)
	}
	parent := wait(apply.ID)

	var fetches []tasks.RunView
	for v, err := range reg.client.Runs(ctx, tasks.RunQuery{Kinds: []tasks.Kind{metabatch.CandidateFetchKind}}) {
		if err != nil {
			t.Fatal(err)
		}
		fetches = append(fetches, v)
	}
	if len(fetches) != 1 {
		t.Fatalf("got %d candidate fetches after the apply, want 1", len(fetches))
	}
	got := fetches[0]
	if got.Parent != apply.ID || got.Actor != parent.Actor || got.Mode != tasks.ModeLive {
		t.Errorf("the fetch has parent %q, actor %+v and mode %s, want %q, %+v and live", got.Parent, got.Actor, got.Mode, apply.ID, parent.Actor)
	}
}
