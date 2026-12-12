// file: internal/server/plugins_init.go
// guid: a2b3c4d5-e6f7-8a9b-0c1d-2e3f4a5b6c7d

package server

import (
	"context"
	"log/slog"

	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/plugin"

	// The blank import triggers the webhook plugin's init() to register with
	// plugin.Global(). The deluge plugin has no such init(): its service def is
	// listed in serviceDefs (registry_wire.go), which imports the package.
	_ "github.com/falkcorp/audiobook-organizer/internal/plugins/webhook"
)

// initPlugins enables plugins declared as enabled in config, then initializes
// them with per-plugin settings and scoped HTTP routes under /api/v1/plugins/.
// Must be called after s.eventBus, s.pluginRegistry, and s.router
// are all set (i.e. at the end of NewServer, after setupRoutes).
func (s *Server) initPlugins(ctx context.Context) {
	// The plugins setting left config.Config at the F7-09 flip (M6 moved the
	// webhook plugin's settings to notify/webhook-<n> instances), so no plugin
	// is enabled from settings any more.
	// TODO(F7-09 stage 4): internal/plugin, the webhook plugin and
	// /api/v1/plugins are deleted (R9) and books publishes through Deps.Notify.
	pluginConfigs := make(map[string]map[string]string)

	baseDeps := plugin.Deps{
		Events: s.eventBus,
		Logger: logger.New("plugin"),
	}

	pluginGroup := s.router.Group("/api/v1/plugins")

	if err := s.pluginRegistry.InitAllScoped(ctx, baseDeps, pluginGroup, pluginConfigs); err != nil {
		slog.Warn("plugin initialization error", "err", err)
	}
}
