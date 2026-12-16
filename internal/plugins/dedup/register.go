// file: internal/plugins/dedup/register.go
// guid: 1a0a0218-f81b-4d79-8713-5286333bbe3f

// Construction and start-up wiring of the dedup plugin. NewServer builds it
// with NewForServer once the dedup engine and the embedding store exist, and
// registers its config hook with RegisterScoreHook.

package dedup

import (
	"context"
	"fmt"

	"github.com/falkcorp/audiobook-organizer/internal/config"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	dedupengine "github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// NewForServer builds the plugin over the server's dedup engine, store and
// embedding store, or returns nil when the engine or the embedding store is
// absent (no AI layer, a non-Pebble store).
func NewForServer(engine *dedupengine.Engine, store pluginStore, embStore *database.EmbeddingStore) *Plugin {
	if engine == nil || embStore == nil {
		return nil
	}
	p := New(engine, store, embStore)
	// dedup.run-all follows its child ops by reading their rows. The
	// production store is one object behind every narrow interface, so the
	// same value answers GetOperationV2.
	if r, ok := store.(opStatusReader); ok {
		p.opStatus = r
	} else {
		logger.WarnCtx(context.Background(), "dedupplugin: store has no GetOperationV2; dedup.run-all will fail until it does",
			"store_type", fmt.Sprintf("%T", store))
	}
	return p
}

// RegisterScoreHook registers the dedup-score config hook on the installed
// config Facade. NewServer calls it once the services are built. Its op-def
// registration with HEAD's registry went at the tasks flip (F5-18 step 4b).
//
// A PUT /api/v1/config that changes dedup.signals swaps the ladder into the
// live engine and starts books.dedup.rescore to re-band the stored rows (see
// rescore_op.go). The hook is registered whatever the starter, so a missing
// one surfaces as a hook error naming the manual remedy rather than as a
// silently un-re-banded backlog. Safe on a nil plugin.
func (p *Plugin) RegisterScoreHook() error {
	if p == nil {
		return nil
	}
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
		return fmt.Errorf("dedup plugin: the installed config Facade (%T) runs no update hooks; dedup.signals changes would never reach the live engine", f)
	}
	reg.OnUpdate("dedup.signals", p.dedupScoreHook)
	return nil
}
