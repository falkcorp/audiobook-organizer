// file: core/kernel/integrations_boot_test.go
// guid: d61cc485-025b-45c3-810a-dc0a1aee18df

package kernel

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/falkcorp/mediacore/integrations"
	"github.com/falkcorp/mediacore/integrations/ai"
	"github.com/falkcorp/mediacore/integrations/notify"
	"github.com/falkcorp/mediacore/integrations/providerhttp"
	"github.com/falkcorp/mediacore/internal/bleveindex"
	"github.com/falkcorp/mediacore/internal/instancestore"
	"github.com/falkcorp/mediacore/library"
	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// depsRecorder is what the host module's Register saw: its Deps and the
// handle of the one AI capability it registers.
type depsRecorder struct {
	deps module.Deps
	cap  ai.Capability
}

// integrationsHost is identityHost with the tasks and integrations switches
// on and a module that records its Deps; mut edits its manifest.
func integrationsHost(t *testing.T, mut ...func(*module.Manifest)) (*swapHost, Config, *depsRecorder) {
	t.Helper()
	h, c := identityHost(t)
	rec := &depsRecorder{}
	m := c.Modules[0].(testModule)
	m.register = func(r *module.Registrar) error {
		rec.deps = r.Deps()
		rec.cap = r.AICapability(ai.CapabilitySpec{ID: "alfred.summarize", Kind: ai.KindText,
			Description: "Summarizes a case file.", DataSent: "The case file's text.", TypicalRequest: "One case file."})
		return r.Err()
	}
	for _, f := range mut {
		m = m.with(f)
	}
	c.Modules = []module.Module{m}
	c.TasksBoot, c.IntegrationsBoot = true, true
	return h, c, rec
}

// TestIntegrationsBoot_WiresTheServices: with the switch on the store claims
// the integrations owners and the index owner, P5 builds the services and the
// index engine, the module's Deps carry every F7 handle, its AI capability is
// registered in the router (a non-zero handle) and the catalog is frozen, and
// core registers the integration kinds over their native bodies.
func TestIntegrationsBoot_WiresTheServices(t *testing.T) {
	h, c, rec := integrationsHost(t)
	k := h.mustBoot(c)
	defer h.close(k)
	owners := ownerIDs(k)
	for _, o := range []storage.Owner{instancestore.Owner, providerhttp.Owner, ai.Owner, notify.Owner, library.Owner, indexOwnerID} {
		if !slices.Contains(owners, o) {
			t.Errorf("storageOwners lacks %s: %v", o, owners)
		}
	}
	if k.integ == nil || k.index == nil {
		t.Fatalf("P5 built no integrations services (%v) or index engine (%v)", k.integ, k.index)
	}
	d := rec.deps
	if d.Library == nil || d.HTTP == nil || d.Integrations == nil || d.Downloads == nil || d.AI == nil || d.Notify == nil || d.Storage.Indexes == nil {
		t.Fatalf("a module's F7 Deps are not all set: %+v", d)
	}
	if rec.cap.IsZero() {
		t.Error("Registrar.AICapability returned the zero handle with the router built")
	}
	if !k.integ.ai.HasCapability("alfred.summarize") {
		t.Error("the router's catalog lacks the module's capability")
	}
	if _, err := k.integ.ai.RegisterCapability("alfred", ai.CapabilitySpec{ID: "alfred.late", Kind: ai.KindText,
		Description: "Too late.", DataSent: "Nothing.", TypicalRequest: "None."}); err == nil {
		t.Error("the router's catalog is not frozen after P7")
	}
	kinds := registeredKinds(t, k)
	for _, want := range []tasks.Kind{integrationsHealthKind, library.TransferRecoverKind, bleveindex.RebuildKind, providerhttp.ReleaseHoldsKind, ai.BatchPollKind} {
		if !slices.Contains(kinds, want) {
			t.Errorf("core did not register %s: %v", want, kinds)
		}
	}
	var integrationRoutes, browse bool
	for ri := range k.Routes() {
		integrationRoutes = integrationRoutes || strings.HasPrefix(ri.Pattern, "/api/core/v1/integrations")
		browse = browse || strings.HasPrefix(ri.Pattern, "/api/core/v1/library/browse")
	}
	if !integrationRoutes || !browse {
		t.Errorf("routes mounted: integrations %v, library browse %v; want both", integrationRoutes, browse)
	}
}

// TestIntegrationsBoot_CutoverRepairRuns: a catalog's Repair runs once per
// boot (at the end of P4b, migrateStorage) over core's instance store, the
// secrets importer and read and the audit store; its error fails the boot, and
// without the switch it is never called.
func TestIntegrationsBoot_CutoverRepairRuns(t *testing.T) {
	calls := 0
	h, c, _ := integrationsHost(t)
	c.CutoverCatalogs = []CutoverCatalog{{Module: "alfred", Repair: func(ctx context.Context, in CutoverRepair) error {
		calls++
		if in.Instances == nil || in.NewBatch == nil || in.Secrets == nil || in.SecretValue == nil || in.Audit == nil {
			t.Errorf("a repair input is nil: %+v", in)
			return nil
		}
		if _, err := in.Instances.Load(ctx); err != nil {
			t.Errorf("the instance store does not load: %v", err)
		}
		if _, found, err := in.SecretValue(ctx, "integrations.ai.openai.api_key"); err != nil || found {
			t.Errorf("SecretValue = %v, %v; want not found", found, err)
		}
		return nil
	}}}
	h.close(h.mustBoot(c))
	if calls != 1 {
		t.Fatalf("Repair ran %d times, want once", calls)
	}

	h2, c2, _ := integrationsHost(t)
	c2.CutoverCatalogs = []CutoverCatalog{{Module: "alfred", Repair: func(context.Context, CutoverRepair) error {
		return errors.New("joker in the keyring")
	}}}
	if _, err := h2.boot(c2); err == nil || !strings.Contains(err.Error(), "joker in the keyring") || !strings.Contains(err.Error(), "module alfred: cutover repair") {
		t.Fatalf("boot with a failing repair = %v, want its error", err)
	}

	h3, c3, _ := integrationsHost(t)
	c3.IntegrationsBoot = false
	c3.CutoverCatalogs = []CutoverCatalog{{Module: "alfred", Repair: func(context.Context, CutoverRepair) error {
		t.Error("Repair ran with the switch off")
		return nil
	}}}
	h3.close(h3.mustBoot(c3))
}

// TestIntegrationsBoot_NeedsIdentityAndTasks: the switch without the identity
// boot or the tasks switch fails the boot (fail closed).
func TestIntegrationsBoot_NeedsIdentityAndTasks(t *testing.T) {
	h, c, _ := integrationsHost(t)
	c.TasksBoot = false
	if _, err := h.boot(c); !errors.Is(err, errIntegrationsBoot) {
		t.Fatalf("boot with the switch and no tasks switch = %v, want errIntegrationsBoot", err)
	}
}

// TestIntegrationsBoot_RequiredKindFailsBoot: a module requiring a kind with
// no enabled instance fails P7 with ProblemCapabilityMissing; an optional one
// does not.
func TestIntegrationsBoot_RequiredKindFailsBoot(t *testing.T) {
	h, c, _ := integrationsHost(t, func(m *module.Manifest) {
		m.Requires = []module.CapabilityRequirement{{Kind: integrations.KindDownload, Required: true, Why: "imports downloads"}}
	})
	_, err := h.boot(c)
	if err == nil || !strings.Contains(err.Error(), "no enabled download integration instance") {
		t.Fatalf("boot with a Required kind unconfigured = %v, want the capability problem", err)
	}
	h2, c2, _ := integrationsHost(t, func(m *module.Manifest) {
		m.Requires = []module.CapabilityRequirement{{Kind: integrations.KindDownload, Why: "imports downloads"}}
	})
	h2.close(h2.mustBoot(c2))
}

// TestIntegrationsBoot_OffBuildsNothing: without the switch no owner, service,
// Deps handle or kind of the flip exists.
func TestIntegrationsBoot_OffBuildsNothing(t *testing.T) {
	h, c, rec := integrationsHost(t)
	c.IntegrationsBoot = false
	k := h.mustBoot(c)
	defer h.close(k)
	if slices.Contains(ownerIDs(k), instancestore.Owner) || k.integ != nil || k.index != nil {
		t.Fatal("the switch is off and the integrations were claimed or built")
	}
	if rec.deps.AI != nil || rec.deps.Integrations != nil {
		t.Fatal("the switch is off and a module got an F7 Deps handle")
	}
	if slices.Contains(registeredKinds(t, k), integrationsHealthKind) {
		t.Fatal("the switch is off and core registered core.integrations.health")
	}
}
