// file: internal/taskkit/enqtest/enqtest_test.go
// version: 0.1.0
// guid: c5e18d72-0a49-4b36-9f8d-27b4e6a1d350
// last-edited: 2026-11-28

package enqtest

import (
	"fmt"
	"strings"
	"testing"

	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
)

// recorder is a T that keeps what the cell reports.
type recorder struct{ msgs []string }

func (r *recorder) Helper()                      {}
func (r *recorder) Errorf(f string, args ...any) { r.msgs = append(r.msgs, fmt.Sprintf(f, args...)) }
func (r *recorder) has(sub string) bool {
	for _, m := range r.msgs {
		if strings.Contains(m, sub) {
			return true
		}
	}
	return false
}

// parent is a Task of Gotham's whose body enqueues each of kids, declaring
// declared.
func parent(declared []tasks.Kind, kids ...tasks.Kind) tasks.Definition {
	return tasks.Task("gotham.patrol", tasks.TaskSpec[struct{}, struct{}]{
		Common: tasks.Common{
			Title: "Patrol", Effects: tasks.ReadOnly(), Resume: tasks.ResumeFromZero,
			Perms: tasks.Permissions{Start: rbac.Need("gotham:patrol")}, Enqueues: declared,
		},
		Run: func(rc *tasks.RC, _ struct{}) (struct{}, error) {
			for _, k := range kids {
				ref, err := rc.Enqueue(k, struct{}{})
				if err != nil {
					return struct{}{}, err
				}
				if _, err := rc.Await(ref); err != nil {
					return struct{}{}, err
				}
			}
			return struct{}{}, nil
		},
	})
}

func TestCheck_FailsOnAnUndeclaredEnqueueNamingBoth(t *testing.T) {
	var r recorder
	rep := Check(&r, parent([]tasks.Kind{"gotham.sweep"}, "gotham.sweep", "gotham.rogue"))
	if !r.has("gotham.patrol enqueues gotham.rogue and does not declare it") || len(r.msgs) != 1 {
		t.Fatalf("reports = %q, want exactly the undeclared gotham.rogue named with its parent", r.msgs)
	}
	if got := rep.Enqueued["gotham.patrol"]; len(got) != 2 {
		t.Fatalf("Enqueued = %v, want both kinds recorded", got)
	}
}

func TestCheck_PassesWhenEveryEnqueueIsDeclared(t *testing.T) {
	var r recorder
	rep := Check(&r, parent([]tasks.Kind{"gotham.sweep"}, "gotham.sweep"))
	AssertUnseen(&r, rep, map[tasks.Kind][]tasks.Kind{})
	if len(r.msgs) != 0 {
		t.Fatalf("reports = %q, want none", r.msgs)
	}
}

// A declaration the body never enqueues is Unseen, and unless the caller names
// it with its pin the cell says so: this is what keeps a declaration that
// depends on data the host lacks from reading as verified.
func TestAssertUnseen_NamesWhatTheHostNeverSaw(t *testing.T) {
	def := parent([]tasks.Kind{"gotham.sweep", "gotham.dossier"}, "gotham.sweep")
	var r recorder
	rep := Check(&r, def)
	if got := rep.Unseen["gotham.patrol"]; len(got) != 1 || got[0] != "gotham.dossier" {
		t.Fatalf("Unseen = %v, want [gotham.dossier]", got)
	}
	AssertUnseen(&r, rep, map[tasks.Kind][]tasks.Kind{})
	if !r.has("[gotham.dossier] were not seen enqueued and have no named hand pin") {
		t.Fatalf("an unnamed unseen declaration passed: %q", r.msgs)
	}
	r = recorder{}
	AssertUnseen(&r, rep, map[tasks.Kind][]tasks.Kind{"gotham.patrol": {"gotham.dossier"}})
	if len(r.msgs) != 0 {
		t.Fatalf("a named unseen declaration failed: %q", r.msgs)
	}
	AssertUnseen(&r, rep, map[tasks.Kind][]tasks.Kind{"gotham.patrol": {}})
	if !r.has("unverified declarations [gotham.dossier], want []") {
		t.Fatalf("a pin list that lost its declaration passed: %q", r.msgs)
	}
}

// A body that panics or errors still reports what it enqueued before it did.
func TestCheck_ABodyThatPanicsKeepsWhatItEnqueued(t *testing.T) {
	def := tasks.Task("gotham.patrol", tasks.TaskSpec[struct{}, struct{}]{
		Common: tasks.Common{
			Title: "Patrol", Effects: tasks.ReadOnly(), Resume: tasks.ResumeFromZero,
			Perms: tasks.Permissions{Start: rbac.Need("gotham:patrol")},
		},
		Run: func(rc *tasks.RC, _ struct{}) (struct{}, error) {
			_, _ = rc.Enqueue("gotham.rogue", struct{}{})
			panic("the Joker was here")
		},
	})
	var r recorder
	rep := Check(&r, def)
	if !r.has("gotham.rogue") || rep.Ended["gotham.patrol"] == nil || !strings.Contains(rep.Ended["gotham.patrol"].Error(), "Joker") {
		t.Fatalf("reports %q, ended %v, want the enqueue made before the panic reported and the panic recorded", r.msgs, rep.Ended["gotham.patrol"])
	}
}
