// file: internal/books/metadata_providers.go
// guid: 426a052e-eb60-4fdb-b201-4e46ff0cb633

package books

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/falkcorp/mediacore/integrations"
	cphttp "github.com/falkcorp/mediacore/integrations/providerhttp"

	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/metrics"
)

// metadataProviders is metadata.Providers over core's integrations registry
// and gate (F7-09 flip stage 4b): internal/metafetch's source walk asks the
// books metadata adapters' instances (internal/books/adapters/metadata),
// leased per call, instead of HEAD's `switch src.ID` over clients built on
// HEAD's providerhttp, dailyquota, throttle registry and circuit breaker.
type metadataProviders struct {
	reg  *integrations.Registry
	gate *cphttp.Registry // nil: no holds or quota to read
}

var _ metadata.Providers = metadataProviders{}

// headSourcer is a leased metadata instance that hands out its HEAD client
// (the books adapters' provider).
type headSourcer interface {
	HEADSource(ctx context.Context) (metadata.MetadataSource, error)
	SupportsContextSearch() bool
}

// enabled is the enabled metadata instances by Priority, then instance ID:
// core's chain order (integrations/metadata Chain.refs).
func (p metadataProviders) enabled() []integrations.InstanceConfig {
	var cfgs []integrations.InstanceConfig
	for cfg := range p.reg.Instances(integrations.KindMetadata) {
		if cfg.Enabled {
			cfgs = append(cfgs, cfg)
		}
	}
	slices.SortStableFunc(cfgs, func(a, b integrations.InstanceConfig) int {
		return cmp.Or(cmp.Compare(a.Priority, b.Priority), strings.Compare(string(a.Ref.Instance), string(b.Ref.Instance)))
	})
	return cfgs
}

// displayNames maps each metadata adapter to its display name.
func (p metadataProviders) displayNames() map[integrations.AdapterID]string {
	out := map[integrations.AdapterID]string{}
	for m := range p.reg.Adapters(integrations.KindMetadata) {
		out[m.ID] = m.DisplayName
	}
	return out
}

// sourceName is an instance's display name: its adapter's (HEAD's Name(),
// which candidates and the fetch cache are keyed by), with the instance ID
// added when it is not the adapter's own (a second instance of one adapter).
func sourceName(cfg integrations.InstanceConfig, names map[integrations.AdapterID]string) string {
	name := names[cfg.Adapter]
	if name == "" {
		return string(cfg.Ref.Instance)
	}
	if "books."+string(cfg.Ref.Instance) != string(cfg.Adapter) {
		name += " (" + string(cfg.Ref.Instance) + ")"
	}
	return name
}

func (p metadataProviders) Chain() []metadata.MetadataSource {
	names := p.displayNames()
	var out []metadata.MetadataSource
	for _, cfg := range p.enabled() {
		out = append(out, p.leased(cfg, names))
	}
	return out
}

func (p metadataProviders) leased(cfg integrations.InstanceConfig, names map[integrations.AdapterID]string) metadata.MetadataSource {
	ls := &leasedSource{reg: p.reg, ref: cfg.Ref, name: sourceName(cfg, names)}
	if ls.contextual() {
		return &leasedContextSource{ls}
	}
	return ls
}

func (p metadataProviders) Source(id string) metadata.MetadataSource {
	ref := integrations.Ref{Kind: integrations.KindMetadata, Instance: integrations.InstanceID(id)}
	cfg, ok := p.reg.Config(ref)
	if !ok {
		return metadata.MissingSource(id)
	}
	return p.leased(cfg, p.displayNames())
}

func (p metadataProviders) With(ctx context.Context, id string, fn func(metadata.MetadataSource) error) error {
	ls := &leasedSource{reg: p.reg, ref: integrations.Ref{Kind: integrations.KindMetadata, Instance: integrations.InstanceID(id)}}
	return ls.with(ctx, fn)
}

// holdReason is HEAD's reason word for a hold's class, the vocabulary
// GET /api/v1/metadata/providers/throttles has always answered with.
func holdReason(c integrations.Class) string {
	switch c {
	case integrations.ClassQuota:
		return "daily-quota"
	case integrations.ClassRateLimited:
		return "rate-limit"
	case integrations.ClassAuth:
		return "auth"
	case integrations.ClassTransient:
		return "unavailable"
	}
	return c.String()
}

func toProviderHold(id string, h integrations.Hold) metadata.ProviderHold {
	return metadata.ProviderHold{ProviderID: id, Reason: holdReason(h.Class), Detail: h.Detail, Until: h.Until, SetAt: h.SetAt}
}

func (p metadataProviders) Hold(id string) (metadata.ProviderHold, bool) {
	if p.gate == nil || id == "" {
		return metadata.ProviderHold{}, false
	}
	h, ok := p.gate.HoldFor(integrations.Ref{Kind: integrations.KindMetadata, Instance: integrations.InstanceID(id)})
	if !ok {
		return metadata.ProviderHold{}, false
	}
	return toProviderHold(id, h), true
}

// Holds is the active hold of every metadata instance, read per instance
// (HoldFor) so a hold on an instance whose scope is not the default is found.
func (p metadataProviders) Holds() []metadata.ProviderHold {
	if p.gate == nil {
		return nil
	}
	var out []metadata.ProviderHold
	for cfg := range p.reg.Instances(integrations.KindMetadata) {
		if h, ok := p.gate.HoldFor(cfg.Ref); ok {
			out = append(out, toProviderHold(string(cfg.Ref.Instance), h))
		}
	}
	slices.SortFunc(out, func(a, b metadata.ProviderHold) int { return strings.Compare(a.ProviderID, b.ProviderID) })
	return out
}

func (p metadataProviders) QuotaRemaining(ctx context.Context, id string, interactive bool) (int, bool, error) {
	if p.gate == nil {
		return 0, false, nil
	}
	return p.gate.QuotaRemaining(ctx, integrations.Ref{Kind: integrations.KindMetadata, Instance: integrations.InstanceID(id)}, interactive)
}

func (p metadataProviders) Limits() []metadata.SourceLimits {
	base := map[integrations.AdapterID]integrations.Limits{}
	for m := range p.reg.Adapters(integrations.KindMetadata) {
		base[m.ID] = m.Limits
	}
	var out []metadata.SourceLimits
	for _, cfg := range p.enabled() {
		l := cphttp.MergeLimits(base[cfg.Adapter], cfg.Limits)
		out = append(out, metadata.SourceLimits{ID: string(cfg.Ref.Instance), RPS: l.RPS, Burst: l.Burst, Timeout: l.Timeout})
	}
	return out
}

// leasedSource is one metadata instance as HEAD's MetadataSource: each call
// leases the instance, builds its HEAD client (reading its credential now) and
// asks it, so every request goes through the instance's gate.
type leasedSource struct {
	reg  *integrations.Registry
	ref  integrations.Ref
	name string
}

func (s *leasedSource) Name() string       { return s.name }
func (s *leasedSource) ProviderID() string { return string(s.ref.Instance) }

// with leases the instance and runs fn with its HEAD client.
func (s *leasedSource) with(ctx context.Context, fn func(metadata.MetadataSource) error) error {
	inst, release, err := integrations.Lease[integrations.Instance](ctx, s.reg, s.ref)
	if err != nil {
		if errors.Is(err, integrations.ErrDisabled) || errors.Is(err, integrations.ErrNotConfigured) {
			return fmt.Errorf("%s: %w: %w", s.ref, metadata.ErrNoProvider, err)
		}
		return err
	}
	defer release()
	hs, ok := inst.(headSourcer)
	if !ok {
		return fmt.Errorf("%s: %w: built as %T", s.ref, metadata.ErrNoProvider, inst)
	}
	src, err := hs.HEADSource(ctx)
	if err != nil {
		return err
	}
	return fn(src)
}

// contextual says whether the instance's client searches by context, without
// sending anything.
func (s *leasedSource) contextual() bool {
	inst, release, err := integrations.Lease[integrations.Instance](context.Background(), s.reg, s.ref)
	if err != nil {
		return false
	}
	defer release()
	hs, ok := inst.(headSourcer)
	return ok && hs.SupportsContextSearch()
}

// search runs one call, counts it (metadata_fetch_total) unless the gate
// refused it before sending, and redacts the error.
func (s *leasedSource) search(ctx context.Context, call func(metadata.MetadataSource) ([]metadata.BookMetadata, error)) ([]metadata.BookMetadata, error) {
	var rs []metadata.BookMetadata
	err := s.with(ctx, func(src metadata.MetadataSource) error {
		var err error
		rs, err = call(src)
		return err
	})
	key := string(s.ref.Instance)
	switch {
	case err == nil:
		metrics.IncMetadataFetch(key, metrics.FetchSourceNetwork)
		return rs, nil
	case !metadata.IsGateRefusal(err) && !errors.Is(err, context.Canceled):
		metrics.IncMetadataFetch(key, metrics.FetchSourceError)
	}
	return nil, metadata.RedactProviderError(err)
}

func (s *leasedSource) SearchByTitle(ctx context.Context, title string) ([]metadata.BookMetadata, error) {
	return s.search(ctx, func(src metadata.MetadataSource) ([]metadata.BookMetadata, error) {
		return src.SearchByTitle(ctx, title)
	})
}

func (s *leasedSource) SearchByTitleAndAuthor(ctx context.Context, title, author string) ([]metadata.BookMetadata, error) {
	return s.search(ctx, func(src metadata.MetadataSource) ([]metadata.BookMetadata, error) {
		return src.SearchByTitleAndAuthor(ctx, title, author)
	})
}

// leasedContextSource is a leasedSource whose client implements
// metadata.ContextualSearch, so the fetch service's type assertion finds it.
type leasedContextSource struct{ *leasedSource }

var _ metadata.ContextualSearch = (*leasedContextSource)(nil)

func (s *leasedContextSource) SearchByContext(ctx context.Context, sc *metadata.SearchContext) ([]metadata.BookMetadata, error) {
	return s.search(ctx, func(src metadata.MetadataSource) ([]metadata.BookMetadata, error) {
		cs, ok := src.(metadata.ContextualSearch)
		if !ok {
			return nil, nil
		}
		return cs.SearchByContext(ctx, sc)
	})
}
