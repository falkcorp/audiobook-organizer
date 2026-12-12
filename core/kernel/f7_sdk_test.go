// file: core/kernel/f7_sdk_test.go
// guid: 2478b58b-bff9-47fb-85e9-31b344fd0697

package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"slices"
	"strings"
	"testing"

	"github.com/falkcorp/mediacore/config"
	"github.com/falkcorp/mediacore/integrations"
	"github.com/falkcorp/mediacore/integrations/ai"
	"github.com/falkcorp/mediacore/integrations/notify"
	"github.com/falkcorp/mediacore/library"
	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/secrets"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// --- P1: Manifest.Requires and Manifest.Library ---

// A malformed Requires or Library entry fails P1 for an enabled and a disabled
// module alike (the manifest stays known while the module is off), and a
// well-formed one boots: nothing counts instances or roots against it yet.
func TestCatalog_RequirementShapeIsCheckedAtP1(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		m := mod("batcave", nil).with(func(m *module.Manifest) {
			m.DefaultEnabled = enabled
			m.Requires = []module.CapabilityRequirement{{Kind: "tracker", Why: "x"}}
		})
		k, err := newK(t, testConfig(t, m))
		if k != nil || !hasKind(err, module.ProblemInvalidRegistration) || !strings.Contains(err.Error(), "Requires[0]") {
			t.Fatalf("enabled=%v: New = %v, %v; want a problem naming Requires[0]", enabled, k, err)
		}
	}
	m := mod("batcave", nil).with(func(m *module.Manifest) {
		m.Library = []library.RoleRequirement{{Role: library.RoleLibrary}}
	})
	if k, err := newK(t, testConfig(t, m)); k != nil || !strings.Contains(err.Error(), "Library[0]") {
		t.Fatalf("New = %v, %v; want a problem naming Library[0]", k, err)
	}
	ok := mod("batcave", nil).with(func(m *module.Manifest) {
		m.Requires = []module.CapabilityRequirement{{Kind: integrations.KindDownload, Required: true, Why: "imports"}}
		m.Library = []library.RoleRequirement{{Role: library.RoleLibrary, Required: true, Why: "the library"}}
	})
	mustNew(t, testConfig(t, ok))
}

// --- Importers.Integrations, AIJobs, Notify ---

type fakeF7Importers struct{ inst, jobs, rules int }

func (f *fakeF7Importers) ImportInstance(context.Context, *storage.Batch, integrations.StoredInstance) error {
	f.inst++
	return nil
}

func (f *fakeF7Importers) ImportJob(context.Context, *storage.Batch, ai.StoredJob) error {
	f.jobs++
	return nil
}

func (f *fakeF7Importers) ImportRule(context.Context, *storage.Batch, notify.Rule) error {
	f.rules++
	return nil
}

func callF7(imp module.Importers) []error {
	ctx := context.Background()
	return []error{
		imp.Integrations.ImportInstance(ctx, nil, integrations.StoredInstance{}),
		imp.AIJobs.ImportJob(ctx, nil, ai.StoredJob{}),
		imp.Notify.ImportRule(ctx, nil, notify.Rule{}),
	}
}

// The three F7 importers refuse until bound, then forward, through values a
// Cutover func took before the bind (the list is built at P2, bound at P4b).
func TestLateImporters_F7ImportersRefuseUntilBound(t *testing.T) {
	l := &lateImporters{}
	imp := l.valuesFor("gcpd")
	for i, err := range callF7(imp) {
		if !errors.Is(err, module.ErrImporterNotBound) {
			t.Errorf("call %d unbound = %v, want ErrImporterNotBound", i, err)
		}
	}
	f := &fakeF7Importers{}
	l.bindIntegrations(f, f, f)
	for i, err := range callF7(imp) {
		if err != nil {
			t.Errorf("call %d bound = %v", i, err)
		}
	}
	if f.inst != 1 || f.jobs != 1 || f.rules != 1 {
		t.Fatalf("forwarded %+v, want one of each", *f)
	}
	l.bindIntegrations(nil, f, nil)
	if errs := callF7(imp); !errors.Is(errs[0], module.ErrImporterNotBound) || errs[1] != nil || !errors.Is(errs[2], module.ErrImporterNotBound) {
		t.Fatalf("a nil argument must leave its importer unbound: %v", errs)
	}
}

// --- Importers.SecretNames, SecretValue, PassthroughValues, Lookup ---

// fakeSecretReads holds name -> value; an entry with err set is unreadable.
type fakeSecretReads struct {
	vals    map[secrets.Name]string
	cleared []secrets.Name
	bad     map[secrets.Name]error
	gets    []secrets.Name
}

func (f *fakeSecretReads) All(context.Context) iter.Seq2[secrets.Meta, error] {
	var metas []secrets.Meta
	for n := range f.vals {
		metas = append(metas, secrets.Meta{Name: n, Set: true})
	}
	for n, err := range f.bad {
		metas = append(metas, secrets.Meta{Name: n, Set: true, Err: err})
	}
	for _, n := range f.cleared {
		metas = append(metas, secrets.Meta{Name: n})
	}
	slices.SortFunc(metas, func(a, b secrets.Meta) int { return strings.Compare(string(a.Name), string(b.Name)) })
	return func(yield func(secrets.Meta, error) bool) {
		for _, m := range metas {
			if !yield(m, nil) {
				return
			}
		}
	}
}

func (f *fakeSecretReads) Get(_ context.Context, n secrets.Name) (secrets.Value, secrets.Meta, error) {
	f.gets = append(f.gets, n)
	if err, ok := f.bad[n]; ok {
		return secrets.Value{}, secrets.Meta{Name: n, Set: true, Err: err}, err
	}
	v, ok := f.vals[n]
	if !ok {
		return secrets.Value{}, secrets.Meta{Name: n}, secrets.ErrNotSet
	}
	return secrets.NewValue(v), secrets.Meta{Name: n, Set: true}, nil
}

// SecretNames lists only set names under "integrations." (an unreadable one
// included, a cleared marker not); SecretValue reads one, found false when it
// is unset or unreadable, and refuses any name outside the prefix before the
// store is asked. Both refuse until bound.
func TestLateImporters_SecretReads(t *testing.T) {
	ctx := context.Background()
	l := &lateImporters{}
	imp := l.valuesFor("gcpd")
	if _, err := imp.SecretNames(ctx); !errors.Is(err, module.ErrImporterNotBound) {
		t.Fatalf("unbound SecretNames = %v", err)
	}
	if _, _, err := imp.SecretValue(ctx, "integrations.ai.openai.api_key"); !errors.Is(err, module.ErrImporterNotBound) {
		t.Fatalf("unbound SecretValue = %v", err)
	}
	f := &fakeSecretReads{
		vals: map[secrets.Name]string{
			"integrations.ai.openai.api_key":      "sk-joker",
			"modules.gcpd.informant":              "penguin",
			"core.auth.oidc.client_secret":        "alfred",
			"integrations.download.deluge.passwd": "robin",
		},
		cleared: []secrets.Name{"integrations.notify.webhook-1.secret"},
		bad:     map[secrets.Name]error{"integrations.metadata.audible.api_key": secrets.ErrKeyUnavailable},
	}
	l.bindReads(nil, f)
	names, err := imp.SecretNames(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := []secrets.Name{"integrations.ai.openai.api_key", "integrations.download.deluge.passwd", "integrations.metadata.audible.api_key"}
	if !slices.Equal(names, want) {
		t.Fatalf("SecretNames = %v, want %v", names, want)
	}
	if v, found, err := imp.SecretValue(ctx, "integrations.ai.openai.api_key"); err != nil || !found || v != "sk-joker" {
		t.Fatalf("SecretValue(set) = %q, %v, %v", v, found, err)
	}
	for _, n := range []secrets.Name{"integrations.metadata.audible.api_key", "integrations.ai.absent.api_key"} {
		if v, found, err := imp.SecretValue(ctx, n); err != nil || found || v != "" {
			t.Errorf("SecretValue(%s) = %q, %v, %v; want not found, no error", n, v, found, err)
		}
	}
	f.gets = nil
	for _, n := range []secrets.Name{"modules.gcpd.informant", "core.auth.oidc.client_secret"} {
		if _, _, err := imp.SecretValue(ctx, n); !errors.Is(err, secrets.ErrOutOfScope) {
			t.Errorf("SecretValue(%s) = %v, want secrets.ErrOutOfScope", n, err)
		}
	}
	if len(f.gets) != 0 {
		t.Fatalf("the store was asked for %v; an out-of-scope name is refused first", f.gets)
	}
}

// PassthroughValues refuses until bound (never an empty sequence a step could
// read as "no operator values"), then yields the bound layer.
func TestLateImporters_PassthroughValues(t *testing.T) {
	l := &lateImporters{}
	imp := l.valuesFor("gcpd")
	if seq, err := imp.PassthroughValues(); !errors.Is(err, module.ErrImporterNotBound) || seq != nil {
		t.Fatalf("unbound PassthroughValues = %v, %v", seq, err)
	}
	l.bindReads(func() iter.Seq2[config.Path, config.OperatorValue] {
		return func(yield func(config.Path, config.OperatorValue) bool) {
			yield("integrations.download.deluge.url", config.OperatorValue{Value: json.RawMessage(`"http://seeder"`), Src: config.SourceEnv, By: "env DELUGE"})
		}
	}, nil)
	seq, err := imp.PassthroughValues()
	if err != nil {
		t.Fatal(err)
	}
	var got []config.Path
	for p := range seq {
		got = append(got, p)
	}
	if !slices.Equal(got, []config.Path{"integrations.download.deluge.url"}) {
		t.Fatalf("PassthroughValues yielded %v", got)
	}
	if _, err := imp.SecretNames(context.Background()); !errors.Is(err, module.ErrImporterNotBound) {
		t.Fatalf("bindReads with a nil store bound SecretNames: %v", err)
	}
}

// Lookup reads only the module's own modules.<ID> keys and refuses until bound.
func TestLateImporters_LookupIsScopedToTheModule(t *testing.T) {
	l := &lateImporters{}
	imp := l.valuesFor("gcpd")
	if _, _, err := imp.Lookup("modules.gcpd.ai.enable_ai_parsing"); !errors.Is(err, module.ErrImporterNotBound) {
		t.Fatalf("unbound Lookup = %v", err)
	}
	l.bindLookup(func(p config.Path) (config.KeyState, bool) {
		if p == "modules.gcpd.ai.enable_ai_parsing" || p == "modules.arkham.cells" || p == "core.log.level" {
			return config.KeyState{Path: p, Effective: json.RawMessage("true")}, true
		}
		return config.KeyState{}, false
	})
	ks, ok, err := imp.Lookup("modules.gcpd.ai.enable_ai_parsing")
	if err != nil || !ok || string(ks.Effective) != "true" {
		t.Fatalf("own key: %+v, %v, %v", ks, ok, err)
	}
	if _, ok, err := imp.Lookup("modules.gcpd.unregistered"); err != nil || ok {
		t.Fatalf("unregistered own key: %v, %v", ok, err)
	}
	for _, p := range []config.Path{"modules.arkham.cells", "core.log.level", "modules.gcpdx.a", "modules"} {
		if _, ok, err := imp.Lookup(p); !errors.Is(err, module.ErrLookupOutOfNamespace) || ok {
			t.Errorf("Lookup(%s) = %v, %v; want ErrLookupOutOfNamespace", p, ok, err)
		}
	}
	if _, _, err := l.valuesFor("").Lookup("modules.gcpd.ai.enable_ai_parsing"); !errors.Is(err, module.ErrLookupOutOfNamespace) {
		t.Fatalf("an importer scoped to no module read a key: %v", err)
	}
}

// Lookup applies the stored layer as P4d's Attach will: a stored row wins on a
// key no operator layer locks and on a FailClosed key, an operator lock wins
// otherwise, a secret key is left alone, and a failing read is an error, never
// the layered store's default passed off as the effective value.
func TestLateImporters_LookupAppliesTheStoredLayer(t *testing.T) {
	l := &lateImporters{}
	imp := l.valuesFor("gcpd")
	states := map[config.Path]config.KeyState{
		"modules.gcpd.free":       {Effective: json.RawMessage("true"), Source: config.SourceDefault},
		"modules.gcpd.locked":     {Effective: json.RawMessage("true"), Source: config.SourceEnv, LockedBy: "env GCPD_LOCKED"},
		"modules.gcpd.failclosed": {Effective: json.RawMessage("true"), Source: config.SourceEnv, LockedBy: "env GCPD_FC", FailClosed: true},
		"modules.gcpd.secret":     {Secret: &secrets.Meta{}},
		"modules.gcpd.unstored":   {Effective: json.RawMessage("true"), Source: config.SourceDefault},
		"modules.gcpd.broken":     {Effective: json.RawMessage("true"), Source: config.SourceDefault},
	}
	l.bindLookup(func(p config.Path) (config.KeyState, bool) {
		ks, ok := states[p]
		ks.Path = p
		return ks, ok
	})
	reads := 0
	l.bindStored(func(_ context.Context, p config.Path) (json.RawMessage, bool, error) {
		reads++
		switch p {
		case "modules.gcpd.broken":
			return nil, false, errors.New("disk on fire")
		case "modules.gcpd.unstored":
			return nil, false, nil
		}
		return json.RawMessage("false"), true, nil
	})
	for p, want := range map[config.Path]string{
		"modules.gcpd.free":       "false",
		"modules.gcpd.locked":     "true",
		"modules.gcpd.failclosed": "false",
		"modules.gcpd.unstored":   "true",
	} {
		ks, ok, err := imp.Lookup(p)
		if err != nil || !ok || string(ks.Effective) != want {
			t.Errorf("Lookup(%s) = %s, %v, %v; want %s", p, ks.Effective, ok, err, want)
		}
		if want == "false" && ks.Source != config.SourceOverride {
			t.Errorf("Lookup(%s).Source = %v, want the override layer", p, ks.Source)
		}
	}
	before := reads
	if ks, ok, err := imp.Lookup("modules.gcpd.secret"); err != nil || !ok || ks.Effective != nil || reads != before {
		t.Errorf("a secret key: %+v, %v, %v (stored reads %d)", ks, ok, err, reads-before)
	}
	if _, _, err := imp.Lookup("modules.gcpd.broken"); err == nil || !strings.Contains(err.Error(), "disk on fire") {
		t.Errorf("a failing stored read = %v, want its error", err)
	}
}

// A real boot binds PassthroughValues, SecretNames, SecretValue and Lookup at
// P4b with the config and secrets stores, as it binds OperatorSet.
func TestMigrateStorage_BindsTheF7Reads(t *testing.T) {
	h := newSwapHost(t)
	c := testConfig(t, gcpdMod(storage.ClaimReadWrite))
	c.StoragePath, c.StateDir = h.db, h.state
	c.ConfigOptions = config.Options{Environ: []string{}}
	c.StateDirDefault = h.state
	k := h.mustBoot(c)
	defer h.close(k)
	imp := k.importers().valuesFor("gcpd")
	if _, err := imp.PassthroughValues(); err != nil {
		t.Errorf("PassthroughValues after boot: %v", err)
	}
	if _, err := imp.SecretNames(t.Context()); err != nil {
		t.Errorf("SecretNames after boot: %v", err)
	}
	if _, found, err := imp.SecretValue(t.Context(), "integrations.ai.openai.api_key"); err != nil || found {
		t.Errorf("SecretValue after boot = %v, %v; want not found", found, err)
	}
	if _, ok, err := imp.Lookup("modules.gcpd.unregistered"); err != nil || ok {
		t.Errorf("Lookup after boot = %v, %v", ok, err)
	}
	// The F7 importers stay unbound: only F7-09's flip binds them.
	for i, err := range callF7(imp) {
		if !errors.Is(err, module.ErrImporterNotBound) {
			t.Errorf("F7 importer %d after boot = %v, want ErrImporterNotBound until the flip", i, err)
		}
	}
}

// --- the late-bound stager (R4) ---

type recStager struct{ starts, writes int }

func (s *recStager) StartIn(context.Context, *storage.Batch, tasks.Kind, tasks.StartRequest) (tasks.RunRef, error) {
	s.starts++
	return tasks.RunRef{ID: "run-1"}, nil
}

func (s *recStager) WriteRuns(ctx context.Context, open func() *storage.Batch, stage func(context.Context, *storage.Batch) error) error {
	s.writes++
	return stage(ctx, open())
}

// The stager refuses, staging nothing, until bound; then forwards; a nil (or
// typed nil) bind unbinds it.
func TestLateStager(t *testing.T) {
	ctx := context.Background()
	var l lateStager
	if _, err := l.StartIn(ctx, nil, "core.ai.batch-apply", tasks.StartRequest{}); !errors.Is(err, errStagerNotBound) {
		t.Fatalf("unbound StartIn = %v", err)
	}
	opened, staged := false, false
	err := l.WriteRuns(ctx, func() *storage.Batch { opened = true; return nil },
		func(context.Context, *storage.Batch) error { staged = true; return nil })
	if !errors.Is(err, errStagerNotBound) || opened || staged {
		t.Fatalf("unbound WriteRuns = %v (opened %v, staged %v); want a refusal that touches nothing", err, opened, staged)
	}
	s := &recStager{}
	l.bind(s)
	if ref, err := l.StartIn(ctx, nil, "core.ai.batch-apply", tasks.StartRequest{}); err != nil || ref.ID != "run-1" {
		t.Fatalf("bound StartIn = %+v, %v", ref, err)
	}
	if err := l.WriteRuns(ctx, func() *storage.Batch { return nil }, func(context.Context, *storage.Batch) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if s.starts != 1 || s.writes != 1 {
		t.Fatalf("forwarded %+v", *s)
	}
	var typedNil *recStager
	l.bind(typedNil)
	if _, err := l.StartIn(ctx, nil, "core.ai.batch-apply", tasks.StartRequest{}); !errors.Is(err, errStagerNotBound) {
		t.Fatalf("after a typed-nil bind StartIn = %v, want the refusal", err)
	}
}

// --- the legacy routes mirror (R5) ---

func TestIntegrationLegacyRoutes_Validate(t *testing.T) {
	ok := IntegrationLegacyRoutes{
		integrations.KindAI:       {Test: IntegrationLegacyRoute{Route: "POST /api/v1/ai/test-connection", Until: "the owner rules on the ai test"}},
		integrations.KindDownload: {Health: IntegrationLegacyRoute{Route: "GET /api/v1/deluge/status"}, Test: IntegrationLegacyRoute{Route: "POST /api/v1/deluge/test-connection"}},
	}
	if err := ok.Validate(); err != nil {
		t.Fatalf("Validate = %v", err)
	}
	if err := IntegrationLegacyRoutes(nil).Validate(); err != nil {
		t.Fatalf("nil Validate = %v", err)
	}
	for name, m := range map[string]IntegrationLegacyRoutes{
		"unknown kind":    {"tracker": {Health: IntegrationLegacyRoute{Route: "GET /x"}}},
		"no method":       {integrations.KindAI: {Test: IntegrationLegacyRoute{Route: "/api/v1/ai/test"}}},
		"bad method":      {integrations.KindAI: {Test: IntegrationLegacyRoute{Route: "FETCH /api/v1/ai/test"}}},
		"relative path":   {integrations.KindAI: {Test: IntegrationLegacyRoute{Route: "POST api/v1/ai/test"}}},
		"space in path":   {integrations.KindAI: {Test: IntegrationLegacyRoute{Route: "POST /api/v1/ai test"}}},
		"until, no route": {integrations.KindAI: {Health: IntegrationLegacyRoute{Until: "later"}}},
	} {
		if err := m.Validate(); !errors.Is(err, ErrBadLegacyRoute) {
			t.Errorf("%s: Validate = %v, want ErrBadLegacyRoute", name, err)
		}
	}
}

// The mount hands the routes to integrationhttp: the 404 documentation of a
// probe core does not serve names the app's route, on the live mount and on
// Describe's, and an empty map names none.
func TestMountIntegrationRoutes_PassesTheLegacyRoutes(t *testing.T) {
	legacy := IntegrationLegacyRoutes{
		integrations.KindAI: {Test: IntegrationLegacyRoute{Route: "POST /gotham/sage/probe"}},
	}
	const want = "ai is not served here (404), use POST /gotham/sage/probe"
	doc := func(t *testing.T, legacy IntegrationLegacyRoutes) string {
		t.Helper()
		r := newIntegRouter()
		if err := describeIntegrationRoutes(r, legacy); err != nil {
			t.Fatal(err)
		}
		d, err := r.OpenAPI("core")
		if err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(d)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if got := doc(t, legacy); !strings.Contains(got, want) {
		t.Errorf("Describe's OpenAPI does not name the legacy route %q", want)
	}
	if got := doc(t, nil); strings.Contains(got, "/gotham/sage/probe") {
		t.Error("an empty map named a route")
	}
	if opts := IntegrationLegacyRoutes(nil).options(); opts != nil {
		t.Errorf("options() of an empty map = %v, want none", opts)
	}
}
