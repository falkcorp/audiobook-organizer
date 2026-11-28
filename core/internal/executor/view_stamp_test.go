// file: core/internal/executor/view_stamp_test.go
// version: 1.0.0
// guid: 4c7e2b95-1d08-4a63-b5f9-0e3a8d6c2f71
// last-edited: 2026-11-28

package executor

import (
	"errors"
	"testing"

	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// stampView records v for kind through the native importer, as an app's
// cutover does, and commits it.
func stampView(t testing.TB, h *harness, kind tasks.Kind, v tasks.KindView) error {
	t.Helper()
	st, ok := tasks.NativeImporter(h.ks).(tasks.ViewStamper)
	if !ok {
		t.Fatal("the native importer cannot record a kind's View rule")
	}
	b := h.ks.NewIndexedBatch()
	if err := st.StampView(t.Context(), b, kind, v); err != nil {
		_ = b.Close()
		return err
	}
	if err := b.Commit(t.Context(), storage.Sync); err != nil {
		t.Fatalf("commit stamp: %v", err)
	}
	return nil
}

// TestStampView_ImportedKindIsReadUnderTheStampedRule: a kind the build has no
// definition for, whose runs an import carried over, is read under exactly the
// rule the import stamped, and under none (closed) when nothing was stamped.
func TestStampView_ImportedKindIsReadUnderTheStampedRule(t *testing.T) {
	cells := []struct {
		name   string
		stamp  *tasks.KindView // nil: nothing stamped
		viewer bool
		admin  bool
	}{
		{"unrestricted", &tasks.KindView{}, true, true},
		{"requires a scope the viewer lacks", &tasks.KindView{Requires: rbac.Need(scopeSettings)}, false, true},
		{"any of two scopes, the admin holds one", &tasks.KindView{Requires: rbac.AnyOf(scopeSettings, "gotham:other")}, false, true},
		{"nothing stamped", nil, false, false},
	}
	for _, c := range cells {
		t.Run(c.name, func(t *testing.T) {
			h := reachHarness(t, nil)
			const kind = tasks.Kind("books.retired.batcave")
			if c.stamp != nil {
				if err := stampView(t, h, kind, *c.stamp); err != nil {
					t.Fatal(err)
				}
			}
			importRuns(t, h, []tasks.RunRecord{doneRun("stamped-1", kind, tasks.StateSucceeded)})
			for _, who := range []struct {
				name string
				want bool
			}{{"viewer", c.viewer}, {"admin", c.admin}} {
				ctx := viewerCtx()
				if who.name == "admin" {
					ctx = adminCtx()
				}
				_, err := h.x.Get(ctx, "stamped-1")
				if (err == nil) != who.want {
					t.Errorf("%s Get = %v, want visible=%v", who.name, err, who.want)
				}
			}
		})
	}
}

// TestStampView_UnrestrictedKindStillNeedsTheTaskViewFloor: the unrestricted
// stamp (what M4 records for a non-Repairs kind) is core's default View, which
// is core:tasks.view (library.view carries it, books' atom table), not "anyone"
// and not "any signed-in caller". A principal with other scopes but not that
// one gets not-found, as at HEAD, where library.view was the route floor. Killed
// by the default arm answering true. (That M4 records the default, not Public
// or AnyAuthenticated, is books' cell: TestImportedKindView_OtherKindsTakeTheDefault.)
func TestStampView_UnrestrictedKindStillNeedsTheTaskViewFloor(t *testing.T) {
	const kind = tasks.Kind("books.retired.batcave")
	noFloor := asUser("selina", scopeSettings)
	for _, c := range []struct {
		name  string
		stamp tasks.KindView
		want  bool
	}{
		{"default", tasks.KindView{}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := reachHarness(t, nil)
			if err := stampView(t, h, kind, c.stamp); err != nil {
				t.Fatal(err)
			}
			importRuns(t, h, []tasks.RunRecord{doneRun("floor-1", kind, tasks.StateSucceeded)})
			if _, err := h.x.Get(noFloor, "floor-1"); (err == nil) != c.want {
				t.Errorf("a caller without core:tasks.view: Get = %v, want visible=%v", err, c.want)
			}
			if _, err := h.x.Get(viewerCtx(), "floor-1"); err != nil {
				t.Errorf("a caller holding core:tasks.view: Get = %v, want visible", err)
			}
		})
	}
}

// TestStampView_RefusesARequirementTheSnapshotCannotCarry: a requirement the
// snapshot would record as "nobody" is an error, not a silent close.
func TestStampView_RefusesARequirementTheSnapshotCannotCarry(t *testing.T) {
	h := reachHarness(t, nil)
	err := stampView(t, h, "books.retired.batcave", tasks.KindView{Requires: rbac.LegacyAtom("library.view")})
	if !errors.Is(err, tasks.ErrViewNotRecordable) {
		t.Fatalf("StampView of a legacy atom = %v; want ErrViewNotRecordable", err)
	}
}

// TestStampView_RefusesARequirementThatRestrictsNoOne (N1): rbac.Public and
// rbac.AnyAuthenticated are errors, not records, and nothing is written, so the
// kind stays closed rather than opening to callers the replaced gate refused.
func TestStampView_RefusesARequirementThatRestrictsNoOne(t *testing.T) {
	for _, c := range []struct {
		name string
		req  rbac.Requirement
	}{{"public", rbac.Public}, {"any authenticated", rbac.AnyAuthenticated}} {
		t.Run(c.name, func(t *testing.T) {
			h := reachHarness(t, nil)
			const kind = tasks.Kind("books.retired.batcave")
			if err := stampView(t, h, kind, tasks.KindView{Requires: c.req}); !errors.Is(err, tasks.ErrViewTooWide) {
				t.Fatalf("StampView of %s = %v; want ErrViewTooWide", c.name, err)
			}
			importRuns(t, h, []tasks.RunRecord{doneRun("wide-1", kind, tasks.StateSucceeded)})
			if _, err := h.x.Get(viewerCtx(), "wide-1"); !errors.Is(err, tasks.ErrRunNotFound) {
				t.Errorf("after the refused stamp a viewer's Get = %v, want ErrRunNotFound (nothing was recorded)", err)
			}
		})
	}
}
