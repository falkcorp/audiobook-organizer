// file: core/tasks/effects_peritem_test.go
// guid: f253ed53-5f98-4277-b020-60e553f06b25

package tasks_test

import (
	"strings"
	"testing"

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
		d := tasks.Task("gotham.sweep", tasks.TaskSpec[int, int]{Common: tasks.Common{Effects: c.e}})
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
