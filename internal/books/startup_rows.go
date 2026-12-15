// file: internal/books/startup_rows.go
// guid: 48814fc5-be34-4c08-b532-d4d4d21fb6ca

package books

import (
	"context"

	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/server"
	"github.com/falkcorp/mediacore/health"
)

// startupSteps are books' rows of the App's startup table (05-health
// §5H.3.2), which Register declares with Registrar.StartupSteps: the
// server's (server.StartupSteps). Books also runs core
// rows (guardAgainstKeyRegeneration, initEncryption, config.Validate in
// Register; opRegistrationGate and http in the server); the kernel runs
// EnsureSecureStateDir in P0. Moved from internal/startup's Table at the F8
// flip (F8-04a), each class and reason unchanged.
func startupSteps() []health.StartupStep {
	return server.StartupSteps()
}

// standaloneStartup is the table Register runs through when the kernel hands
// none (Deps.Startup nil: app.Describe, a test's hand-built Registrar): core's
// rows and books', attached to no registry.
func standaloneStartup() (*health.Startup, error) {
	return health.NewStartup(nil, logger.FromContext(context.Background()).With("subsystem", "startup"),
		append(health.CoreStartupSteps(), startupSteps()...)...)
}
