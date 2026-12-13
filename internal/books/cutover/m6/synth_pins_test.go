// file: internal/books/cutover/m6/synth_pins_test.go
// guid: c41e6b27-9d03-4f58-b2a1-6e7f30d5a984

package m6

import (
	"maps"
	"slices"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/config"
)

// legacyKeySite is one HEAD call site that reads the scalar OpenAI key: where it
// is, the lines that show its gate and the parser call it makes, and the
// capability that call is (aidispatch's call-site table: the parser method names
// the capability by its description).
type legacyKeySite struct {
	file       string
	gate       []string // the key and enable_ai_parsing gate
	call       []string // the parser calls the site makes
	capability string
}

// legacyKeySites are the sites legacyKeyCapabilities is derived from. The file
// the call is made in is not always the one that holds the gate, so a site lists
// both.
var legacyKeySites = []legacyKeySite{
	{file: "internal/server/ai_ops.go",
		gate:       []string{"newAIParser(config.AppConfig.OpenAIAPIKey, config.AppConfig.EnableAIParsing)", "handlers.AIReviewGroupsMode"},
		call:       []string{"handlers.AIReviewGroupsMode"},
		capability: "llm.author_review"},
	{file: "internal/server/handlers/ai.go",
		gate:       []string{"func AIReviewGroupsMode"},
		call:       []string{"parser.ReviewAuthorDuplicates(ctx, inputs)"},
		capability: "llm.author_review"},
	{file: "internal/server/ai_ops.go",
		gate:       []string{"newAIParser(config.AppConfig.OpenAIAPIKey, config.AppConfig.EnableAIParsing)", "handlers.AIReviewFullMode"},
		call:       []string{"handlers.AIReviewFullMode"},
		capability: "llm.author_discovery"},
	{file: "internal/server/handlers/ai.go",
		gate:       []string{"func AIReviewFullMode"},
		call:       []string{"parser.DiscoverAuthorDuplicates(ctx, inputs)"},
		capability: "llm.author_discovery"},
	// HEAD's ai-dedup-batch shell (maintenance dedup_ops.go: HasAIParsing, then
	// its own NewOpenAIParser and IsEnabled) left production in F5-18 step 4c;
	// its native kind gates the same three checks: HasAIParsing in the core,
	// then the host's AIBatchSubmitter, which is batchSubmitParser's parser
	// (config_reads.go, pinned below) only when it is enabled.
	{file: "internal/plugins/maintenance/dedup_ops.go",
		gate:       []string{"if !store.HasAIParsing()"},
		call:       []string{"env.Writer.SubmitAuthorDedupJob(ctx, sourceID, inputs)"},
		capability: "llm.author_dedup_batch"},
	{file: "internal/plugins/maintenance/deps_t6g4.go",
		gate:       []string{"sub := w.host.AIBatchSubmitter()", "if sub == nil {"},
		call:       []string{"sub.SubmitAuthorDedupJob(ctx, jobs, sourceID, inputs)"},
		capability: "llm.author_dedup_batch"},
	{file: "internal/server/task_inputs.go",
		gate:       []string{"parser, enabled := batchSubmitParser()", "if !enabled {"},
		call:       []string{"func (s *Server) AIBatchSubmitter() maintenanceplugin.AIBatchSubmitter"},
		capability: "llm.author_dedup_batch"},
	{file: "internal/server/diagnostics_ai_ops.go",
		gate:       []string{"parser, enabled := batchSubmitParser()", "if !enabled {"},
		call:       []string{"parser.UploadBatchFile(", "parser.CreateBatchWithMetadata(ctx, fileID, \"diagnostics\", nil)"},
		capability: "llm.diagnostics"},
	{file: "internal/server/config_reads.go",
		gate:       []string{"ai.NewOpenAIParser(&cfg, cfg.OpenAIAPIKey, cfg.EnableAIParsing)", "return parser, parser.IsEnabled()"},
		call:       []string{"func batchSubmitParser() (*ai.OpenAIParser, bool)"},
		capability: "llm.diagnostics"},
}

// headPoolRouted is what HEAD's endpoint pool routed with ai_endpoints_routing
// on, frozen at the flip from internal/ai's routed call sites (pool_routing.go,
// deleted with the package): filename parse, text embeddings and cover vision.
var headPoolRouted = map[string]bool{"llm.filename_parse": true, "embed.text": true, "llm.cover_art_vision": true}

// TestSynthesisedOpenAI_TicksMatchHEADsLegacySites pins what the ai/openai row M6
// synthesises is ticked with to HEAD's legacy sites, so it cannot be left
// tickless (the row health-probed with the key and served nothing: r2 m-a) or
// ticked past what HEAD served. The tick set is derived from the frozen call
// sites, then held to:
//   - the pool: no tick is a capability the pool routed, because a tick would let
//     the router send OpenAI the scan, embedding and vision calls HEAD sent only
//     where a row was ticked;
//   - HEAD's frozen registry: every tick is registered, and the synthesised row
//     carries every feature the capability requires;
//   - what the row is written with.
func TestSynthesisedOpenAI_TicksMatchHEADsLegacySites(t *testing.T) {
	derived := map[string]bool{}
	for _, s := range legacyKeySites {
		derived[s.capability] = true
	}
	if got := slices.Sorted(maps.Keys(derived)); !slices.Equal(got, slices.Sorted(slices.Values(legacyKeyCapabilities))) {
		t.Errorf("legacyKeyCapabilities %v, the sites derive %v", legacyKeyCapabilities, got)
	}
	routed := headPoolRouted
	for id := range routed {
		if !config.IsHEADAICapability(id) {
			t.Errorf("the frozen pool set names %s, which HEAD did not register", id)
		}
	}

	ticks, dropped := mapCaps(legacyKeyCapabilities)
	if len(dropped) != 0 || len(ticks) != len(legacyKeyCapabilities) {
		t.Fatalf("legacyKeyCapabilities %v maps to %v (dropped %v)", legacyKeyCapabilities, ticks, dropped)
	}
	p, ok := (&Migration{}).openAIInstance("", secretSet{}, true)
	if !ok {
		t.Fatal("the synthesised row was not proven")
	}
	rowCaps, _ := p.inst.Config.Settings["capabilities"].([]string)
	if !slices.Equal(rowCaps, ticks) {
		t.Errorf("the row is ticked %v, want %v", rowCaps, ticks)
	}
	feats, _ := p.inst.Config.Settings["features"].([]string)
	for _, id := range legacyKeyCapabilities {
		if routed[id] {
			t.Errorf("%s is routed through the pool: a tick on the synthesised row would widen what HEAD sent to OpenAI", id)
		}
		spec, ok := headCapabilitySpec(id)
		if !ok {
			t.Errorf("%s is no HEAD capability", id)
			continue
		}
		for _, f := range spec.RequiredFeatures {
			if !slices.Contains(feats, f) {
				t.Errorf("%s requires feature %q, which the synthesised row lacks (%v): it would be ticked and never selected", id, f, feats)
			}
		}
	}
	if err := endpointValidator(t).ValidateEndpoint(p.inst.Config.Settings, nil); err != nil {
		t.Errorf("core refuses the synthesised row: %v", err)
	}
}

func headCapabilitySpec(id string) (config.HEADAICapability, bool) {
	for _, s := range config.HEADAICapabilities() {
		if s.ID == id {
			return s, true
		}
	}
	return config.HEADAICapability{}, false
}
