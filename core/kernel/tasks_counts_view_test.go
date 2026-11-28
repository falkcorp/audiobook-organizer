// file: core/kernel/tasks_counts_view_test.go
// version: 1.0.0
// guid: 7e3b9d14-2c58-4f06-a1d7-5b0e8c93f264
// last-edited: 2026-11-28

package kernel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/auth"
	"github.com/falkcorp/mediacore/internal/taskhttp"
	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// holdsOnly is a checker holding exactly perms.
type holdsOnly []rbac.Permission

func (h holdsOnly) Has(p rbac.Permission) bool { return slices.Contains(h, p) }
func (h holdsOnly) Satisfies(r rbac.Requirement) bool {
	ps := r.Permissions()
	switch r.Kind() {
	case rbac.KindAllOf:
		return len(ps) > 0 && !slices.ContainsFunc(ps, func(p rbac.Permission) bool { return !h.Has(p) })
	case rbac.KindAnyOf:
		return slices.ContainsFunc(ps, h.Has)
	}
	return false
}
func (holdsOnly) Confined() bool                { return false }
func (h holdsOnly) Concrete() []rbac.Permission { return slices.Clone(h) }

// TestKernelTasks_CountsExcludeRunsOfAKindTheCallerMayNotView (F5-18 reach M2):
// GET /counts, the route the kernel's constructTasks wired, counts only the runs
// the caller may view. An imported run of a kind whose snapshot stamps a View
// the viewer does not satisfy is in the store, so the raw census counts it, and
// not in a viewer's answer; a caller who satisfies the rule sees it. Killed by
// wiring taskhttp.Deps.Counts to the run store's Counts (the raw census) instead
// of executor.VisibleCounts: the viewer's total becomes 2.
func TestKernelTasks_CountsExcludeRunsOfAKindTheCallerMayNotView(t *testing.T) {
	const retired = tasks.Kind("gotham.retired")
	const secret = rbac.Permission("gotham:secret")
	c, _ := taskConfig(t, gotham([]tasks.Kind{patrolKind}, patrol()).with(func(m *module.Manifest) {
		m.Permissions = []rbac.PermissionSpec{{Name: "gotham:patrol", Title: "Patrol"}, {Name: secret, Title: "Secret"}}
	}))
	k, err := newK(t, c)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = k.closeCore(t.Context(), time.Now().Add(defaultShutdownBudget)) }()

	// The import an app's cutover step does: two finished runs, one of the
	// registered kind and one of a kind this build has no definition for, whose
	// View rule is stamped into its snapshot.
	imp := tasks.NativeImporter(k.tasks.ks)
	at := time.Date(2026, 11, 22, 3, 0, 0, 0, time.UTC)
	run := func(id string, kind tasks.Kind) tasks.RunRecord {
		r := tasks.RunRecord{Priority: tasks.PriorityNormal}
		r.ID, r.Kind, r.State, r.Mode = tasks.RunID(id), kind, tasks.StateSucceeded, tasks.ModeLive
		r.Created, r.Started, r.Finished = at.Add(-time.Hour), at.Add(-time.Hour), at
		r.Actor = tasks.Actor{UserID: "u-robin", AuthMethod: "session"}
		return r
	}
	b := k.tasks.ks.NewIndexedBatch()
	for _, r := range []tasks.RunRecord{run("01JBATCAVE0000000000000051", patrolKind), run("01JBATCAVE0000000000000052", retired)} {
		if err := imp.Run(t.Context(), b, r); err != nil {
			_ = b.Close()
			t.Fatalf("import %s: %v", r.ID, err)
		}
	}
	if err := imp.(tasks.ViewStamper).StampView(t.Context(), b, retired, tasks.KindView{Requires: rbac.Need(secret)}); err != nil {
		_ = b.Close()
		t.Fatalf("StampView: %v", err)
	}
	if err := b.Commit(t.Context(), storage.Sync); err != nil {
		t.Fatalf("commit import: %v", err)
	}
	if raw, err := k.tasks.stores.Runs.Counts(t.Context()); err != nil || raw[tasks.StateSucceeded] != 2 {
		t.Fatalf("the store holds %v (err %v), want both imported runs (the census the route must not serve)", raw, err)
	}

	total := func(who ...rbac.Permission) int64 {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, taskhttp.BasePath+"/counts", nil)
		req = req.WithContext(auth.WithPrincipal(req.Context(), &auth.Principal{Method: auth.MethodSession, Perms: holdsOnly(who)}))
		rec := httptest.NewRecorder()
		k.tasks.server.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /counts as %v = %d %s", who, rec.Code, rec.Body)
		}
		var body struct {
			Total int64 `json:"total"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode %s: %v", rec.Body, err)
		}
		return body.Total
	}
	if got := total(rbac.Permission("core:tasks.view")); got != 1 {
		t.Errorf("a viewer without %s counted %d runs, want 1 (the run of the kind it may not view is not counted)", secret, got)
	}
	if got := total(rbac.Permission("core:tasks.view"), secret); got != 2 {
		t.Errorf("a caller holding %s counted %d runs, want 2", secret, got)
	}
}
