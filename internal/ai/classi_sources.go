// file: internal/ai/classi_sources.go
// guid: 7f0c2a51-6a3e-4d2b-9a57-2f3b8c41d0e6

package ai

import (
	"slices"
	"sync"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
)

// The two class-i AI inputs left config.Config at the F7-09 flip:
// openai_base_url is the ai/openai instance's url, and ai_endpoints are the ai
// instances. Books installs readers over the integrations Registry
// (internal/books/classi_sources.go); with none installed both are empty.
//
// TODO(F7-09 stage 4): the AI callers move onto internal/books/aicall and
// core's Router, and these readers go with internal/ai's HEAD clients.
var (
	classIMu      sync.RWMutex
	openAIBaseURL func() string
	aiEndpoints   func() []config.AIEndpoint
)

// InstallClassISources sets the openai_base_url and ai_endpoints readers and
// returns a func that puts the previous ones back.
func InstallClassISources(baseURL func() string, endpoints func() []config.AIEndpoint) (restore func()) {
	classIMu.Lock()
	prevURL, prevEps := openAIBaseURL, aiEndpoints
	openAIBaseURL, aiEndpoints = baseURL, endpoints
	classIMu.Unlock()
	return func() {
		classIMu.Lock()
		openAIBaseURL, aiEndpoints = prevURL, prevEps
		classIMu.Unlock()
	}
}

// OpenAIBaseURL is the OpenAI API base URL override, "" for the default.
func OpenAIBaseURL() string {
	classIMu.RLock()
	fn := openAIBaseURL
	classIMu.RUnlock()
	if fn == nil {
		return ""
	}
	return fn()
}

// Endpoints is the AI endpoint pool, HEAD's ai_endpoints rows.
func Endpoints() []config.AIEndpoint {
	classIMu.RLock()
	fn := aiEndpoints
	classIMu.RUnlock()
	if fn == nil {
		return nil
	}
	return fn()
}

// SetOpenAIBaseURLForTest installs url as the OpenAI base URL, keeping the
// endpoint reader, with no cleanup. Test binaries only.
func SetOpenAIBaseURLForTest(url string) {
	if !testing.Testing() {
		panic("ai.SetOpenAIBaseURLForTest called outside a test binary")
	}
	classIMu.Lock()
	prev := openAIBaseURL
	openAIBaseURL = func() string { return url }
	classIMu.Unlock()
	libroot.TakeBaselineForTest("ai.openai_base_url", func() {
		classIMu.Lock()
		openAIBaseURL = prev
		classIMu.Unlock()
	})
}

// SetEndpointsForTest installs eps as the endpoint pool, keeping the base URL
// reader, with no cleanup. Test binaries only.
func SetEndpointsForTest(eps []config.AIEndpoint) {
	if !testing.Testing() {
		panic("ai.SetEndpointsForTest called outside a test binary")
	}
	cp := slices.Clone(eps)
	classIMu.Lock()
	prev := aiEndpoints
	aiEndpoints = func() []config.AIEndpoint { return slices.Clone(cp) }
	classIMu.Unlock()
	libroot.TakeBaselineForTest("ai.endpoints", func() {
		classIMu.Lock()
		aiEndpoints = prev
		classIMu.Unlock()
	})
}
