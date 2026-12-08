// file: internal/books/startup_rows.go
// version: 1.0.0
// guid: 48814fc5-be34-4c08-b532-d4d4d21fb6ca
// last-edited: 2026-12-08

package books

import (
	"context"

	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/server"
	system "github.com/falkcorp/audiobook-organizer/internal/server/handlers/system"
	"github.com/falkcorp/mediacore/health"
)

// tokenGapFillStrip is the token /health reports while the gapFillStrip step
// is degraded: a fixed string, never error text (/health is unauthenticated).
const tokenGapFillStrip = system.DegradedGapFillStrip

// startupSteps are books' rows of the App's startup table (05-health
// §5H.3.2), which Register declares with Registrar.StartupSteps: its own
// gapFillStrip and the server's (server.StartupSteps). Books also runs core
// rows (guardAgainstKeyRegeneration, initEncryption, config.Validate in
// Register; opRegistrationGate and http in the server); the kernel runs
// EnsureSecureStateDir in P0. Moved from internal/startup's Table at the F8
// flip (F8-04a), each class and reason unchanged.
func startupSteps() []health.StartupStep {
	return append([]health.StartupStep{
		{Name: "gapFillStrip", Class: health.Degraded, Token: tokenGapFillStrip,
			Reason: "removes config.yaml's gap-fill keys once M2a imported them; a refused or failed strip leaves the file exactly as it was or already stripped (it writes nothing the pre-migration checkpoint does not hold), nothing is served wrong, and the next boot runs it again"},
	}, server.StartupSteps()...)
}

// standaloneStartup is the table Register runs through when the kernel hands
// none (Deps.Startup nil: app.Describe, a test's hand-built Registrar): core's
// rows and books', attached to no registry.
func standaloneStartup() (*health.Startup, error) {
	return health.NewStartup(nil, logger.FromContext(context.Background()).With("subsystem", "startup"),
		append(health.CoreStartupSteps(), startupSteps()...)...)
}
