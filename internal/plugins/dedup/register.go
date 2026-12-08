// file: internal/plugins/dedup/register.go
// version: 1.5.5
// guid: 1a0a0218-f81b-4d79-8713-5286333bbe3f
// last-edited: 2026-12-06

// Service registry registration for the dedup UOS plugin (W5/W7).
//
// Build returns the constructed *Plugin when all required services are
// available, or nil when any dep is unavailable (no API key → no dedup
// engine → no plugin).
//
// PostInit (W7) self-registers the plugin's op-defs against the
// container's opregistry, replacing the inline `Register(server.opRegistry)`
// call that used to live in NewServer.

package dedup

import (
	"context"
	"fmt"

	"github.com/falkcorp/audiobook-organizer/internal/config"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	dedupengine "github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/serviceregistry"
)

// ServiceDefs returns this package's service definitions for the composition
// root's one explicit list (06 §6.11.1 step 3).
func ServiceDefs() []serviceregistry.ServiceDef {
	return []serviceregistry.ServiceDef{
		{
			Name:   "dedupplugin",
			Needs:  []string{serviceregistry.KeyStore, serviceregistry.KeyDedup, serviceregistry.KeyEmbeddingStore},
			Groups: []string{"plugins"},
			Build: func(c *serviceregistry.Container) (any, error) {
				engine, _ := serviceregistry.TryGet[*dedupengine.Engine](c, serviceregistry.KeyDedup)
				embStore, _ := serviceregistry.TryGet[*database.EmbeddingStore](c, serviceregistry.KeyEmbeddingStore)
				if engine == nil || embStore == nil {
					return (*Plugin)(nil), nil
				}
				store := serviceregistry.Get[pluginStore](c, serviceregistry.KeyStore)
				p := New(engine, store, embStore)
				// dedup.run-all follows its child ops by reading their rows. The
				// production store is one object behind every narrow interface, so
				// the same value answers GetOperationV2.
				if r, ok := store.(opStatusReader); ok {
					p.opStatus = r
				} else {
					logger.WarnCtx(context.Background(), "dedupplugin: store has no GetOperationV2; dedup.run-all will fail until it does",
						"store_type", fmt.Sprintf("%T", store))
				}
				return p, nil
			},
		},
	}
}

// PostInit registers the dedup-score config hook. Called by
// Container.PostInit() after all services are built. Its op-def registration
// with HEAD's registry went at the tasks flip (F5-18 step 4b).
//
// Safe to call when the plugin is nil — early-returns without error.
func (p *Plugin) PostInit(ctx context.Context, c *serviceregistry.Container) error {
	if p == nil {
		return nil
	}
	// A PUT /api/v1/config that changes dedup.signals swaps the ladder into
	// the live engine and starts books.dedup.rescore to re-band the stored rows
	// (see rescore_op.go). The hook is registered whatever the starter, so a
	// missing one surfaces as a hook error naming the manual remedy rather than
	// as a silently un-re-banded backlog.
	return p.registerScoreHook(config.Current())
}

// registerScoreHook registers dedupScoreHook on the installed config Facade, so
// every committed settings Update reaches the live engine. With no Facade there
// is no settings write path (PUT /api/v1/config answers 503 and Mutate changes
// memory only), so there is nothing to follow. A Facade that runs no hooks is a
// wiring bug, not a deployment shape, and fails the start: warning and going on
// would leave a server that looks healthy while dedup.signals silently never
// reaches the live engine.
func (p *Plugin) registerScoreHook(f config.Facade) error {
	if f == nil {
		return nil
	}
	reg, ok := f.(config.UpdateHookRegistrar)
	if !ok {
		return fmt.Errorf("dedup PostInit: the installed config Facade (%T) runs no update hooks; dedup.signals changes would never reach the live engine", f)
	}
	reg.OnUpdate("dedup.signals", p.dedupScoreHook)
	return nil
}
