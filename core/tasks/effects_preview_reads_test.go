// file: core/tasks/effects_preview_reads_test.go
// guid: 77573e6d-789e-45e7-a320-7b6a4bad368b

package tasks_test

import (
	"strings"
	"testing"

	"github.com/falkcorp/mediacore/tasks"
)

// TestEffects_PreviewReadsProblems: PreviewReads is for writers; a named
// ConcurrencyKey needs a PreviewKey; a PreviewKey needs PreviewReads and must
// be a valid key.
func TestEffects_PreviewReadsProblems(t *testing.T) {
	cases := tasks.Res("gotham", "cases")
	for _, c := range []struct {
		name string
		edit func(*tasks.Common)
		want string
	}{
		{"ReadOnly", func(c *tasks.Common) { c.Effects = tasks.ReadOnly(cases).PreviewReads() }, "PreviewReads on a ReadOnly declaration"},
		{"named key, no PreviewKey", func(c *tasks.Common) {
			c.Effects = tasks.Writes(cases).PreviewReads()
			c.ConcurrencyKey = "gotham.vault"
		}, "needs a PreviewKey"},
		{"PreviewKey without PreviewReads", func(c *tasks.Common) {
			c.Effects = tasks.Writes(cases)
			c.PreviewKey = "gotham.vault.plan"
		}, "does not declare PreviewReads"},
		{"invalid PreviewKey", func(c *tasks.Common) {
			c.Effects = tasks.Writes(cases).PreviewReads()
			c.PreviewKey = "vault"
		}, "is not <module>.<name>"},
		{"ok, default key", func(c *tasks.Common) { c.Effects = tasks.Writes(cases).PreviewReads() }, ""},
		{"ok, ConcurrencyKey is the kind's own", func(c *tasks.Common) {
			c.Effects = tasks.Writes(cases).PreviewReads()
			c.ConcurrencyKey = "gotham.sweep"
		}, ""},
		{"ok, named keys", func(c *tasks.Common) {
			c.Effects = tasks.Writes(cases).PreviewReads()
			c.ConcurrencyKey = "gotham.vault"
			c.PreviewKey = "gotham.vault"
		}, ""},
	} {
		com := tasks.Common{}
		c.edit(&com)
		d := tasks.Task("gotham.sweep", tasks.TaskSpec[int, int]{Common: com})
		got := problemText(d)
		switch {
		case c.want == "" && (strings.Contains(got, "Preview")):
			t.Errorf("%s: unexpected problem\n%s", c.name, got)
		case c.want != "" && !strings.Contains(got, c.want):
			t.Errorf("%s: problem %q missing from\n%s", c.name, c.want, got)
		}
	}
}

// TestPreviewKeyOf: the named PreviewKey, else the kind's own preview key;
// "" for a kind that does not opt in.
func TestPreviewKeyOf(t *testing.T) {
	cases := tasks.Res("gotham", "cases")
	if got := tasks.PreviewKeyOf("gotham.sweep", tasks.Common{Effects: tasks.Writes(cases)}); got != "" {
		t.Errorf("no opt-in: %q, want empty", got)
	}
	if got := tasks.PreviewKeyOf("gotham.sweep", tasks.Common{Effects: tasks.Writes(cases).PreviewReads()}); got != "gotham.sweep.preview" {
		t.Errorf("default: %q", got)
	}
	named := tasks.Common{Effects: tasks.Writes(cases).PreviewReads(), ConcurrencyKey: "gotham.vault", PreviewKey: "gotham.vault.plan"}
	if got := tasks.PreviewKeyOf("gotham.sweep", named); got != "gotham.vault.plan" {
		t.Errorf("named: %q", got)
	}
	e := tasks.Writes(cases).PreviewReads().PerItem(cases)
	if !e.IsPreviewReads() || tasks.Writes(cases).IsPreviewReads() {
		t.Errorf("IsPreviewReads does not survive the builders")
	}
}
