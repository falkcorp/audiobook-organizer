// file: internal/metadata/source_config.go
// guid: de8cfa29-f920-44ce-8b68-6bece1e0f32b

package metadata

import (
	"slices"
	"sync"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
)

// metadata_sources left config.Config at the F7-09 flip: the sources are the
// metadata/<id> integration instances. Books installs a reader over the
// integrations Registry (internal/books/classi_sources.go); with none
// installed there are no sources.
//
// TODO(F7-09 stage 4): metafetch's source walk moves onto the books metadata
// chain (internal/books/adapters/metadata), which reads each instance's
// credentials through its adapter, and this reader goes. Until then the rows
// carry no credentials: the instance secrets are core's.
var (
	sourcesMu sync.RWMutex
	sourcesFn func() []config.MetadataSource
)

// InstallSources sets the metadata-source reader and returns a func that puts
// the previous one back.
func InstallSources(fn func() []config.MetadataSource) (restore func()) {
	sourcesMu.Lock()
	prev := sourcesFn
	sourcesFn = fn
	sourcesMu.Unlock()
	return func() {
		sourcesMu.Lock()
		sourcesFn = prev
		sourcesMu.Unlock()
	}
}

// Sources returns the configured metadata sources (HEAD's metadata_sources
// rows), nil when none are installed. The slice is the caller's.
func Sources() []config.MetadataSource {
	sourcesMu.RLock()
	fn := sourcesFn
	sourcesMu.RUnlock()
	if fn == nil {
		return nil
	}
	return fn()
}

// resolveBaseURL returns the configured BaseURL override for the given
// metadata provider ID (the instance's base_url setting), falling back to
// fallback when unset.
func resolveBaseURL(providerID, fallback string) string {
	for _, s := range Sources() {
		if s.ID == providerID && s.BaseURL != "" {
			return s.BaseURL
		}
	}
	return fallback
}

// SetSourcesForTest installs sources as the metadata sources with no cleanup.
// Test binaries only.
func SetSourcesForTest(sources []config.MetadataSource) {
	if !testing.Testing() {
		panic("metadata.SetSourcesForTest called outside a test binary")
	}
	cp := slices.Clone(sources)
	libroot.TakeBaselineForTest("metadata.sources", InstallSources(func() []config.MetadataSource { return slices.Clone(cp) }))
}
