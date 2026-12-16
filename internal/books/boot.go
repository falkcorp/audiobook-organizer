// file: internal/books/boot.go
// guid: 8d3f6a21-5c4e-4b9a-9e17-2f6c0b8d4a53

package books

import (
	"context"
	"fmt"

	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/mediacore/health"
)

// books' settings boot (06 §6.4.3 "Health, startup steps and diagnostics",
// R4-6, COR4-1, MOD4-17): HEAD's pre-server steps, run in books' Register over
// the store core opened, before the server is built. Since R3 that is only
// config.Validate, a Fatal core row of the App's startup table
// (health.CoreStartupSteps): HEAD's key guard and encryption init went with
// HEAD's settings key (R3-03; secrets are core's keyring's since F3), and
// HEAD's settings load and env sync went in F3-07. It runs in Register, not in
// the start hook, because NewServer reads the effective config and Register
// builds the server the legacy mount needs before P7 (seams.d/R1-23.md).
// Register commits no write (TestBooksConstructorWritesNothing).

// bootSettings runs the settings boot through the App's startup table; ctx
// carries the step extender (health.WithStepExtender).
func bootSettings(ctx context.Context, steps *health.Startup) error {
	snap := config.Snapshot()
	// Only whether the key is set: even a suffix is secret material in the
	// startup log (CodeQL go/clear-text-logging).
	openAIKeyState := "(not set)"
	if snap.OpenAIAPIKey != "" {
		openAIKeyState = "set"
	}
	bootLog.Info("configuration: root dir (organize output): %s; OpenAI API key: %s", libroot.Dir(), openAIKeyState)

	if err := steps.Run(ctx, "config.Validate", func(context.Context) error { return validateServeConfig() }); err != nil {
		return err
	}

	if folders, err := roots.Installed().List(context.Background()); err == nil {
		bootLog.Info("import paths (scan paths): %d configured", len(folders))
		for _, folder := range folders {
			bootLog.Info("  import path %s (%s)", folder.Name, folder.Path)
		}
	}
	return nil
}

// validateServeConfig is the serve boot's fatal "config.Validate" step. It
// publishes the normalised config whole (copy-on-write config; the in-place
// Validate this replaces rewrote the live config field by field), then asks
// whether the store's parent directory is writable. Serve writes there, so it
// alone asks: Validate only checks that the parent exists (a read-only offline
// command on a read-only store is a valid configuration), and the check
// creates nothing.
func validateServeConfig() error {
	if err := config.NormalizeAndValidate(); err != nil {
		return fmt.Errorf("invalid configuration: %w", err)
	}
	if err := config.CheckDatabaseDirWritable(config.Snapshot().DatabasePath); err != nil {
		return fmt.Errorf("invalid configuration: %w", err)
	}
	return nil
}
