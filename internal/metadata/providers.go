// file: internal/metadata/providers.go
// guid: 145fc4b0-f45c-4fdf-a715-c506a616e820

package metadata

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// ErrNoProvider is a request for a metadata instance that is not configured,
// is disabled, or has no installed Providers.
var ErrNoProvider = errors.New("metadata provider is not configured or is disabled")

// ProviderHold is an active gate hold on one metadata instance, in the shape
// GET /api/v1/metadata/providers/throttles has always answered.
type ProviderHold struct {
	// ProviderID is the instance ID (HEAD's source ID for the six defaults).
	ProviderID string
	// Reason is HEAD's reason word for the hold's class: daily-quota,
	// rate-limit, auth, unavailable or transport.
	Reason string
	Detail string
	Until  time.Time
	SetAt  time.Time
}

// Remaining is how long the hold has left at t, never negative.
func (h ProviderHold) Remaining(t time.Time) time.Duration { return max(h.Until.Sub(t), 0) }

// SourceLimits is one enabled instance's effective pace (its adapter's limits
// merged with the instance's own).
type SourceLimits struct {
	ID      string
	RPS     float64
	Burst   int
	Timeout time.Duration
	// MaxConcurrent bounds the instance's requests in flight (HEAD's
	// rate_limit.max_concurrent; the adapters default to HEAD's 2).
	MaxConcurrent int
}

// Providers is the process's metadata instances: core's integrations registry
// and gate, installed by books at the flip (internal/books/
// adapters/metadata providers.go). Every MetadataSource it returns leases its instance
// per call, so a reordered, disabled, re-keyed or edited instance takes effect
// on the next request.
type Providers interface {
	// Chain is the enabled metadata instances by Priority, then instance ID.
	Chain() []MetadataSource
	// Source is one instance by ID, whatever its position in the chain;
	// calls on it fail with ErrNoProvider while it is missing or disabled.
	Source(id string) MetadataSource
	// With runs fn with instance id's client (*AudibleClient for audible,
	// *AudnexusClient for audnexus: the ASIN lookups and the author-catalog
	// listing that are not on MetadataSource), leased for the length of fn.
	// A missing or disabled instance fails with ErrNoProvider.
	With(ctx context.Context, id string, fn func(MetadataSource) error) error
	// Hold is the instance's active gate hold.
	Hold(id string) (ProviderHold, bool)
	// Holds is every metadata instance's active hold, by instance ID.
	Holds() []ProviderHold
	// QuotaRemaining is the instance's daily quota left for the tier
	// (interactive or background), without spending any; limited is false
	// for an instance with no daily quota.
	QuotaRemaining(ctx context.Context, id string, interactive bool) (remaining int, limited bool, err error)
	// Limits is the effective pace of every enabled instance, in chain order.
	Limits() []SourceLimits
	// BaseURL is instance id's configured base_url, enabled or not; "" when
	// it sets none (the provider's built-in host) or there is no such
	// instance.
	BaseURL(id string) string
}

var (
	providersMu  sync.RWMutex
	providersCur Providers
)

// InstallProviders sets the process's Providers and returns a func that puts
// the previous one back.
func InstallProviders(p Providers) (restore func()) {
	providersMu.Lock()
	prev := providersCur
	providersCur = p
	providersMu.Unlock()
	return func() {
		providersMu.Lock()
		providersCur = prev
		providersMu.Unlock()
	}
}

// Installed is the installed Providers, or one with no instances.
func Installed() Providers {
	providersMu.RLock()
	p := providersCur
	providersMu.RUnlock()
	if p == nil {
		return noProviders{}
	}
	return p
}

// noProviders has no instances: every lookup fails with ErrNoProvider.
type noProviders struct{}

func (noProviders) Chain() []MetadataSource { return nil }
func (noProviders) Source(id string) MetadataSource {
	return missingSource{id: id}
}
func (noProviders) With(context.Context, string, func(MetadataSource) error) error {
	return ErrNoProvider
}
func (noProviders) Hold(string) (ProviderHold, bool) { return ProviderHold{}, false }
func (noProviders) Holds() []ProviderHold            { return nil }
func (noProviders) QuotaRemaining(context.Context, string, bool) (int, bool, error) {
	return 0, false, nil
}
func (noProviders) Limits() []SourceLimits { return nil }
func (noProviders) BaseURL(string) string  { return "" }

// missingSource is an instance that is not there.
type missingSource struct{ id string }

func (m missingSource) Name() string       { return m.id }
func (m missingSource) ProviderID() string { return m.id }
func (missingSource) SearchByTitle(context.Context, string) ([]BookMetadata, error) {
	return nil, ErrNoProvider
}
func (missingSource) SearchByTitleAndAuthor(context.Context, string, string) ([]BookMetadata, error) {
	return nil, ErrNoProvider
}

// MissingSource is a source for instance id whose every search fails with
// ErrNoProvider (a Providers implementation's Source for a missing ID).
func MissingSource(id string) MetadataSource { return missingSource{id: id} }

// UnheldSources splits chain into the sources whose instance is not held and
// the IDs of those that are, so a search reports a held provider instead of
// counting its refusal as "no results".
func UnheldSources(chain []MetadataSource) (live []MetadataSource, held []string) {
	p := Installed()
	for _, src := range chain {
		id := ProviderIDOf(src)
		if _, ok := p.Hold(id); ok && id != "" {
			held = append(held, id)
			continue
		}
		live = append(live, src)
	}
	return live, held
}

// HoldSummary names each held instance with its reason and time left, for a
// log line or a user-facing note; "" when ids is empty.
func HoldSummary(ids []string) string {
	p := Installed()
	now := time.Now()
	var b []byte
	for i, id := range ids {
		if i > 0 {
			b = append(b, "; "...)
		}
		b = append(b, id...)
		if h, ok := p.Hold(id); ok {
			b = append(b, " ("+h.Reason+", "+h.Remaining(now).Round(time.Minute).String()+" left)"...)
		}
	}
	return string(b)
}

// WithAudible runs fn with the Audible instance's client (Providers.With).
func WithAudible(ctx context.Context, fn func(*AudibleClient) error) error {
	return withClient(ctx, SourceIDAudible, fn)
}

// WithAudnexus runs fn with the Audnexus instance's client (Providers.With).
func WithAudnexus(ctx context.Context, fn func(*AudnexusClient) error) error {
	return withClient(ctx, SourceIDAudnexus, fn)
}

func withClient[C MetadataSource](ctx context.Context, id string, fn func(C) error) error {
	return Installed().With(ctx, id, func(src MetadataSource) error {
		c, ok := src.(C)
		if !ok {
			return fmt.Errorf("%w: instance %s is a %T", ErrNoProvider, id, src)
		}
		return fn(c)
	})
}

// AudibleLister is the Audible instance as an AuthorLister, leased per call
// (the author-catalog harvest).
func AudibleLister() AuthorLister { return audibleLister{} }

type audibleLister struct{}

func (audibleLister) ProviderID() string { return SourceIDAudible }

func (audibleLister) ListByAuthor(ctx context.Context, name string, page, pageSize int) (AuthorPage, error) {
	var out AuthorPage
	err := WithAudible(ctx, func(c *AudibleClient) error {
		var err error
		out, err = c.ListByAuthor(ctx, name, page, pageSize)
		return err
	})
	return out, err
}

func (audibleLister) LookupProduct(ctx context.Context, asin string) (*CatalogProduct, error) {
	var out *CatalogProduct
	err := WithAudible(ctx, func(c *AudibleClient) error {
		var err error
		out, err = c.LookupProduct(ctx, asin)
		return err
	})
	return out, err
}

// AudibleHeld reports whether the Audible instance's gate holds it.
func AudibleHeld() bool {
	_, held := Installed().Hold(SourceIDAudible)
	return held
}

// LimitsFor is instance id's effective limits, false when it is not enabled.
func LimitsFor(id string) (SourceLimits, bool) {
	for _, l := range Installed().Limits() {
		if l.ID == id {
			return l, true
		}
	}
	return SourceLimits{}, false
}

// AudibleIdentities is the Audible instance's identity search and ASIN
// lookup, leased per call (the ASIN backfill).
func AudibleIdentities() audibleIdentities { return audibleIdentities{} }

type audibleIdentities struct{}

// SearchIdentities is AudibleClient.SearchIdentities on the leased instance.
func (audibleIdentities) SearchIdentities(ctx context.Context, q AudibleIdentityQuery) ([]AudibleIdentity, error) {
	var out []AudibleIdentity
	err := WithAudible(ctx, func(c *AudibleClient) error {
		var err error
		out, err = c.SearchIdentities(ctx, q)
		return err
	})
	return out, err
}

// LookupIdentityByASIN is AudibleClient.LookupIdentityByASIN on the leased
// instance.
func (audibleIdentities) LookupIdentityByASIN(ctx context.Context, asin string) (*AudibleIdentity, error) {
	var out *AudibleIdentity
	err := WithAudible(ctx, func(c *AudibleClient) error {
		var err error
		out, err = c.LookupIdentityByASIN(ctx, asin)
		return err
	})
	return out, err
}

// LookupIdentityInOtherStores is AudibleClient.LookupIdentityInOtherStores on
// the leased instance.
func (audibleIdentities) LookupIdentityInOtherStores(ctx context.Context, asin string) (*AudibleIdentity, error) {
	var out *AudibleIdentity
	err := WithAudible(ctx, func(c *AudibleClient) error {
		var err error
		out, err = c.LookupIdentityInOtherStores(ctx, asin)
		return err
	})
	return out, err
}
