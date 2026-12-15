// file: internal/books/keyscope/keyscope_test.go
// guid: 04493d3a-58d5-431a-a7e1-18aacc0e40b6

package keyscope

import (
	"slices"
	"testing"

	"github.com/falkcorp/mediacore/rbac"
)

// impliesScoper is the rule over a catalog in which books:manage implies
// books:edit and books:edit implies books:view: an owner who holds only the
// implying scope holds every scope it implies, transitively.
func impliesScoper(t testing.TB) *KeyScoper {
	t.Helper()
	specs := rbac.CoreScopes()
	specs = append(specs,
		rbac.PermissionSpec{Name: "books:view", Title: "view", Description: "books view"},
		rbac.PermissionSpec{Name: "books:edit", Title: "edit", Description: "books edit", Implies: []rbac.Permission{"books:view"}},
		rbac.PermissionSpec{Name: "books:manage", Title: "manage", Description: "books manage", Implies: []rbac.Permission{"books:edit"}},
		rbac.PermissionSpec{Name: "books:reading", Title: "reading", Description: "books reading"},
	)
	cat, err := rbac.NewCatalog(specs...)
	if err != nil {
		t.Fatal(err)
	}
	k, err := NewKeyScoper([]AtomRow{
		{Name: "library.view", Scopes: []rbac.Permission{"books:view"}},
		{Name: "library.edit", Scopes: []rbac.Permission{"books:edit"}},
		{Name: "library.manage", Scopes: []rbac.Permission{"books:manage"}},
	}, cat, []rbac.Permission{"core:self", "core:metrics.read", "books:reading"})
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// TestClosure: a scope's closure holds what it implies, transitively, once
// each, and nothing that merely implies it.
func TestClosure(t *testing.T) {
	k := impliesScoper(t)
	got := k.closure([]rbac.Permission{"books:manage"})
	for _, want := range []rbac.Permission{"books:manage", "books:edit", "books:view"} {
		if !slices.Contains(got, want) {
			t.Errorf("closure(books:manage) = %v, missing %s", got, want)
		}
	}
	if len(got) != 3 {
		t.Errorf("closure(books:manage) = %v, want exactly the three scopes once each", got)
	}
	if got := k.closure([]rbac.Permission{"books:view"}); !slices.Equal(got, []rbac.Permission{"books:view"}) {
		t.Errorf("closure(books:view) = %v: a scope does not hold what implies it", got)
	}
	if got := k.closure([]rbac.Permission{"books:manage", "books:edit"}); len(got) != 3 {
		t.Errorf("closure(manage, edit) = %v, want the shared scopes once", got)
	}
}
