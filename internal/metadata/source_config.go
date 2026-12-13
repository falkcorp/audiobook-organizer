// file: internal/metadata/source_config.go
// guid: de8cfa29-f920-44ce-8b68-6bece1e0f32b

package metadata

import (
	"context"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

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

// SetSourcesForTest installs sources as the metadata sources with no cleanup.
// Test binaries only.
func SetSourcesForTest(sources []config.MetadataSource) {
	if !testing.Testing() {
		panic("metadata.SetSourcesForTest called outside a test binary")
	}
	cp := slices.Clone(sources)
	libroot.TakeBaselineForTest("metadata.sources", InstallSources(func() []config.MetadataSource { return slices.Clone(cp) }))
	libroot.TakeBaselineForTest("metadata.providers", InstallProviders(sourceProvidersForTest(cp)))
}

// sourceProvidersForTest is SetSourcesForTest's Providers: the rows' enabled sources
// by Priority, each an ungated client at the row's BaseURL (the default host
// when empty), with no holds and no quota; Limits are the rows' rate limits. Production leases the
// books metadata instances through core's gate instead
// (internal/books/adapters/metadata); this keeps the tests that configure a
// mock server per source working without a Registry.
type sourceProvidersForTest []config.MetadataSource

func (p sourceProvidersForTest) client(id string) MetadataSource {
	for _, s := range p {
		if s.ID != id || !s.Enabled {
			continue
		}
		hc := &http.Client{Timeout: 30 * time.Second}
		switch id {
		case SourceIDAudible:
			return NewAudibleClientFrom(hc, s.BaseURL)
		case SourceIDAudnexus:
			return NewAudnexusClientFrom(hc, s.BaseURL)
		case SourceIDGoogleBooks:
			return NewGoogleBooksClientFrom(hc, s.BaseURL, "")
		case SourceIDHardcover:
			return NewHardcoverClientFrom(hc, "")
		case SourceIDOpenLibrary:
			return NewOpenLibraryClientFrom(hc, s.BaseURL)
		case SourceIDWikipedia:
			return NewWikipediaClientFrom(hc)
		}
	}
	return nil
}

func (p sourceProvidersForTest) Chain() []MetadataSource {
	var out []MetadataSource
	for _, s := range p.rows() {
		out = append(out, p.client(s.ID))
	}
	return out
}

func (p sourceProvidersForTest) Source(id string) MetadataSource {
	if c := p.client(id); c != nil {
		return c
	}
	return MissingSource(id)
}

func (p sourceProvidersForTest) With(_ context.Context, id string, fn func(MetadataSource) error) error {
	c := p.client(id)
	if c == nil {
		return ErrNoProvider
	}
	return fn(c)
}

func (sourceProvidersForTest) Hold(string) (ProviderHold, bool) { return ProviderHold{}, false }
func (sourceProvidersForTest) Holds() []ProviderHold            { return nil }
func (sourceProvidersForTest) QuotaRemaining(context.Context, string, bool) (int, bool, error) {
	return 0, false, nil
}

// Limits is each enabled row's configured rate limit, in chain order.
func (p sourceProvidersForTest) Limits() []SourceLimits {
	var out []SourceLimits
	for _, s := range p.rows() {
		out = append(out, SourceLimits{ID: s.ID, RPS: s.RateLimit.RPS, Burst: s.RateLimit.Burst,
			Timeout: time.Duration(s.RateLimit.TimeoutSeconds) * time.Second})
	}
	return out
}

// rows is the enabled rows with a client, by Priority.
func (p sourceProvidersForTest) rows() []config.MetadataSource {
	rows := slices.Clone([]config.MetadataSource(p))
	slices.SortStableFunc(rows, func(a, b config.MetadataSource) int { return a.Priority - b.Priority })
	return slices.DeleteFunc(rows, func(s config.MetadataSource) bool { return p.client(s.ID) == nil })
}
