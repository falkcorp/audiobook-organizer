// file: core/tasks/effects_peritem_test.go
// guid: f253ed53-5f98-4277-b020-60e553f06b25

package tasks_test

import (
	"strings"
	"testing"

	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/tasks"
)

// TestEffects_PerItemProblems: PerItem names whole kinds already written.
func TestEffects_PerItemProblems(t *testing.T) {
	cases := tasks.Res("gotham", "cases")
	for _, c := range []struct {
		name string
		e    tasks.Effects
		want string
	}{
		{"ID ref", tasks.Writes(cases).PerItem(tasks.ResID("gotham", "cases", "ace")), "must be a whole kind"},
		{"not written", tasks.Writes(cases).PerItem(tasks.Res("gotham", "lab")), "not in the write set"},
		{"ok", tasks.Writes(cases).PerItem(cases), ""},
	} {
		d := tasks.Task("gotham.sweep", tasks.TaskSpec[int, int]{Effects: c.e})
		got := problemText(d)
		switch {
		case c.want == "" && strings.Contains(got, "PerItem"):
			t.Errorf("%s: unexpected problem\n%s", c.name, got)
		case c.want != "" && !strings.Contains(got, c.want):
			t.Errorf("%s: problem %q missing from\n%s", c.name, c.want, got)
		}
	}
	if got := tasks.Writes(cases).PerItem(cases).PerItemSet(); len(got) != 1 || got[0] != cases {
		t.Errorf("PerItemSet = %v", got)
	}
}

// TestEffects_WholeKindOf: a per-resource reason names a kind-wide written ref
// that is not PerItem, and WholeKindReasonOf falls back to WholeKind.
func TestEffects_WholeKindOf(t *testing.T) {
	cases := tasks.Res("gotham", "cases")
	lab := tasks.Res("gotham", "lab")
	for _, c := range []struct {
		name string
		e    tasks.Effects
		want string
	}{
		{"no reason", tasks.Writes(cases, lab).WholeKindOf("", lab), "needs a reason"},
		{"ID ref", tasks.Writes(cases).WholeKindOf("why", tasks.ResID("gotham", "cases", "ace")), "must be a whole kind"},
		{"not written", tasks.Writes(cases).WholeKindOf("why", lab), "not in the write set"},
		{"also per item", tasks.Writes(cases).PerItem(cases).WholeKindOf("why", cases), "pick one"},
		{"ok", tasks.Writes(cases, lab).PerItem(cases).WholeKindOf("one shared lab bench", lab), ""},
	} {
		d := tasks.Task("gotham.sweep", tasks.TaskSpec[int, int]{Effects: c.e})
		got := problemText(d)
		switch {
		case c.want == "" && strings.Contains(got, "WholeKindOf"):
			t.Errorf("%s: unexpected problem\n%s", c.name, got)
		case c.want != "" && !strings.Contains(got, c.want):
			t.Errorf("%s: problem %q missing from\n%s", c.name, c.want, got)
		}
	}
	e := tasks.Writes(cases, lab).PerItem(cases).WholeKindOf("one shared lab bench", lab)
	if got := e.WholeKindReasonOf(lab); got != "one shared lab bench" {
		t.Errorf("WholeKindReasonOf(lab) = %q", got)
	}
	if got := e.WholeKindReasonOf(cases); got != "" {
		t.Errorf("WholeKindReasonOf(cases) = %q, want none", got)
	}
	if got := tasks.Writes(cases).WholeKind("all of it").WholeKindReasonOf(cases); got != "all of it" {
		t.Errorf("WholeKindReasonOf falls back to WholeKind: got %q", got)
	}
	if e.WholeKindReason() != "" {
		t.Errorf("WholeKindOf must not set the whole-Effects reason")
	}
	// The original is unchanged by a later WholeKindOf (Effects is a value).
	base := tasks.Writes(cases, lab)
	_ = base.WholeKindOf("x", lab)
	if base.WholeKindReasonOf(lab) != "" {
		t.Errorf("WholeKindOf mutated its receiver")
	}
}

// TestWriteSetsConflict_PerItemOnTwoKinds: the exported dispatch rule, per
// resource: a run per-item on both kinds runs beside another per-item on both,
// and one kind-wide resource is enough to conflict.
func TestWriteSetsConflict_PerItemOnTwoKinds(t *testing.T) {
	cases := tasks.Res("gotham", "cases")
	lab := tasks.Res("gotham", "lab")
	both := []entity.Ref{cases, lab}
	if tasks.WriteSetsConflict(both, both, both, both) {
		t.Error("per-item on both kinds conflicted with per-item on both")
	}
	if !tasks.WriteSetsConflict(both, both, both, []entity.Ref{cases}) {
		t.Error("a kind-wide lab write did not conflict with a per-item one")
	}
}
