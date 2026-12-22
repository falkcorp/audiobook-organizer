// file: internal/fixgroups/fixgroups_test.go
// guid: de43b7a0-e149-4999-b7c3-7e27b159bc1d

package fixgroups

import (
	"slices"
	"testing"
)

func TestGroups_ShapeIsSound(t *testing.T) {
	seen := map[string]GroupID{}
	ids := map[GroupID]bool{}
	for _, g := range Groups() {
		if ids[g.ID] {
			t.Errorf("group %q is listed twice", g.ID)
		}
		ids[g.ID] = true
		if g.Title == "" || g.Summary == "" {
			t.Errorf("group %q needs a Title and a Summary", g.ID)
		}
		if len(g.Defaults(true)) == 0 {
			t.Errorf("group %q fixes nothing by default", g.ID)
		}
		for _, m := range g.Members {
			if prev, ok := seen[m.Kind]; ok {
				t.Errorf("%s is in group %q and group %q", m.Kind, prev, g.ID)
			}
			seen[m.Kind] = g.ID
			if _, ok := NotFixers[m.Kind]; ok {
				t.Errorf("%s is a member of %q and in NotFixers", m.Kind, g.ID)
			}
			flags := 0
			for _, set := range []bool{m.CheckOnly, m.FixOff != "", m.NeedsInput != "", m.Held != ""} {
				if set {
					flags++
				}
			}
			if flags > 1 {
				t.Errorf("%s: CheckOnly, FixOff, NeedsInput and Held are exclusive", m.Kind)
			}
		}
	}
}

func TestDefaults_CheckRunsMoreThanFix(t *testing.T) {
	i := slices.IndexFunc(groups, func(g Group) bool { return g.ID == Duplicates })
	if i < 0 {
		t.Fatal("no duplicates group")
	}
	g := groups[i]
	fix, chk := g.Defaults(true), g.Defaults(false)
	for _, k := range fix {
		m, _ := g.Member(k)
		if m.FixOff != "" || m.NeedsInput != "" {
			t.Errorf("default fix runs %s (%+v)", k, m)
		}
	}
	if len(chk) <= len(fix) {
		t.Errorf("check runs %d members, fix %d: merges must still be previewed", len(chk), len(fix))
	}
	for _, k := range chk {
		if m, _ := g.Member(k); m.NeedsInput != "" {
			t.Errorf("default check runs %s, which needs input", k)
		}
	}
}

func TestGroups_ReturnsCopies(t *testing.T) {
	a := Groups()
	a[0].Members[0].Kind = "changed"
	if Groups()[0].Members[0].Kind == "changed" {
		t.Fatal("Groups exposes the table")
	}
}
