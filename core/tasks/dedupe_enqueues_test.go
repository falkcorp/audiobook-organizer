// file: core/tasks/dedupe_enqueues_test.go
// version: 1.0.0
// guid: 3b9e5d72-1a46-4c08-b7f3-6d2a8e01c954
// last-edited: 2026-11-28

package tasks_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/falkcorp/mediacore/tasks"
)

// TestConstructors_FoldAcrossActorsNeedsSameActorOnly pins the registration rule: a
// kind whose Dedupe folds across actors by policy (AnyParams, or Merge) and that
// declares Enqueues, or is a window kind, must opt into SameActorOnly, because the
// run it folds into carries what its own starter was checked for.
func TestConstructors_FoldAcrossActorsNeedsSameActorOnly(t *testing.T) {
	merge := func(existing, _ json.RawMessage) (json.RawMessage, bool, error) { return existing, true, nil }
	build := func(kind tasks.Kind, mut func(*tasks.Common)) string {
		c := validCommon()
		mut(&c)
		return problemText(tasks.Task(kind, tasks.TaskSpec[struct{}, struct{}]{
			Common: c, Run: func(*tasks.RC, struct{}) (struct{}, error) { return struct{}{}, nil },
		}))
	}
	const plain = tasks.Kind("gotham.cases.review")
	withKids := func(p tasks.DedupePolicy) func(*tasks.Common) {
		return func(c *tasks.Common) { c.Enqueues = []tasks.Kind{"gotham.cases.child"}; c.Dedupe = p }
	}
	for name, c := range map[string]struct {
		kind tasks.Kind
		mut  func(*tasks.Common)
		want string // "" = no problem
	}{
		"AnyParams with Enqueues":                  {plain, withKids(tasks.DedupePolicy{AnyParams: true}), "with Enqueues needs Dedupe.SameActorOnly"},
		"Merge with Enqueues":                      {plain, withKids(tasks.DedupePolicy{Merge: merge}), "with Enqueues needs Dedupe.SameActorOnly"},
		"AnyParams on a window kind":               {tasks.WindowKind("nightly"), func(c *tasks.Common) { c.Dedupe = tasks.DedupePolicy{AnyParams: true} }, "on a window kind needs Dedupe.SameActorOnly"},
		"Merge on a window kind":                   {tasks.WindowKind("nightly"), func(c *tasks.Common) { c.Dedupe = tasks.DedupePolicy{Merge: merge} }, "on a window kind needs Dedupe.SameActorOnly"},
		"AnyParams with Enqueues and SameActor":    {plain, withKids(tasks.DedupePolicy{AnyParams: true, SameActorOnly: true}), ""},
		"Merge with Enqueues and SameActor":        {plain, withKids(tasks.DedupePolicy{Merge: merge, SameActorOnly: true}), ""},
		"AnyParams on a window with SameActorOnly": {tasks.WindowKind("nightly"), func(c *tasks.Common) { c.Dedupe = tasks.DedupePolicy{AnyParams: true, SameActorOnly: true} }, ""},
		"zero policy with Enqueues":                {plain, withKids(tasks.DedupePolicy{}), ""},
		"AnyParams without Enqueues":               {plain, func(c *tasks.Common) { c.Dedupe = tasks.DedupePolicy{AnyParams: true} }, ""},
		"Merge without Enqueues":                   {plain, func(c *tasks.Common) { c.Dedupe = tasks.DedupePolicy{Merge: merge} }, ""},
	} {
		got := build(c.kind, c.mut)
		switch {
		case c.want == "" && got != "":
			t.Errorf("%s: reported %q, want none", name, got)
		case c.want != "" && !strings.Contains(got, c.want):
			t.Errorf("%s: problem %q missing from %q", name, c.want, got)
		}
	}
}
