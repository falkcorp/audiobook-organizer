// file: core/tasks/routestarts_test.go
// version: 1.0.0
// guid: 4a8d2e61-7c13-4b95-a0f2-9e5b3c6d1a87
// last-edited: 2026-12-06

package tasks_test

import (
	"strings"
	"testing"

	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
)

// F5-18 RouteStarts registration rules: an arm's name is recordable, its Req
// names scopes, and a kind with an Approval or a window kind declares none (a
// route-started plan never reaches approve).
func TestRouteStarts_RegistrationRules(t *testing.T) {
	task := func(kind tasks.Kind, c tasks.Common) tasks.Definition {
		return tasks.Task(kind, tasks.TaskSpec[struct{}, struct{}]{Common: c, Run: func(*tasks.RC, struct{}) (struct{}, error) { return struct{}{}, nil }})
	}
	arm := func(c tasks.Common, name string, req rbac.Requirement) tasks.Common {
		c.Perms.RouteStarts = map[string]tasks.RouteStart{name: {Route: "POST /cases", Req: req}}
		return c
	}
	if p := problemText(task("gotham.cases", arm(validCommon(), "cases-refresh", rbac.Need("gotham:cases.edit")))); p != "" {
		t.Errorf("a well-formed arm: %s", p)
	}
	for name, c := range map[string]struct {
		d    tasks.Definition
		want string
	}{
		"bad name":      {task("gotham.cases", arm(validCommon(), "Cases Refresh", rbac.Need("gotham:cases.edit"))), "arm name"},
		"empty name":    {task("gotham.cases", arm(validCommon(), "", rbac.Need("gotham:cases.edit"))), "arm name"},
		"zero Req":      {task("gotham.cases", arm(validCommon(), "cases", rbac.Requirement{})), "must name scopes"},
		"public Req":    {task("gotham.cases", arm(validCommon(), "cases", rbac.Public)), "must name scopes"},
		"with Approval": {task("gotham.cases", arm(withApproval(writerCommon()), "cases", rbac.Need("gotham:cases.edit"))), "exclusive"},
	} {
		if p := problemText(c.d); !strings.Contains(p, c.want) {
			t.Errorf("%s: problems %q, want one naming %q", name, p, c.want)
		}
	}
}

// The definition owns its arms: a caller's later edit of the map changes nothing.
func TestRouteStarts_NoAliasing(t *testing.T) {
	c := validCommon()
	arms := map[string]tasks.RouteStart{"cases": {Route: "POST /cases", Req: rbac.Need("gotham:cases.edit")}}
	c.Perms.RouteStarts = arms
	d := tasks.Task("gotham.cases", tasks.TaskSpec[struct{}, struct{}]{Common: c, Run: func(*tasks.RC, struct{}) (struct{}, error) { return struct{}{}, nil }})
	arms["evidence"] = tasks.RouteStart{Req: rbac.Need("gotham:cases.edit")}
	if _, ok := tasks.CommonOf(d).Perms.RouteStarts["evidence"]; ok {
		t.Error("the definition's RouteStarts aliases the caller's map")
	}
}

// WithRouteStarts adds arms to a built definition without touching it, and
// records a duplicate or malformed arm as a problem on the result.
func TestRouteStarts_WithRouteStarts(t *testing.T) {
	run := func(*tasks.RC, struct{}) (struct{}, error) { return struct{}{}, nil }
	base := tasks.Task("gotham.cases", tasks.TaskSpec[struct{}, struct{}]{Common: arm0(validCommon()), Run: run})
	got := tasks.WithRouteStarts(base, map[string]tasks.RouteStart{"evidence": {Route: "POST /evidence", Req: rbac.Need("gotham:cases.edit")}})
	if p := problemText(got); p != "" {
		t.Fatalf("adding a well-formed arm: %s", p)
	}
	if arms := tasks.CommonOf(got).Perms.RouteStarts; len(arms) != 2 {
		t.Errorf("arms = %v, want the kind's own and the added one", arms)
	}
	if arms := tasks.CommonOf(base).Perms.RouteStarts; len(arms) != 1 {
		t.Errorf("the source definition changed: %v", arms)
	}
	dup := tasks.WithRouteStarts(base, map[string]tasks.RouteStart{"cases": {Req: rbac.Need("gotham:cases.edit")}})
	if p := problemText(dup); !strings.Contains(p, "declared twice") {
		t.Errorf("duplicate arm: %q, want a problem", p)
	}
	fixer := tasks.Task("gotham.cases", tasks.TaskSpec[struct{}, struct{}]{Common: withApproval(writerCommon()), Run: run})
	if p := problemText(tasks.WithRouteStarts(fixer, map[string]tasks.RouteStart{"cases": {Req: rbac.Need("gotham:cases.edit")}})); !strings.Contains(p, "exclusive") {
		t.Errorf("arm added to an Approval kind: %q, want the exclusivity problem", p)
	}
}

func arm0(c tasks.Common) tasks.Common {
	c.Perms.RouteStarts = map[string]tasks.RouteStart{"cases": {Route: "POST /cases", Req: rbac.Need("gotham:cases.edit")}}
	return c
}
