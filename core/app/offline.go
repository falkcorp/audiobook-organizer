// file: core/app/offline.go
// version: 1.0.6
// guid: 418dd945-667d-43dc-a795-d22188dd4b58
// last-edited: 2026-11-18

package app

import (
	"context"
	"io"

	"github.com/falkcorp/mediacore/module"
)

// Command is one of core's offline commands, for the app's own CLI to wrap
// (06 §6.4.5): ABO makes a cobra command of each, so core's offline
// commands are reachable from its CLI without an import of kernel (MOD2-4,
// R9-9, COR9-6).
type Command struct {
	Name  string // space-separated path, e.g. "storage prune-checkpoints"
	Short string // one-line help
	Long  string // full help, including whether the service must be stopped
	// Run runs the command with its arguments after the path (flags
	// included: the wrapper parses none) and writes its report to stdout.
	Run func(ctx context.Context, args []string, stdout io.Writer) error
	// ReadOnly reports whether Run with args writes nothing in or beside the
	// store and nothing in the state directory: it opens the store read-only,
	// or opens nothing. nil means the command writes. It takes the arguments
	// because one command's verb can pick the mode (storage cutover-blockers
	// list reads, fix and delete write). It declares the mode the command
	// opens with and changes nothing: each such command's open takes its
	// read-only flag from the same function. A wrapper may use it to skip
	// work that creates state (ABO's CLI does not create a missing database
	// directory for a read-only command).
	ReadOnly func(args []string) bool
}

// OfflineCommands returns core's offline commands for the app's own CLI,
// which wraps each one (06 §6.4.5). A command whose owner has not landed is
// absent (R9-9, COR9-6), so at this build the list holds storage
// prune-checkpoints (R1-24), which opens no store and works while the
// server runs (SEC10-9), and storage restore-offline (05-storage §5S.3.12)
// and storage reset (§5S.3.15) (R1-25), which run with the service stopped
// through the kernel's own swap path, so none needs an import of kernel or
// core/internal/restoreswap; then F3's three secrets commands (05-config
// §2.4; F3-03): secrets export-keyring, which opens no store and works while
// the server runs, and secrets rotate-derive and secrets set-install-id,
// which go through kernel.OpenOffline with the service stopped; config
// check (05-config §1.3.6; F3-02), which reads only the operator layers,
// opens no store and works while the server runs; and F3-04's storage
// migrate --dry-run and storage quarantine list, export and purge
// (05-storage §5S.3.6, §5S.3.13), with the service stopped; and F4-06's
// storage cutover-blockers list, fix and delete (05-storage §5S.3.6), with
// the service stopped, one command whose first argument is the verb; and
// F8-02's updater fetch-release (05-updater §5U.4), which opens no store and
// reads Options.Updater's release source; and F4-08's users reset-password
// (05-authn §4.14) and storage journal-queue list and clear (F4-08 Q6a),
// both with the service stopped and both refused by an app that has not
// declared the core identity (Options.IdentityBoot). R2's other flips add
// theirs (06 §6.4.10).
func OfflineCommands(opts Options, mods ...module.Module) []Command {
	return []Command{
		pruneCheckpointsCommand(opts, mods), restoreOfflineCommand(opts, mods), resetCommand(opts, mods),
		exportKeyringCommand(opts, mods), rotateDeriveCommand(opts, mods), setInstallIDCommand(opts, mods),
		configCheckCommand(opts, mods),
		migrateCommand(opts, mods), quarantineListCommand(opts, mods), quarantineExportCommand(opts, mods),
		quarantinePurgeCommand(opts, mods), cutoverBlockersCommand(opts, mods),
		fetchReleaseCommand(opts, mods),
		resetPasswordCommand(opts, mods), journalQueueCommand(opts, mods),
	}
}
