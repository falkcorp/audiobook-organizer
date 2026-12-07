// file: core/tasks/withnotify_test.go
// version: 0.1.0
// guid: 2c7e9a14-5f3b-4d86-b0e1-8a64d2f9c357
// last-edited: 2026-12-07

package tasks_test

import (
	"strings"
	"testing"

	"github.com/falkcorp/mediacore/tasks"
)

// WithNotify sets the level of a kind that left it zero, without touching the
// source, so every trigger gets that level; a kind that declared another level
// or an n that is not a level is a problem on the result.
func TestWithNotify(t *testing.T) {
	run := func(*tasks.RC, struct{}) (struct{}, error) { return struct{}{}, nil }
	base := tasks.Task("gotham.cases", tasks.TaskSpec[struct{}, struct{}]{Common: validCommon(), Run: run})
	got := tasks.WithNotify(base, tasks.NotifyAlert)
	if p := problemText(got); p != "" {
		t.Fatalf("setting a zero Notify: %s", p)
	}
	n := tasks.CommonOf(got).Notify
	for _, tr := range []tasks.Trigger{tasks.TriggerManual, tasks.TriggerSchedule, tasks.TriggerWindow, tasks.TriggerOnStart, tasks.TriggerOutbox, tasks.TriggerParent, tasks.TriggerResume, tasks.TriggerDebounce} {
		if n.For(tr) != tasks.NotifyAlert {
			t.Errorf("%s run: %s, want alert", tr, n.For(tr))
		}
	}
	if tasks.CommonOf(base).Notify != 0 {
		t.Error("the source definition changed")
	}
	if p := problemText(tasks.WithNotify(got, tasks.NotifyAlert)); p != "" {
		t.Errorf("the same level again: %s", p)
	}
	quiet := validCommon()
	quiet.Notify = tasks.NotifyActivity
	declared := tasks.Task("gotham.cases", tasks.TaskSpec[struct{}, struct{}]{Common: quiet, Run: run})
	if p := problemText(tasks.WithNotify(declared, tasks.NotifyAlert)); !strings.Contains(p, "already declares") {
		t.Errorf("overriding a declared level: %q, want a problem", p)
	}
	for _, bad := range []tasks.Notify{0, tasks.NotifyActivity + 1} {
		if p := problemText(tasks.WithNotify(base, bad)); !strings.Contains(p, "unknown Notify") {
			t.Errorf("WithNotify(%d): %q, want a problem", bad, p)
		}
	}
	if tasks.WithNotify(nil, tasks.NotifyAlert) != nil {
		t.Error("WithNotify(nil) is not nil")
	}
}
