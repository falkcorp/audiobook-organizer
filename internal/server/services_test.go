// file: internal/server/services_test.go
// guid: a9b707f0-a8bf-408c-80ca-6476753a15ba

package server

import (
	"context"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/books/aicall"
	"github.com/falkcorp/audiobook-organizer/internal/books/aicall/aicalltest"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/dedup/unified"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	dedupplugin "github.com/falkcorp/audiobook-organizer/internal/plugins/dedup"
)

// dedupWiring is what buildDedupEngineForTest hands back: the engine the
// production wiring built. A changed ladder reaching the live engine is the
// dedup plugin's Facade UpdateHook (internal/plugins/dedup/score_hook_test.go).
type dedupWiring struct {
	engine *dedup.Engine
}

// buildDedupEngineForTest runs the production buildDedupEngine (services.go)
// over test doubles for everything it uses, then the postInit that registers
// the dedup plugin's score hook, and returns the built engine or the error.
// This exercises the EXACT wiring line the bug lived on, not a
// re-implementation of it in the test.
//
// The store is a real Pebble store (not MockStore) so the engine's rescore
// writes to real rows.
func buildDedupEngineForTest(t *testing.T, cfg *config.Config) (dedupWiring, error) {
	t.Helper()
	pebble, err := database.NewPebbleStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewPebbleStore: %v", err)
	}
	t.Cleanup(func() { _ = pebble.Close() })

	sv := &services{
		embeddingStore: database.NewEmbeddingStore(pebble.DB()),
		embedClient:    aicalltest.New(t, aicall.Options{}).Layer.Embedder("test-model", nil),
		merge:          merge.NewService(pebble),
	}
	eng, err := buildDedupEngine(pebble, cfg, sv)
	if err != nil {
		return dedupWiring{}, err
	}
	if eng == nil {
		t.Fatal("dedup engine not built: the fixture lacks an embedding store or client")
	}
	sv.dedup = eng
	// The dedup-score sink is installed by the PLUGIN (RegisterScoreHook, from
	// postInit), not by buildDedupEngine; building only the engine would test
	// a wiring that no longer exists.
	sv.dedupPlugin = dedupplugin.NewForServer(eng, pebble, sv.embeddingStore)
	if err := sv.postInit(context.Background(), nil); err != nil {
		return dedupWiring{}, err
	}
	return dedupWiring{engine: eng}, nil
}

// headOrderWithDatabase is the order the production service container (deleted
// at R3-05) resolved its 45 names, less configupdate (F3-07 deleted config.UpdateService, so 44, and filesystem and importpath since F7-09, so 42, and searchindex at the F7-09 flip; the list below holds 39), at R1-34's base (R1-15's head, fc21cd0ca) with DatabasePath set. It is
// Container.Names() unsorted, so it pins the build, start and stop order as well
// as the set. Captured by resolving that base's group-based container (the
// core, ai, scheduler and plugins groups, plus activity) with NewServer's seven
// overrides, from a checkout of the base and before any R1-34 edit, three times
// with identical output (the order is a topological sort with a lexically sorted
// ready queue, so it does not depend on the order of the list). Less filesystem
// and importpath since F7-09: the fileops browse service and the import-path
// service were deleted when import paths became books' import roots (R19). Less
// searchindex since the F7-09 flip: HEAD's Bleve index service (internal/search
// register.go) was deleted (R20) and books' module opens the core index. An earlier
// capture at b91bfec17 gave the same 45 names, so R1-15's review fixes and R1-20
// changed neither services nor overrides. Since F7-09 stage 4a: plus ailayer
// (books' AI layer, an eighth override, WithAI) and less aijobsstore, whose one
// reader (dedup's PostInit, for HEAD's aijobs verdict callback) was deleted.
// Since F7-09 stage 4b: the eventbus def (HEAD's plugin bus) is gone and
// bookevents, books' publisher, is a ninth override (WithBookEvents).
var headOrderWithDatabase = []string{
	"ailayer",
	"appversion",
	"bookevents",
	"config",
	"chromemstore",
	"llmparser",
	"metadatallmscorer",
	"olservice",
	"ophub",
	"opregistry",
	"store",
	"aiscanstore",
	"audiobook",
	"batch",
	"dashboard",
	"embeddingstore",
	"embedclient",
	"merge",
	"dedup",
	"acoustidplugin",
	"dedupplugin",
	"metadatascorer",
	"metadatastate",
	"metafetch",
	"itunes",
	"metafetchplugin",
	"metricsstore",
	"organize",
	"pebble-activitystore",
	"activitystore",
	"activity",
	"activitywriter",
	"pipelinemanager",
	"quarantine",
	"scan",
	"system",
	"work",
}

// headOrderWithoutDatabase is the same capture with DatabasePath unset: the
// four activity defs are absent (and searchindex is gone, as above). It is not headOrderWithDatabase minus those
// names, because the sort is over the remaining graph.
var headOrderWithoutDatabase = []string{
	"ailayer",
	"appversion",
	"bookevents",
	"config",
	"chromemstore",
	"llmparser",
	"metadatallmscorer",
	"olservice",
	"ophub",
	"opregistry",
	"store",
	"aiscanstore",
	"audiobook",
	"batch",
	"dashboard",
	"embeddingstore",
	"embedclient",
	"merge",
	"dedup",
	"acoustidplugin",
	"dedupplugin",
	"metadatascorer",
	"metadatastate",
	"metafetch",
	"itunes",
	"metafetchplugin",
	"metricsstore",
	"organize",
	"pipelinemanager",
	"quarantine",
	"scan",
	"system",
	"work",
}

// TestServices_LifecycleOrder pins buildServices to the container it replaced:
// it builds in the order the container resolved (headOrderWithDatabase and
// headOrderWithoutDatabase, less the eight values NewServer handed it as
// Overrides and the pebble-activitystore step that OpenStore folded into the
// activity store's), runs PostInit for the five services that had one, and
// starts and stops the five that start or stop, in that same order (Stop in
// reverse). The build order is read from the start-time extender, which
// NewServer passes through (WithStartExtender).
func TestServices_LifecycleOrder(t *testing.T) {
	overrides := []string{"ailayer", "appversion", "bookevents", "config", "ophub", "opregistry", "store", "pebble-activitystore"}
	for _, tc := range []struct {
		name            string
		databasePathSet bool
		head            []string
		lifecycle       []string
	}{
		{"database path set", true, headOrderWithDatabase, []string{"opregistry", "dedup", "itunes", "metafetchplugin", "activitywriter"}},
		{"database path unset", false, headOrderWithoutDatabase, []string{"opregistry", "dedup", "itunes", "metafetchplugin"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			pebble, err := database.NewPebbleStore(filepath.Join(dir, "gotham.pebble"))
			if err != nil {
				t.Fatalf("NewPebbleStore: %v", err)
			}
			t.Cleanup(func() { _ = pebble.Close() })
			cfg := &config.Config{}
			if tc.databasePathSet {
				cfg.DatabasePath = filepath.Join(dir, "gotham.pebble")
			}
			ops, err := opsregistry.NewService(pebble, nil, opsregistry.NewEventHub())
			if err != nil {
				t.Fatalf("ops registry: %v", err)
			}
			var steps []string
			sv, err := buildServices(serviceInputs{
				store:  pebble,
				cfg:    cfg,
				layer:  aicalltest.New(t, aicall.Options{}).Layer,
				ops:    ops,
				extend: func(step string) { steps = append(steps, step) },
			})
			if err != nil {
				t.Fatalf("buildServices: %v", err)
			}
			t.Cleanup(func() { _ = sv.dedup.Stop(context.Background()) })

			var wantBuild []string
			for _, name := range tc.head {
				if !slices.Contains(overrides, name) {
					wantBuild = append(wantBuild, "service build "+name)
				}
			}
			if !slices.Equal(steps, wantBuild) {
				t.Errorf("buildServices builds, in order,\n  %q\nwant the container's\n  %q", steps, wantBuild)
			}

			steps = nil
			if err := sv.postInit(context.Background(), func(step string) { steps = append(steps, step) }); err != nil {
				t.Fatalf("postInit: %v", err)
			}
			wantPostInit := []string{"service postinit audiobook", "service postinit dedup", "service postinit dedupplugin", "service postinit metafetch", "service postinit scan"}
			if !slices.Equal(steps, wantPostInit) {
				t.Errorf("postInit runs\n  %q\nwant\n  %q", steps, wantPostInit)
			}

			var names []string
			for _, st := range sv.lifecycle.steps {
				names = append(names, st.name)
			}
			if !slices.Equal(names, tc.lifecycle) {
				t.Errorf("the lifecycle lists\n  %q\nwant the container's Starters and Stoppers in its order\n  %q", names, tc.lifecycle)
			}
		})
	}
}

// TestServiceLifecycle_StartRollsBackAndStopRunsInReverse pins what the
// container's Start and Stop did: Start runs in order and, on a failure, stops
// the services it started in reverse and names the one that failed; Stop runs
// in reverse over every service that stops, started or not, goes on past a
// failure and returns the first; each runs once.
func TestServiceLifecycle_StartRollsBackAndStopRunsInReverse(t *testing.T) {
	var got []string
	rec := func(what string, err error) func(context.Context) error {
		return func(context.Context) error { got = append(got, what); return err }
	}
	boom := context.DeadlineExceeded
	l := &serviceLifecycle{steps: []serviceStep{
		{name: "alfred", start: rec("start alfred", nil), stop: rec("stop alfred", nil)},
		{name: "barbara", stop: rec("stop barbara", boom)},
		{name: "dick", start: rec("start dick", boom), stop: rec("stop dick", nil)},
	}}
	err := l.start(context.Background())
	if err == nil || !strings.Contains(err.Error(), "start dick") {
		t.Fatalf("start error = %v, want one naming dick", err)
	}
	if want := []string{"start alfred", "start dick", "stop alfred"}; !slices.Equal(got, want) {
		t.Fatalf("a failed start ran %q, want %q", got, want)
	}

	got = nil
	err = l.stop(context.Background())
	if err == nil || !strings.Contains(err.Error(), "stop barbara") {
		t.Fatalf("stop error = %v, want the first failure, barbara's", err)
	}
	if want := []string{"stop dick", "stop barbara", "stop alfred"}; !slices.Equal(got, want) {
		t.Fatalf("stop ran %q, want %q", got, want)
	}
	got = nil
	if err := l.stop(context.Background()); err != nil || len(got) != 0 {
		t.Fatalf("a second stop ran %q (err %v); it must run once", got, err)
	}
}

// dedupWiringConfig is a Config that carries the given persisted dedup.signals block.
func dedupWiringConfig(sigs config.DedupSignalConfig) *config.Config {
	cfg := &config.Config{}
	cfg.AIBackend.EmbeddingMode = config.AIBackendModeOpenAI
	cfg.Dedup.Signals = sigs
	return cfg
}

// TestRegistryWire_DedupEngineScoresOnPersistedSignals is the inverse of the
// probe that proved the bug (TestPROBE_E4_ConfiguredBandThresholdsAreInert):
// with dedup.signals.band_certain_min persisted at 99.9 — not the 97 default —
// the engine buildServices builds has 99.9 as its effective
// BandCertainMin, and its whole effective config equals what
// config.DedupSignalConfig.ScoreConfig derives from those same settings.
//
// Mutation check: delete the ScoreConfig() / scoreCfg hand-off in
// services.go's buildDedupEngine (pass unified.DefaultScoreConfig() instead)
// and the engine reads 97 here.
func TestServices_DedupEngineScoresOnPersistedSignals(t *testing.T) {
	sigs := config.DedupSignalConfig{
		BandCertainMin: 99.9,
		BandHighMin:    93.0,
		BandMediumMin:  80.0,
		BandReviewMin:  65.0,
		Confidence: map[string]config.DedupKindConfidence{
			string(unified.SigEmbedMedium): {MinConfidence: 0.72, MaxConfidence: 0.83},
		},
	}
	w, err := buildDedupEngineForTest(t, dedupWiringConfig(sigs))
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	want, err := sigs.ScoreConfig()
	if err != nil {
		t.Fatalf("ScoreConfig: %v", err)
	}
	got := w.engine.ScoreConfig()
	if got.BandCertainMin != 99.9 {
		t.Fatalf("engine band_certain_min = %.2f; the persisted 99.9 did not reach the engine", got.BandCertainMin)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("engine effective score config != loaded from persisted settings\n got:  %+v\n want: %+v", got, want)
	}
}

// TestRegistryWire_DedupEngineRefusesInvalidSignals: an invalid persisted
// band ladder fails the services' build — and so server startup — with an
// error naming dedup.signals, instead of the engine quietly coming up on the
// compiled-in defaults.
func TestServices_DedupEngineRefusesInvalidSignals(t *testing.T) {
	sigs := config.DedupSignalConfig{BandCertainMin: 50.0} // below the 90 HIGH floor
	w, err := buildDedupEngineForTest(t, dedupWiringConfig(sigs))
	if err == nil {
		t.Fatalf("expected Build to fail on an invalid dedup.signals ladder; got engine with certain=%.2f",
			w.engine.ScoreConfig().BandCertainMin)
	}
	for _, want := range []string{"dedup.signals", "band_certain_min", "PUT /api/v1/config", "persisted"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("startup error must contain %q so the operator knows WHAT is wrong and WHERE it lives (the persisted blob, not just config.yaml); got: %v", want, err)
		}
	}
}
