// file: core/kernel/core_kinds_start_test.go
// version: 0.1.0
// guid: 3d84b7e1-6a29-4c05-9be8-5f1c7a20d946
// last-edited: 2026-11-28

package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/falkcorp/mediacore/auth"
	"github.com/falkcorp/mediacore/health/diagnostics"
	"github.com/falkcorp/mediacore/integrations/ai"
	"github.com/falkcorp/mediacore/integrations/providerhttp"
	"github.com/falkcorp/mediacore/internal/executor"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
)

// startRecorder is the three interim backends of the late-owner core kinds over
// one set of counters: what each was handed, so a refused start is told apart
// from an admitted one that ran.
type startRecorder struct {
	mu     sync.Mutex
	holds  []providerhttp.ReleaseHoldsParams
	polls  int
	export int
}

func (r *startRecorder) ReleaseHolds(_ *tasks.RC, p providerhttp.ReleaseHoldsParams) (providerhttp.ReleaseHoldsResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.holds = append(r.holds, p)
	return providerhttp.ReleaseHoldsResult{}, nil
}

func (r *startRecorder) PollBatches(*tasks.RC, ai.BatchPollParams) (ai.BatchPollResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.polls++
	return ai.BatchPollResult{}, nil
}

func (r *startRecorder) Export(*tasks.RC, diagnostics.ExportParams) (diagnostics.ExportResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.export++
	return diagnostics.ExportResult{}, nil
}

// operatorScopes are the scopes HEAD's settings.manage atom grants in core.
func operatorScopes() []rbac.Permission { return rbac.OperatorRequirement().Permissions() }

// asHolding is a signed-in session of bruce holding exactly perms (no implication,
// no admin rule), the way the executor reads a caller through taskhttp.Principal.
func asHolding(ctx context.Context, perms ...rbac.Permission) context.Context {
	return auth.WithPrincipal(ctx, &auth.Principal{Method: auth.MethodSession, Perms: mmChecker(perms),
		User: &auth.User{ID: "bruce", Username: "bruce"}})
}

func bootCoreKinds(t *testing.T) (tasks.Client, *startRecorder) {
	t.Helper()
	rec := &startRecorder{}
	c, _ := taskConfig(t)
	c.TasksBoot, c.Interim = true, InterimBackends{Holds: rec, Poll: rec, Export: rec}
	k := mustNew(t, c)
	if err := k.startTasks(t.Context()); err != nil {
		t.Fatalf("StartTasks: %v", err)
	}
	return k.TaskClient(), rec
}

func startAs(t *testing.T, cl tasks.Client, who context.Context, kind tasks.Kind, params string) error {
	t.Helper()
	req := tasks.StartRequest{Mode: tasks.ModeRequestLive}
	if params != "" {
		req.Params = json.RawMessage(params)
	}
	ref, err := cl.Start(who, kind, req)
	if err != nil {
		return err
	}
	if v := waitRun(t, cl, ref.ID); v.State != tasks.StateSucceeded {
		t.Fatalf("%s ended %s (%s)", kind, v.State, v.Reason)
	}
	return nil
}

// TestReleaseHolds_StartIsTheOperatorRequirement: HEAD's maintenance.throttle-reset
// was an operation started under the settings.manage atom, which core spells as
// the operator requirement. A person holding core:integrations.manage alone, or
// the operator set minus any one scope, is refused with no run created; the
// full set starts it and the backend sees the params of the start.
func TestReleaseHolds_StartIsTheOperatorRequirement(t *testing.T) {
	cl, rec := bootCoreKinds(t)
	refused := func(name string, held ...rbac.Permission) {
		t.Helper()
		err := startAs(t, cl, asHolding(t.Context(), held...), providerhttp.ReleaseHoldsKind, "")
		if !errors.Is(err, executor.ErrNotPermitted) {
			t.Errorf("%s: Start = %v, want ErrNotPermitted", name, err)
		}
	}
	refused("integrations.manage alone", "core:integrations.manage")
	for _, drop := range operatorScopes() {
		refused("operator set without "+string(drop), slices.DeleteFunc(slices.Clone(operatorScopes()), func(p rbac.Permission) bool { return p == drop })...)
	}
	rec.mu.Lock()
	ran := len(rec.holds)
	rec.mu.Unlock()
	if ran != 0 {
		t.Fatalf("a refused start ran the backend %d times", ran)
	}
	op := asHolding(t.Context(), operatorScopes()...)
	if err := startAs(t, cl, op, providerhttp.ReleaseHoldsKind, `{"provider":"audible"}`); err != nil {
		t.Fatalf("operator Start named audible: %v", err)
	}
	if err := startAs(t, cl, op, providerhttp.ReleaseHoldsKind, ""); err != nil {
		t.Fatalf("operator Start with no params: %v", err)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	want := []providerhttp.ReleaseHoldsParams{{Provider: "audible"}, {}}
	if !slices.Equal(rec.holds, want) {
		t.Fatalf("the backend was handed %+v, want %+v (empty = every hold, as at HEAD)", rec.holds, want)
	}
}

// TestExportKind_StartStaysOnSystemManage: HEAD's diagnostics.export op needs the
// settings.manage atom, and core:system.manage is held through no other atom
// (internal/books TestAtomTable_SystemManageIsOnlyInSettingsManage), so
// core:system.manage alone is the same set of people. Every other scope of the
// operator set without it is refused.
func TestExportKind_StartStaysOnSystemManage(t *testing.T) {
	cl, rec := bootCoreKinds(t)
	rest := slices.DeleteFunc(slices.Clone(operatorScopes()), func(p rbac.Permission) bool { return p == "core:system.manage" })
	if err := startAs(t, cl, asHolding(t.Context(), rest...), diagnostics.ExportKind, ""); !errors.Is(err, executor.ErrNotPermitted) {
		t.Errorf("the operator set without core:system.manage: Start = %v, want ErrNotPermitted", err)
	}
	rec.mu.Lock()
	ran := rec.export
	rec.mu.Unlock()
	if ran != 0 {
		t.Fatalf("a refused start ran the export %d times", ran)
	}
	if err := startAs(t, cl, asHolding(t.Context(), "core:system.manage"), diagnostics.ExportKind, ""); err != nil {
		t.Fatalf("core:system.manage alone: Start = %v, want it started", err)
	}
}

// TestBatchPoll_StartIsTheOperatorRequirementAndTheScheduleBoots: HEAD's manual
// batch poll is an operator action, so a person holding core:integrations.manage
// alone, or the operator set minus any one scope, is refused with no poll run;
// the full set starts it. The kind is scheduled, and the operator set holds
// AuthRequired scopes core's system actor cannot, so P7 boots it only because it
// carries SystemStart: bootCoreKinds failing here is that boot cell.
func TestBatchPoll_StartIsTheOperatorRequirementAndTheScheduleBoots(t *testing.T) {
	cl, rec := bootCoreKinds(t)
	refused := func(name string, held ...rbac.Permission) {
		t.Helper()
		if err := startAs(t, cl, asHolding(t.Context(), held...), ai.BatchPollKind, ""); !errors.Is(err, executor.ErrNotPermitted) {
			t.Errorf("%s: Start = %v, want ErrNotPermitted", name, err)
		}
	}
	refused("integrations.manage alone", "core:integrations.manage")
	for _, drop := range operatorScopes() {
		refused("operator set without "+string(drop), slices.DeleteFunc(slices.Clone(operatorScopes()), func(p rbac.Permission) bool { return p == drop })...)
	}
	rec.mu.Lock()
	ran := rec.polls
	rec.mu.Unlock()
	if ran != 0 {
		t.Fatalf("a refused start polled %d times", ran)
	}
	if err := startAs(t, cl, asHolding(t.Context(), operatorScopes()...), ai.BatchPollKind, ""); err != nil {
		t.Fatalf("operator Start: %v", err)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if rec.polls != 1 {
		t.Fatalf("an operator start polled %d times, want 1", rec.polls)
	}
}
