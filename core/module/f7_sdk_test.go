// file: core/module/f7_sdk_test.go
// guid: 3a481dbf-579a-4009-a7b2-888257a8fea2

package module

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/falkcorp/mediacore/integrations"
	"github.com/falkcorp/mediacore/integrations/ai"
	"github.com/falkcorp/mediacore/integrations/download"
	"github.com/falkcorp/mediacore/library"
	"github.com/falkcorp/mediacore/storage"
)

// --- Manifest.Requires and Manifest.Library (P1 shape check) ---

func TestCapabilityRequirement_Validate(t *testing.T) {
	ok := CapabilityRequirement{Kind: integrations.KindDownload, Required: true, Why: "imports finished torrents"}
	if err := ok.Validate(); err != nil {
		t.Fatalf("Validate(%+v) = %v, want nil", ok, err)
	}
	for name, c := range map[string]CapabilityRequirement{
		"unknown kind": {Kind: "tracker", Why: "x"},
		"empty kind":   {Why: "x"},
		"no why":       {Kind: integrations.KindAI},
		"blank why":    {Kind: integrations.KindAI, Why: "  \t"},
	} {
		if err := c.Validate(); !errors.Is(err, ErrBadCapabilityRequirement) {
			t.Errorf("%s: Validate = %v, want ErrBadCapabilityRequirement", name, err)
		}
	}
}

// RequirementProblems refuses a malformed entry and a kind or role listed
// twice, names the field and index, and is quiet for a manifest that lists
// neither (every in-tree manifest today).
func TestRequirementProblems(t *testing.T) {
	if p := RequirementProblems(Manifest{ID: "batcave"}); len(p) != 0 {
		t.Fatalf("empty manifest: %v", p)
	}
	good := Manifest{ID: "batcave",
		Requires: []CapabilityRequirement{
			{Kind: integrations.KindDownload, Required: true, Why: "imports"},
			{Kind: integrations.KindAI, Why: "parses filenames"},
		},
		Library: []library.RoleRequirement{{Role: library.RoleLibrary, Required: true, Why: "where books live"}},
	}
	if p := RequirementProblems(good); len(p) != 0 {
		t.Fatalf("well-formed manifest: %v", p)
	}
	bad := Manifest{ID: "batcave",
		Requires: []CapabilityRequirement{
			{Kind: integrations.KindDownload, Why: "a"},
			{Kind: "tracker", Why: "b"},
			{Kind: integrations.KindDownload, Why: "c"},
		},
		Library: []library.RoleRequirement{
			{Role: library.RoleImport, Why: "a"},
			{Role: library.RoleImport, Why: "b"},
			{Role: library.RoleLibrary},
		},
	}
	probs := RequirementProblems(bad)
	var details []string
	for _, p := range probs {
		if p.Module != "batcave" || p.Kind != ProblemInvalidRegistration {
			t.Errorf("problem %+v: want module batcave and ProblemInvalidRegistration", p)
		}
		details = append(details, p.Detail)
	}
	want := []string{"Requires[1]", "Requires[2]: kind download is listed twice", "Library[1]", "listed twice", "Library[2]"}
	all := strings.Join(details, "\n")
	for _, w := range want {
		if !strings.Contains(all, w) {
			t.Errorf("problems do not name %q:\n%s", w, all)
		}
	}
	if len(probs) != 4 {
		t.Fatalf("got %d problems, want 4:\n%s", len(probs), all)
	}
}

// --- Registrar.Adapter ---

func testAdapter(id integrations.AdapterID) integrations.Descriptor {
	return download.Adapter(integrations.Meta{ID: id, DisplayName: string(id)},
		func(context.Context, integrations.Env, integrations.InstanceConfig) (download.Client, error) {
			return nil, errors.New("never built")
		})
}

func TestRegistrar_AdapterRecordsInCallOrder(t *testing.T) {
	r := newTestRegistrar(t)
	r.Adapter(testAdapter("batcave.wayne"))
	r.Adapter(testAdapter("batcave.fox"))
	if err := r.Err(); err != nil {
		t.Fatalf("Err = %v", err)
	}
	rec := r.Close()
	var ids []integrations.AdapterID
	for _, d := range rec.Adapters {
		ids = append(ids, d.Meta().ID)
	}
	if want := []integrations.AdapterID{"batcave.wayne", "batcave.fox"}; !slices.Equal(ids, want) {
		t.Fatalf("recorded %v, want %v", ids, want)
	}
	rec.Adapters[0] = integrations.Descriptor{}
	if again := r.Close(); again.Adapters[0].Meta().ID != "batcave.wayne" {
		t.Fatal("Close returned the registrar's own slice")
	}
}

func TestRegistrar_AdapterRefusals(t *testing.T) {
	cases := map[string]struct {
		prior []integrations.Descriptor
		d     integrations.Descriptor
		want  string
	}{
		"zero descriptor":  {d: integrations.Descriptor{}, want: "adapter ID"},
		"another module":   {d: testAdapter("gotham.wayne"), want: "batcave.<name>"},
		"core prefix":      {d: testAdapter("core.wayne"), want: "app.Options.Adapters"},
		"bad name":         {d: testAdapter("batcave.Wayne"), want: "does not match"},
		"registered twice": {prior: []integrations.Descriptor{testAdapter("batcave.wayne")}, d: testAdapter("batcave.wayne"), want: "twice"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := newTestRegistrar(t)
			for _, d := range tc.prior {
				r.Adapter(d)
			}
			r.Adapter(tc.d)
			err := r.Err()
			if !errors.Is(err, ErrAdapter) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Err = %v, want ErrAdapter naming %q", err, tc.want)
			}
			if got := len(r.Close().Adapters); got != len(tc.prior) {
				t.Fatalf("recorded %d adapters, want only the %d earlier ones", got, len(tc.prior))
			}
		})
	}
}

// --- Registrar.AICapability ---

func testCapability(id string) ai.CapabilitySpec {
	return ai.CapabilitySpec{ID: id, Kind: ai.KindText, RequiredFeatures: []ai.Feature{ai.FeatureJSONSchema},
		Description: "parses a case file", DataSent: "file names", TypicalRequest: "one name"}
}

// With no router (app.Describe, every boot before F7-09's flip) a valid spec is
// recorded and the handle is the zero one.
func TestRegistrar_AICapabilityWithoutRouter(t *testing.T) {
	r := newTestRegistrar(t)
	spec := testCapability("batcave.case_parse")
	if h := r.AICapability(spec); !h.IsZero() {
		t.Fatalf("handle %+v, want the zero handle with no router", h)
	}
	if err := r.Err(); err != nil {
		t.Fatalf("Err = %v", err)
	}
	rec := r.Close()
	if len(rec.AICapabilities) != 1 || rec.AICapabilities[0].ID != "batcave.case_parse" {
		t.Fatalf("recorded %+v", rec.AICapabilities)
	}
	spec.RequiredFeatures[0] = ai.FeatureVision
	if rec.AICapabilities[0].RequiredFeatures[0] != ai.FeatureJSONSchema {
		t.Fatal("the recorded spec shares the caller's feature slice")
	}
}

// With a router the call registers there under the module's ID and returns the
// router's handle; the router's refusal is a problem and records nothing.
func TestRegistrar_AICapabilityThroughRouter(t *testing.T) {
	// The router only installs its validator on the Registry here; a zero one
	// holds it.
	router, err := ai.NewRouter(ai.RouterOptions{Registry: &integrations.Registry{}})
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}
	t.Cleanup(func() { _ = router.Close() })
	var asked []string
	r := NewRegistrar(RegistrarConfig{Context: t.Context(), Deps: Deps{Module: "batcave"},
		AI: func(mod string, s ai.CapabilitySpec) (ai.Capability, error) {
			asked = append(asked, mod+" "+s.ID)
			return router.RegisterCapability(mod, s)
		}})
	h := r.AICapability(testCapability("batcave.case_parse"))
	if h.IsZero() || h.ID() != "batcave.case_parse" {
		t.Fatalf("handle %+v, want the router's", h)
	}
	if err := r.Err(); err != nil {
		t.Fatalf("Err = %v", err)
	}
	router.FreezeCatalog()
	if h := r.AICapability(testCapability("batcave.alibi_check")); !h.IsZero() {
		t.Fatalf("handle %+v after the router refused, want zero", h)
	}
	if err := r.Err(); !errors.Is(err, ErrInvalidRegistration) || !strings.Contains(err.Error(), "batcave.alibi_check") {
		t.Fatalf("Err = %v, want the router's refusal as ErrInvalidRegistration", err)
	}
	if want := []string{"batcave batcave.case_parse", "batcave batcave.alibi_check"}; !slices.Equal(asked, want) {
		t.Fatalf("router asked %v, want %v", asked, want)
	}
	if got := r.Close().AICapabilities; len(got) != 1 || got[0].ID != "batcave.case_parse" {
		t.Fatalf("recorded %+v, want only the accepted spec", got)
	}
}

// ai.ValidateCapability's refusals and a duplicate are ProblemInvalidRegistration
// before any router is asked.
func TestRegistrar_AICapabilityRefusals(t *testing.T) {
	foreign := testCapability("gotham.case_parse")
	noText := testCapability("batcave.case_parse")
	noText.DataSent = ""
	cases := map[string]struct {
		prior []ai.CapabilitySpec
		spec  ai.CapabilitySpec
		want  string
	}{
		"another module's ID": {spec: foreign, want: "gotham.case_parse"},
		"missing text":        {spec: noText, want: "batcave.case_parse"},
		"registered twice":    {prior: []ai.CapabilitySpec{testCapability("batcave.case_parse")}, spec: testCapability("batcave.case_parse"), want: "twice"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			calls := 0
			r := NewRegistrar(RegistrarConfig{Context: t.Context(), Deps: Deps{Module: "batcave"},
				AI: func(string, ai.CapabilitySpec) (ai.Capability, error) { calls++; return ai.Capability{}, nil }})
			for _, s := range tc.prior {
				r.AICapability(s)
			}
			if h := r.AICapability(tc.spec); !h.IsZero() {
				t.Fatalf("handle %+v, want zero", h)
			}
			err := r.Err()
			if !errors.Is(err, ErrInvalidRegistration) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Err = %v, want ErrInvalidRegistration naming %q", err, tc.want)
			}
			if calls != len(tc.prior) {
				t.Fatalf("router asked %d times, want %d (never for a refused spec)", calls, len(tc.prior))
			}
		})
	}
}

// --- Registrar.DerivedIndex ---

// DerivedIndex only records, in call order and as given: P7's derivedProblems
// is the one check, so even a registration it will refuse is kept for it.
func TestRegistrar_DerivedIndexRecordsOnly(t *testing.T) {
	r := newTestRegistrar(t)
	load := func(context.Context, string, storage.Generation) (bool, error) { return true, nil }
	r.DerivedIndex("hnsw", storage.DerivedHooks{Load: load}, nil)
	r.DerivedIndex("hnsw", storage.DerivedHooks{}, nil)
	if err := r.Err(); err != nil {
		t.Fatalf("Err = %v", err)
	}
	rec := r.Close()
	if len(rec.Derived) != 2 || rec.Derived[0].Name != "hnsw" || rec.Derived[0].Hooks.Load == nil || rec.Derived[1].Hooks.Load != nil {
		t.Fatalf("recorded %+v", rec.Derived)
	}
	r.DerivedIndex("late", storage.DerivedHooks{}, nil)
	if err := r.Err(); !errors.Is(err, ErrRegistrarClosed) {
		t.Fatalf("Err after Close = %v, want ErrRegistrarClosed", err)
	}
}
