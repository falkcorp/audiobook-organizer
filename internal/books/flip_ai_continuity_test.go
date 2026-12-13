// file: internal/books/flip_ai_continuity_test.go
// guid: 2e9a47d1-b6c3-4f08-8d15-7a30c9e41f62

package books

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/mediacore/integrations"
	coreai "github.com/falkcorp/mediacore/integrations/ai"
)

// TestConfigCutover_AIRoutingContinuity is the oracle cell for the flip forcing
// ai_endpoints_routing on: an install HEAD ran with routing OFF in the
// openai-fallback-local chain (an OpenAI key, a local backend, local
// embeddings, enable_ai_parsing on) and a stored ai_endpoints list with no
// OpenAI or local row (one whisper server only: HEAD seeds the rows only when
// the list is absent) still has every feature HEAD's legacy path served
// answered after the flip: the scanner's filename parse (cloud first, then
// local, as the chain ran) and local embeddings. Cover vision was dark in HEAD
// with the switch off (the cover reader refused to run), so it must STAY dark:
// the flip must not start paid vision calls. The cell asks the router (core's
// router over the ai instances M6 wrote), not the rows' JSON.
func TestConfigCutover_AIRoutingContinuity(t *testing.T) {
	const blob = `{"enable_ai_parsing":true,"openai_api_key":"synthetic-continuity-key",` +
		`"ai_backend":{"llm_mode":"openai-fallback-local","embedding_mode":"local",` +
		`"local_base_url":"http://192.0.2.9:11434/v1","local_llm_model":"synthetic-chat","local_embedding_model":"synthetic-embed"},` +
		`"ai_endpoints":[{"id":"whisper-1","label":"GPU box","protocol":"whisper_server","url":"http://192.0.2.7:9000",` +
		`"priority":1,"concurrency":1,"enabled":true,"capabilities":["transcribe.batch"]}]}`
	fx := newFlipFixture(t, func(s *database.PebbleStore) {
		require.NoError(t, s.SetSetting("config_blob", blob, "json", false))
	}, "")
	var flipped config.Config
	type cands struct {
		eps []coreai.EndpointStatus
		err error
	}
	var parse, embed, vision, transcribe cands
	// The router is the kernel's, bound by the booted module: ask it while
	// the app runs.
	fx.runFlipped(t, func(c *composed) {
		flipped = config.Snapshot()
		r, caps := c.mod.aiRouter, c.mod.aiCaps
		require.NotNil(t, r, "the flipped boot bound no AI router")
		for _, q := range []struct {
			cap coreai.Capability
			out *cands
		}{{caps.FilenameParse, &parse}, {caps.EmbedText, &embed}, {caps.CoverArtVision, &vision}, {caps.TranscribeBatch, &transcribe}} {
			q.out.eps, _, q.out.err = r.Candidates(q.cap)
		}
	})

	require.True(t, flipped.AIEndpointsRouting, "routing is always on after the flip")

	ref := func(id string) integrations.Ref {
		return integrations.Ref{Kind: integrations.KindAI, Instance: integrations.InstanceID(id)}
	}

	// Served by HEAD's legacy path, answered after the flip, in the chain's order.
	require.NoError(t, parse.err)
	require.Len(t, parse.eps, 2, "filename parse lost an endpoint of the chain the legacy path ran")
	assert.Equal(t, ref(config.AIEndpointIDOpenAI), parse.eps[0].Ref, "the chain tries the cloud first")
	assert.Equal(t, ref(config.AIEndpointIDLocalLLM), parse.eps[1].Ref)

	require.NoError(t, embed.err)
	require.NotEmpty(t, embed.eps, "local embeddings have no endpoint after the flip")
	assert.Equal(t, ref(config.AIEndpointIDLocalLLM), embed.eps[0].Ref)
	assert.Equal(t, "synthetic-embed", embed.eps[0].Model)

	// Dark in HEAD with the switch off: dark after the flip.
	require.NoError(t, vision.err)
	assert.Empty(t, vision.eps, "cover vision was not served by HEAD with routing off; the flip started it")

	// The whisper row HEAD stored is still there, serving what it served.
	require.NoError(t, transcribe.err)
	require.NotEmpty(t, transcribe.eps)
	assert.Equal(t, ref("whisper-1"), transcribe.eps[0].Ref, "the stored whisper row changed")
}
