// file: internal/metadata/source_config.go
// guid: de8cfa29-f920-44ce-8b68-6bece1e0f32b

package metadata

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
)

// metadata_sources left config.Config at the F7-09 flip: the sources are the
// metadata/<id> integration instances, which books installs as the process's
// Providers (internal/books/adapters/metadata). What remains here is the
// tests' stand-in for them, built from HEAD-shaped rows.

// SetSourcesForTest installs sources as the metadata sources with no cleanup.
// Test binaries only.
func SetSourcesForTest(sources []config.MetadataSource) {
	if !testing.Testing() {
		panic("metadata.SetSourcesForTest called outside a test binary")
	}
	libroot.TakeBaselineForTest("metadata.providers", InstallProviders(sourceProvidersForTest(slices.Clone(sources))))
}

// KeepProvidersForTest puts the Providers installed now back at the test's
// cleanup, whatever the test installs meanwhile. Test binaries only.
func KeepProvidersForTest(t testing.TB) {
	t.Helper()
	if !testing.Testing() {
		panic("metadata.KeepProvidersForTest called outside a test binary")
	}
	providersMu.RLock()
	prev := providersCur
	providersMu.RUnlock()
	t.Cleanup(func() {
		providersMu.Lock()
		providersCur = prev
		providersMu.Unlock()
	})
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
			Timeout: time.Duration(s.RateLimit.TimeoutSeconds) * time.Second, MaxConcurrent: s.RateLimit.MaxConcurrent})
	}
	return out
}

// BaseURL is the row's base_url, enabled or not.
func (p sourceProvidersForTest) BaseURL(id string) string {
	for _, s := range p {
		if s.ID == id {
			return s.BaseURL
		}
	}
	return ""
}

// rows is the enabled rows with a client, by Priority.
func (p sourceProvidersForTest) rows() []config.MetadataSource {
	rows := slices.Clone([]config.MetadataSource(p))
	slices.SortStableFunc(rows, func(a, b config.MetadataSource) int { return a.Priority - b.Priority })
	return slices.DeleteFunc(rows, func(s config.MetadataSource) bool { return p.client(s.ID) == nil })
}
