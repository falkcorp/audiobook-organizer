// file: internal/books/integrations_flip_test.go
// guid: c99b3acf-2448-409f-8962-0916d3a12c66

package books

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"slices"
	"strings"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/books/cutover"
	"github.com/falkcorp/audiobook-organizer/internal/books/cutover/m6"
	"github.com/falkcorp/audiobook-organizer/internal/books/flipshape"
	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	"github.com/falkcorp/mediacore/app"
	coreconfig "github.com/falkcorp/mediacore/config"
	"github.com/falkcorp/mediacore/integrations"
	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/datamigrate"
)

func dataIDsOf(ds []datamigrate.DataMigration) []string {
	out := make([]string, len(ds))
	for i, d := range ds {
		out[i] = d.ID
	}
	return out
}

// TestIntegrationsFlip_OnForGood: the integrations predicate is on, the
// manifest asks for the integrations flip, books.level-4 follows books.level-3
// at the next version and raises Spec.Level to 4, M6 is the last data step
// behind books.level-4 and M5, and M8 runs after it.
func TestIntegrationsFlip_OnForGood(t *testing.T) {
	if !integrationsFlipOn() {
		t.Fatal("the integrations predicate is off: the F7-09 flip turns it on")
	}
	if flipShapeOptions().Integrations == nil {
		t.Fatal("flipShapeOptions does not ask for the integrations flip")
	}
	man := flipOn().Manifest()
	lvl4, ok := versionOf(man.Storage.Migrations, flipshape.BooksIntegrationsLevelStepID)
	if !ok {
		t.Fatalf("no %s in the manifest", flipshape.BooksIntegrationsLevelStepID)
	}
	if lvl4.Version != booksLevelStepVersion+3 || lvl4.RaisesLevel != flipshape.BooksIntegrationsLevel || man.Storage.Level != flipshape.BooksIntegrationsLevel {
		t.Errorf("level-4 = %+v, Spec.Level %d; want version %d raising to %d", lvl4, man.Storage.Level, booksLevelStepVersion+3, flipshape.BooksIntegrationsLevel)
	}
	data := man.Cutover(shapeImporters())
	// The activity rewrite registers after the list's data steps
	// (cutover.Flip.InPlace), so M6 is the last Cutover one.
	i := slices.IndexFunc(data, func(d datamigrate.DataMigration) bool { return d.ID == flipshape.IntegrationsCutoverID })
	if i < 0 || i != len(data)-2 || data[len(data)-1].ID != flipshape.TasksActivityRewriteID {
		t.Fatalf("Manifest.Cutover = %v, want M6 last before the activity rewrite", dataIDsOf(data))
	}
	m6 := data[i]
	if m6.ID != flipshape.IntegrationsCutoverID || m6.RaisesLevel != flipshape.BooksIntegrationsLevel ||
		!slices.Contains(m6.After, flipshape.BooksLevelStepRef(booksLevelStepVersion+3)) ||
		!slices.Contains(m6.After, storage.StepRef{Owner: flipshape.BooksOwner, DataMigration: flipshape.LogCutoverID}) {
		t.Errorf("the last cutover step = %s raising %d after %v; want M6 behind %s and M5", m6.ID, m6.RaisesLevel, m6.After, flipshape.BooksIntegrationsLevelStepID)
	}
	if man.Rewrite == nil || !slices.Contains(man.Rewrite.After, storage.StepRef{Owner: flipshape.BooksOwner, DataMigration: flipshape.IntegrationsCutoverID}) {
		t.Errorf("M8 does not run after M6: %+v", man.Rewrite)
	}
	if spec := StandaloneSpec(man.Storage); spec.Level != flipshape.BooksIntegrationsLevel {
		t.Errorf("StandaloneSpec level = %d, want %d", spec.Level, flipshape.BooksIntegrationsLevel)
	}
}

// TestFlipShapeOptionsAt_ModelsTheTasksBuild: the level-3 build's shape is the
// tasks flip without the integrations flip (the build F7 must keep out), and
// the shipped build's is flipShapeOptions.
func TestFlipShapeOptionsAt_ModelsTheTasksBuild(t *testing.T) {
	l3 := flipShapeOptionsAt(flipshape.BooksTasksLevel)
	if l3.Identity == nil || l3.Tasks == nil || l3.Integrations != nil {
		t.Errorf("level 3: identity %v tasks %v integrations %v; want the first two only", l3.Identity != nil, l3.Tasks != nil, l3.Integrations != nil)
	}
	if got := cutover.NewFlipShape(l3).Spec(storage.Spec{}).Level; got != flipshape.BooksTasksLevel {
		t.Errorf("level 3 shape declares level %d", got)
	}
	if got := cutover.NewFlipShape(flipShapeOptions()).Spec(storage.Spec{}).Level; got != flipshape.BooksIntegrationsLevel {
		t.Errorf("the shipped shape declares level %d", got)
	}
}

// TestDeclareIntegrations_WiresTheCredentialsRepair: books' cutover catalog
// carries the credentials repair, so the kernel runs it at the end of P4b.
func TestDeclareIntegrations_WiresTheCredentialsRepair(t *testing.T) {
	var ao app.Options
	if err := declareIntegrations(&ao, nil); err != nil {
		t.Fatal(err)
	}
	if len(ao.CutoverCatalogs) != 1 || ao.CutoverCatalogs[0].Repair == nil {
		t.Fatalf("CutoverCatalogs = %+v, want books' with its Repair", ao.CutoverCatalogs)
	}
	// The repair refuses incomplete inputs (m6.RepairConfig's check) rather
	// than reading nothing.
	if err := ao.CutoverCatalogs[0].Repair(t.Context(), app.CutoverRepair{}); err == nil {
		t.Error("the repair accepted empty inputs")
	}
}

// TestDeclareIntegrations_DeclaresTheExclusionMarker: core's library browse
// route marks a folder excluded by the scanner's own marker (R33).
func TestDeclareIntegrations_DeclaresTheExclusionMarker(t *testing.T) {
	var ao app.Options
	if err := declareIntegrations(&ao, nil); err != nil {
		t.Fatal(err)
	}
	if len(ao.LibraryExclusionMarkers) != 1 || ao.LibraryExclusionMarkers[0] != roots.ExclusionMarker {
		t.Fatalf("LibraryExclusionMarkers = %v, want [%s]", ao.LibraryExclusionMarkers, roots.ExclusionMarker)
	}
}

// TestIntegrationsCutoverConfig_EnableAIParsing: M6's enable_ai_parsing is the
// effective modules.books.ai.enable_ai_parsing (Importers.Lookup, which applies
// the stored layer M2 wrote), HEAD's default true for an unregistered key, and
// an error while the read is unbound or the value is not a boolean.
func TestIntegrationsCutoverConfig_EnableAIParsing(t *testing.T) {
	ctx := t.Context()
	at := func(ks coreconfig.KeyState, ok bool, err error) (bool, error) {
		return enableAIParsingAt(func(p coreconfig.Path) (coreconfig.KeyState, bool, error) {
			if p != gateEnableAIParsing {
				t.Errorf("Lookup(%s), want %s", p, gateEnableAIParsing)
			}
			return ks, ok, err
		})(ctx)
	}
	if on, err := at(coreconfig.KeyState{Effective: json.RawMessage("false")}, true, nil); err != nil || on {
		t.Errorf("stored false = %v, %v", on, err)
	}
	if on, err := at(coreconfig.KeyState{Effective: json.RawMessage("true")}, true, nil); err != nil || !on {
		t.Errorf("true = %v, %v", on, err)
	}
	if on, err := at(coreconfig.KeyState{}, false, nil); err != nil || !on {
		t.Errorf("unregistered = %v, %v; want HEAD's default true", on, err)
	}
	if _, err := at(coreconfig.KeyState{}, false, module.ErrImporterNotBound); !errors.Is(err, module.ErrImporterNotBound) {
		t.Errorf("unbound = %v", err)
	}
	if _, err := at(coreconfig.KeyState{Effective: json.RawMessage(`"yes"`)}, true, nil); err == nil {
		t.Error("a non-boolean value was accepted")
	}
	if _, err := enableAIParsingAt(nil)(ctx); !errors.Is(err, module.ErrImporterNotBound) {
		t.Errorf("a nil Lookup = %v", err)
	}
}

// TestIntegrationsCutoverConfig_GoogleBooksLimits (F7-09 R32): M6's Google
// Books limits are the effective modules.books.metadata.google_books_* values
// M2 wrote (Importers.Lookup), zero for an unset one, and an error while the
// read is unbound or a value is not an integer.
func TestIntegrationsCutoverConfig_GoogleBooksLimits(t *testing.T) {
	ctx := t.Context()
	stored := map[coreconfig.Path]string{
		"modules.books.metadata.google_books_daily_limit":            "5000",
		"modules.books.metadata.google_books_background_daily_limit": "4000",
	}
	var asked []coreconfig.Path
	got, err := googleBooksLimitsAt(func(p coreconfig.Path) (coreconfig.KeyState, bool, error) {
		asked = append(asked, p)
		v, ok := stored[p]
		if !ok {
			return coreconfig.KeyState{}, true, nil
		}
		return coreconfig.KeyState{Effective: json.RawMessage(v)}, true, nil
	})(ctx)
	if err != nil || got != (m6.GoogleBooksLimits{Daily: 5000, Background: 4000}) {
		t.Errorf("limits = %+v, %v; want 5000/4000 and an unset fallback", got, err)
	}
	want := []coreconfig.Path{
		"modules.books.metadata.google_books_daily_limit",
		"modules.books.metadata.google_books_background_daily_limit",
		"modules.books.metadata.google_books_fallback_daily_limit",
	}
	if !slices.Equal(asked, want) {
		t.Errorf("read %v, want %v", asked, want)
	}
	// The paths are the books schema's metadata section's members.
	raw, err := json.Marshal(metadataSettings{})
	if err != nil {
		t.Fatal(err)
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(raw, &members); err != nil {
		t.Fatal(err)
	}
	for _, p := range want {
		if _, ok := members[strings.TrimPrefix(string(p), "modules.books.metadata.")]; !ok {
			t.Errorf("%s is not a member of books' metadata settings", p)
		}
	}
	if _, err := googleBooksLimitsAt(func(coreconfig.Path) (coreconfig.KeyState, bool, error) {
		return coreconfig.KeyState{}, false, module.ErrImporterNotBound
	})(ctx); !errors.Is(err, module.ErrImporterNotBound) {
		t.Errorf("unbound = %v", err)
	}
	if _, err := googleBooksLimitsAt(func(coreconfig.Path) (coreconfig.KeyState, bool, error) {
		return coreconfig.KeyState{Effective: json.RawMessage(`"many"`)}, true, nil
	})(ctx); err == nil {
		t.Error("a non-integer value was accepted")
	}
	if _, err := googleBooksLimitsAt(nil)(ctx); !errors.Is(err, module.ErrImporterNotBound) {
		t.Errorf("a nil Lookup = %v", err)
	}
}

// TestIntegrationsCutoverConfig_EffectiveReadsTheOperatorLayerOnce: M6's
// Effective reads Importers.PassthroughValues at its first call, never at
// construction (the manifest builds it at P2, before P4b binds the read), keeps
// that snapshot, and retries a read that failed.
func TestIntegrationsCutoverConfig_EffectiveReadsTheOperatorLayerOnce(t *testing.T) {
	reads := 0
	bound := false
	o := &operatorOverlay{values: func() (iter.Seq2[coreconfig.Path, coreconfig.OperatorValue], error) {
		reads++
		if !bound {
			return nil, module.ErrImporterNotBound
		}
		return func(yield func(coreconfig.Path, coreconfig.OperatorValue) bool) {
			yield("integrations.download.deluge.url", coreconfig.OperatorValue{Value: json.RawMessage(`"http://seeder.gotham:8112"`), By: "env"})
		}, nil
	}}
	deluge := integrations.Ref{Kind: integrations.KindDownload, Instance: "deluge"}
	if reads != 0 {
		t.Fatal("the overlay read the operator layer at construction")
	}
	if _, err := o.effective(t.Context(), deluge); !errors.Is(err, module.ErrImporterNotBound) {
		t.Fatalf("unbound = %v", err)
	}
	bound = true
	for range 2 {
		got, err := o.effective(t.Context(), deluge)
		if err != nil || !strings.Contains(got["url"], "seeder.gotham") {
			t.Fatalf("effective(deluge) = %v, %v", got, err)
		}
	}
	if reads != 2 {
		t.Errorf("the operator layer was read %d times, want 2 (one failed, one kept)", reads)
	}
	if _, err := (&operatorOverlay{}).effective(context.Background(), deluge); !errors.Is(err, module.ErrImporterNotBound) {
		t.Errorf("no read at all = %v", err)
	}
}
