// file: internal/server/startup_rows.go
// version: 1.0.0
// guid: 7578e4f4-5be5-4d70-9b72-0a6ac0c6c4c9
// last-edited: 2026-12-08

package server

import (
	"context"
	"fmt"

	"github.com/falkcorp/audiobook-organizer/internal/logger"
	systemhandlers "github.com/falkcorp/audiobook-organizer/internal/server/handlers/system"
	"github.com/falkcorp/mediacore/health"
)

// TokenSearchIndex is the token /health reports while the "searchindex" step
// is degraded: a fixed string, never error text, because /health is
// unauthenticated.
const TokenSearchIndex = systemhandlers.DegradedSearchIndex

// StartupSteps are the rows of the App's startup table (05-health §5H.3.2)
// that the server runs and core does not: books registers them with
// Registrar.StartupSteps beside its own. The server also runs two core rows,
// opRegistrationGate and http (health.CoreStartupSteps). Moved from
// internal/startup's Table at the F8 flip (F8-04a), class and reason
// unchanged.
func StartupSteps() []health.StartupStep {
	return []health.StartupStep{
		{Name: "container.Start", Class: health.Fatal,
			Reason: "service start failures roll back the started services (existing behaviour)"},
		{Name: "searchindex", Class: health.Degraded, Token: TokenSearchIndex,
			Reason: "the server already runs without Bleve; search falls back, nothing is written wrong"},
	}
}

// standaloneStartup is the startup table of a server started without the
// App's (ServerConfig.StartupSteps nil: tests, child mode): core's rows and
// the server's, attached to no registry, so /health's degraded list still
// reports a failed step.
func standaloneStartup() (*health.Startup, error) {
	st, err := health.NewStartup(nil, logger.FromContext(context.Background()).With("subsystem", "startup"),
		append(health.CoreStartupSteps(), StartupSteps()...)...)
	if err != nil {
		return nil, fmt.Errorf("server: startup table: %w", err)
	}
	return st, nil
}
