// file: internal/config/openai_base_url.go
// guid: 42778882-4276-4be8-8b5c-bc00bda0a642

package config

import (
	"sync"
	"testing"
)

// openai_base_url left config.Config at the F7-09 flip: it is the ai/openai
// instance's url. Books installs a reader over the integrations registry
// (internal/books/classi_sources.go); with none installed it is "", which
// stands for DefaultOpenAIBaseURL. Its readers are the ones that still need
// the URL outside core's router: the egress check on embedding.base_url
// (internal/books/appconfig) and the bench commands (R16), which talk to the
// instance's host directly.
var (
	openAIBaseURLMu sync.RWMutex
	openAIBaseURL   func() string
)

// InstallOpenAIBaseURL sets the openai_base_url reader and returns a func that
// puts the previous one back.
func InstallOpenAIBaseURL(read func() string) (restore func()) {
	openAIBaseURLMu.Lock()
	prev := openAIBaseURL
	openAIBaseURL = read
	openAIBaseURLMu.Unlock()
	return func() {
		openAIBaseURLMu.Lock()
		openAIBaseURL = prev
		openAIBaseURLMu.Unlock()
	}
}

// OpenAIBaseURL is the ai/openai instance's url, "" for the default.
func OpenAIBaseURL() string {
	openAIBaseURLMu.RLock()
	fn := openAIBaseURL
	openAIBaseURLMu.RUnlock()
	if fn == nil {
		return ""
	}
	return fn()
}

// SetOpenAIBaseURLForTest installs url as the reader for the rest of t.
func SetOpenAIBaseURLForTest(t testing.TB, url string) {
	t.Helper()
	t.Cleanup(InstallOpenAIBaseURL(func() string { return url }))
}
